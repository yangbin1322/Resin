// Package traffic accounts bytes carried by each node outbound and rolls them
// up into per-subscription usage, enforcing optional traffic quotas.
//
// Byte counting happens on the node outbound itself (see outbound package), so
// it covers proxied requests and active probes alike — the same bytes a
// metered upstream provider bills for.
package traffic

import (
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/node"
	"github.com/puzpuzpuz/xsync/v4"
)

// ErrQuotaExceeded is returned by dials / IO on nodes whose subscriptions
// have all exhausted their traffic quota.
var ErrQuotaExceeded = errors.New("subscription traffic quota exceeded")

// warnRatio is the usage ratio at which a one-time warning is logged.
const warnRatio = 0.9

// Counter accumulates bytes for one node until the meter drains it.
type Counter struct {
	up      atomic.Int64
	down    atomic.Int64
	blocked atomic.Bool
}

// AddUp records bytes sent to the node.
func (c *Counter) AddUp(n int64) { c.up.Add(n) }

// AddDown records bytes received from the node.
func (c *Counter) AddDown(n int64) { c.down.Add(n) }

// Blocked reports whether all subscriptions holding the node are over quota.
func (c *Counter) Blocked() bool { return c.blocked.Load() }

// SetBlocked forces the blocked state (normally managed by the meter).
func (c *Counter) SetBlocked(v bool) { c.blocked.Store(v) }

// Pending returns bytes not yet drained into subscription usage.
func (c *Counter) Pending() (up, down int64) { return c.up.Load(), c.down.Load() }

// Usage is a subscription's accumulated traffic.
type Usage struct {
	Upload   int64
	Download int64
}

// Total returns upload + download.
func (u Usage) Total() int64 { return u.Upload + u.Download }

// Store persists usage counters.
type Store interface {
	ListSubscriptionTraffic() ([]model.SubscriptionTraffic, error)
	UpsertSubscriptionTraffic([]model.SubscriptionTraffic) error
	DeleteSubscriptionTraffic(id string) error
}

// SubInfo is the subscription state the meter needs.
type SubInfo struct {
	Name    string
	Enabled bool
	Quota   int64 // bytes; 0 = unlimited
}

// Config wires the meter to the rest of the system.
type Config struct {
	Store Store
	// HoldersOf returns IDs of subscriptions currently holding the node
	// (present and not evicted), regardless of their enabled state.
	HoldersOf func(node.Hash) []string
	// NodesOf returns the (non-evicted) nodes held by a subscription.
	NodesOf func(subID string) []node.Hash
	// SubInfo resolves subscription state; ok=false if it no longer exists.
	SubInfo func(subID string) (SubInfo, bool)
	// TickInterval controls usage roll-up and quota evaluation (default 5s).
	TickInterval time.Duration
	// FlushInterval controls persistence of dirty counters (default 30s).
	FlushInterval time.Duration
}

// Meter rolls node byte counters into per-subscription usage.
type Meter struct {
	cfg      Config
	counters *xsync.Map[node.Hash, *Counter]

	mu       sync.Mutex
	usage    map[string]*Usage
	dirty    map[string]bool
	exceeded map[string]bool
	warned   map[string]bool
	lastSave time.Time

	onQuotaExceeded atomic.Pointer[func(subID string, used, quota int64)]

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewMeter creates a meter and loads persisted usage.
func NewMeter(cfg Config) *Meter {
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = 5 * time.Second
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 30 * time.Second
	}
	m := &Meter{
		cfg:      cfg,
		counters: xsync.NewMap[node.Hash, *Counter](),
		usage:    map[string]*Usage{},
		dirty:    map[string]bool{},
		exceeded: map[string]bool{},
		warned:   map[string]bool{},
		stopCh:   make(chan struct{}),
		lastSave: time.Now(),
	}
	if cfg.Store != nil {
		rows, err := cfg.Store.ListSubscriptionTraffic()
		if err != nil {
			log.Printf("[traffic] load usage: %v", err)
		}
		for _, r := range rows {
			m.usage[r.SubscriptionID] = &Usage{Upload: r.UploadBytes, Download: r.DownloadBytes}
		}
		if len(rows) > 0 {
			log.Printf("[traffic] loaded usage for %d subscriptions", len(rows))
		}
	}
	return m
}

// SetOnQuotaExceeded registers the action run when an enabled subscription
// reaches its quota (normally: disable it). Safe to call at any time.
func (m *Meter) SetOnQuotaExceeded(fn func(subID string, used, quota int64)) {
	m.onQuotaExceeded.Store(&fn)
}

// CounterFor returns the (shared) counter for a node, creating it if needed.
func (m *Meter) CounterFor(h node.Hash) *Counter {
	c, _ := m.counters.LoadOrCompute(h, func() (*Counter, bool) { return &Counter{}, false })
	return c
}

// Start launches the background roll-up loop.
func (m *Meter) Start() {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		t := time.NewTicker(m.cfg.TickInterval)
		defer t.Stop()
		for {
			select {
			case <-m.stopCh:
				return
			case <-t.C:
				m.Tick()
			}
		}
	}()
}

// Stop performs a final roll-up and flush.
func (m *Meter) Stop() {
	m.stopOnce.Do(func() { close(m.stopCh) })
	m.wg.Wait()
	m.Tick()
	m.Flush()
}

// Usage returns a subscription's accumulated traffic.
func (m *Meter) Usage(subID string) Usage {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u := m.usage[subID]; u != nil {
		return *u
	}
	return Usage{}
}

// IsExceeded reports whether the subscription is currently over its quota.
func (m *Meter) IsExceeded(subID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exceeded[subID]
}

// Reset sets a subscription's usage (e.g. 0, or a value read from the
// provider's dashboard) and re-evaluates its quota immediately.
func (m *Meter) Reset(subID string, usedBytes int64) error {
	if usedBytes < 0 {
		usedBytes = 0
	}
	m.mu.Lock()
	m.usage[subID] = &Usage{Download: usedBytes}
	m.dirty[subID] = true
	delete(m.warned, subID)
	m.mu.Unlock()
	m.Tick()
	return m.Flush()
}

// Forget drops a deleted subscription's counters.
func (m *Meter) Forget(subID string) {
	m.mu.Lock()
	delete(m.usage, subID)
	delete(m.dirty, subID)
	delete(m.exceeded, subID)
	delete(m.warned, subID)
	m.mu.Unlock()
	if m.cfg.Store != nil {
		if err := m.cfg.Store.DeleteSubscriptionTraffic(subID); err != nil {
			log.Printf("[traffic] delete usage %s: %v", subID, err)
		}
	}
}

// Tick drains node counters into subscription usage, evaluates quotas and
// updates node blocking. Exported for tests.
func (m *Meter) Tick() {
	type delta struct{ up, down int64 }
	deltas := map[node.Hash]delta{}
	m.counters.Range(func(h node.Hash, c *Counter) bool {
		up, down := c.up.Swap(0), c.down.Swap(0)
		if up != 0 || down != 0 {
			deltas[h] = delta{up, down}
		}
		return true
	})

	var holders map[node.Hash][]string
	if len(deltas) > 0 && m.cfg.HoldersOf != nil {
		holders = make(map[node.Hash][]string, len(deltas))
		for h := range deltas {
			holders[h] = m.cfg.HoldersOf(h)
		}
	}

	type exceededEvent struct {
		id          string
		used, quota int64
	}
	var fire []exceededEvent

	m.mu.Lock()
	for h, d := range deltas {
		for _, subID := range holders[h] {
			u := m.usage[subID]
			if u == nil {
				u = &Usage{}
				m.usage[subID] = u
			}
			u.Upload += d.up
			u.Download += d.down
			m.dirty[subID] = true
		}
	}

	// Quota evaluation for every subscription with usage.
	quotaSubs := map[string]bool{}
	for subID, u := range m.usage {
		info, ok := m.subInfo(subID)
		if !ok || info.Quota <= 0 {
			delete(m.exceeded, subID)
			continue
		}
		quotaSubs[subID] = true
		used := u.Total()
		over := used >= info.Quota
		if over {
			if !m.exceeded[subID] {
				log.Printf("[traffic] subscription %q reached its traffic quota: %s / %s",
					info.Name, FormatBytes(used), FormatBytes(info.Quota))
			}
			m.exceeded[subID] = true
			if info.Enabled {
				fire = append(fire, exceededEvent{subID, used, info.Quota})
			}
			continue
		}
		delete(m.exceeded, subID)
		if float64(used) >= warnRatio*float64(info.Quota) {
			if !m.warned[subID] {
				m.warned[subID] = true
				log.Printf("[traffic] subscription %q used %.0f%% of its traffic quota: %s / %s",
					info.Name, 100*float64(used)/float64(info.Quota), FormatBytes(used), FormatBytes(info.Quota))
			}
		} else {
			delete(m.warned, subID)
		}
	}
	exceeded := make(map[string]bool, len(m.exceeded))
	for id := range m.exceeded {
		exceeded[id] = true
	}
	flushDue := time.Since(m.lastSave) >= m.cfg.FlushInterval && len(m.dirty) > 0
	m.mu.Unlock()

	// Blocking: a node is blocked when every subscription holding it is over
	// quota. Only nodes of quota-bearing subscriptions can change state.
	if m.cfg.NodesOf != nil && m.cfg.HoldersOf != nil {
		seen := map[node.Hash]bool{}
		for subID := range quotaSubs {
			for _, h := range m.cfg.NodesOf(subID) {
				if seen[h] {
					continue
				}
				seen[h] = true
				hs := m.cfg.HoldersOf(h)
				blocked := len(hs) > 0
				for _, id := range hs {
					if !exceeded[id] {
						blocked = false
						break
					}
				}
				if blocked {
					m.CounterFor(h).blocked.Store(true)
				} else if c, ok := m.counters.Load(h); ok {
					c.blocked.Store(false)
				}
			}
		}
	}

	if cb := m.onQuotaExceeded.Load(); cb != nil && *cb != nil {
		for _, ev := range fire {
			(*cb)(ev.id, ev.used, ev.quota)
		}
	}
	if flushDue {
		_ = m.Flush()
	}
}

// subInfo must be called with m.mu held only for map access; SubInfo itself
// must not call back into the meter.
func (m *Meter) subInfo(subID string) (SubInfo, bool) {
	if m.cfg.SubInfo == nil {
		return SubInfo{}, false
	}
	return m.cfg.SubInfo(subID)
}

// Flush persists dirty counters.
func (m *Meter) Flush() error {
	m.mu.Lock()
	if len(m.dirty) == 0 || m.cfg.Store == nil {
		m.lastSave = time.Now()
		m.mu.Unlock()
		return nil
	}
	now := time.Now().UnixNano()
	items := make([]model.SubscriptionTraffic, 0, len(m.dirty))
	for id := range m.dirty {
		if u := m.usage[id]; u != nil {
			items = append(items, model.SubscriptionTraffic{SubscriptionID: id, UploadBytes: u.Upload, DownloadBytes: u.Download, UpdatedAtNs: now})
		}
	}
	m.dirty = map[string]bool{}
	m.lastSave = time.Now()
	m.mu.Unlock()

	if err := m.cfg.Store.UpsertSubscriptionTraffic(items); err != nil {
		log.Printf("[traffic] persist usage: %v", err)
		m.mu.Lock()
		for _, it := range items {
			m.dirty[it.SubscriptionID] = true
		}
		m.mu.Unlock()
		return err
	}
	return nil
}
