package probe

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/netutil"
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/subscription"
	"github.com/Resinat/Resin/internal/topology"
)

type suppressFixture struct {
	pool   *topology.GlobalNodePool
	subMgr *topology.SubscriptionManager
	hash   node.Hash
	entry  *node.NodeEntry
}

func newSuppressFixture(t *testing.T) *suppressFixture {
	t.Helper()
	subMgr := topology.NewSubscriptionManager()
	metered := subscription.NewSubscription("metered", "metered", "", true, false)
	metered.SetActiveProbeDisabled(true)
	subMgr.Register(metered)

	pool := topology.NewGlobalNodePool(topology.PoolConfig{
		SubLookup:              subMgr.Lookup,
		MaxLatencyTableEntries: 16,
		MaxConsecutiveFailures: func() int { return 3 },
	})
	raw := []byte(`{"type":"http","server":"pool.example","server_port":10000}`)
	hash := node.HashFromRawOptions(raw)
	pool.AddNodeFromSub(hash, raw, "metered")
	metered.ManagedNodes().StoreNode(hash, subscription.ManagedNode{Tags: []string{"p10000"}})
	entry, ok := pool.GetEntry(hash)
	if !ok {
		t.Fatal("entry not found")
	}
	storeOutbound(entry)
	return &suppressFixture{pool: pool, subMgr: subMgr, hash: hash, entry: entry}
}

// markHealthy simulates a node that already passed its bootstrap probe long ago.
func (f *suppressFixture) markHealthy() {
	ip := netip.MustParseAddr("198.51.100.7")
	region := "us"
	f.pool.UpdateNodeEgressIP(f.hash, &ip, &region)
	lat := 80 * time.Millisecond
	f.pool.RecordLatency(f.hash, "cloudflare.com", &lat)
	f.pool.RecordResult(f.hash, true)
	old := time.Now().Add(-72 * time.Hour).UnixNano()
	f.entry.LastEgressUpdateAttempt.Store(old)
	f.entry.LastLatencyProbeAttempt.Store(old)
	f.entry.LastAuthorityLatencyProbeAttempt.Store(old)
}

func (f *suppressFixture) manager(calls *atomic.Int32) *ProbeManager {
	return NewProbeManager(ProbeConfig{
		Pool: f.pool,
		Fetcher: func(_ node.Hash, _ string) (netutil.OutboundHTTPResult, error) {
			calls.Add(1)
			return netutil.OutboundHTTPResult{Body: []byte("ip=198.51.100.7\nloc=US"), Latency: 10 * time.Millisecond}, nil
		},
	})
}

func queued(m *ProbeManager) int {
	m.taskQueue.mu.Lock()
	defer m.taskQueue.mu.Unlock()
	return m.taskQueue.high.len() + m.taskQueue.normal.len()
}

func TestSuppressed_BootstrapEgressOnly(t *testing.T) {
	f := newSuppressFixture(t)
	if !f.pool.IsActiveProbeSuppressed(f.entry) {
		t.Fatal("node should be suppressed")
	}
	var calls atomic.Int32
	m := f.manager(&calls)

	// Fresh node: unknown egress -> one bootstrap egress probe, no latency probe.
	m.scanLatency()
	if n := queued(m); n != 0 {
		t.Fatalf("scanLatency queued %d tasks for suppressed node", n)
	}
	m.scanEgress()
	if n := queued(m); n != 1 {
		t.Fatalf("scanEgress queued %d tasks, want 1 bootstrap probe", n)
	}
}

func TestSuppressed_HealthyNodeNeverProbed(t *testing.T) {
	f := newSuppressFixture(t)
	f.markHealthy()
	if f.entry.IsCircuitOpen() {
		t.Fatal("expected circuit closed after success")
	}
	var calls atomic.Int32
	m := f.manager(&calls)

	m.scanEgress()
	m.scanLatency()
	if n := queued(m); n != 0 {
		t.Fatalf("healthy suppressed node queued %d periodic probes", n)
	}

	// Event-triggered async probes (re-enable, mode change...) are dropped too.
	m.executeTask(probeTask{key: probeTaskKey{hash: f.hash, kind: probeTaskKindLatency}})
	m.executeTask(probeTask{key: probeTaskKey{hash: f.hash, kind: probeTaskKindEgress}})
	if got := calls.Load(); got != 0 {
		t.Fatalf("suppressed node fetched %d times", got)
	}

	// Manual (synchronous) probes still work.
	if _, err := m.ProbeEgressSync(f.hash); err != nil {
		t.Fatalf("ProbeEgressSync: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("manual probe calls = %d, want 1", got)
	}
}

func TestSuppressed_CircuitOpenRecoveryIsPaced(t *testing.T) {
	f := newSuppressFixture(t)
	f.markHealthy()
	f.entry.CircuitOpenSince.Store(time.Now().UnixNano())

	var calls atomic.Int32
	m := f.manager(&calls)
	m.scanEgress()
	if n := queued(m); n != 1 {
		t.Fatalf("circuit-open suppressed node queued %d, want 1 recovery probe", n)
	}

	// A recent attempt defers the next recovery probe by the latency interval.
	f.entry.LastEgressUpdateAttempt.Store(time.Now().Add(-10 * time.Minute).UnixNano())
	m2 := f.manager(&calls)
	m2.scanEgress()
	if n := queued(m2); n != 0 {
		t.Fatalf("recovery probe should wait for the interval, queued %d", n)
	}
}

func TestSuppressed_SharedWithNormalSubscriptionKeepsProbing(t *testing.T) {
	f := newSuppressFixture(t)
	f.markHealthy()
	normal := subscription.NewSubscription("normal", "normal", "", true, false)
	f.subMgr.Register(normal)
	f.pool.AddNodeFromSub(f.hash, f.entry.RawOptions, "normal")
	normal.ManagedNodes().StoreNode(f.hash, subscription.ManagedNode{Tags: []string{"x"}})

	if f.pool.IsActiveProbeSuppressed(f.entry) {
		t.Fatal("node shared with a normal subscription must not be suppressed")
	}
	var calls atomic.Int32
	m := f.manager(&calls)
	m.scanEgress()
	m.scanLatency()
	if n := queued(m); n != 2 {
		t.Fatalf("queued %d, want egress+latency probes", n)
	}
}
