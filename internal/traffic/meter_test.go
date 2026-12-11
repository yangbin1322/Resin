package traffic

import (
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/node"
)

type memStore struct {
	mu   sync.Mutex
	rows map[string]model.SubscriptionTraffic
}

func (s *memStore) ListSubscriptionTraffic() ([]model.SubscriptionTraffic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.SubscriptionTraffic
	for _, r := range s.rows {
		out = append(out, r)
	}
	return out, nil
}

func (s *memStore) UpsertSubscriptionTraffic(items []model.SubscriptionTraffic) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range items {
		s.rows[it.SubscriptionID] = it
	}
	return nil
}

func (s *memStore) DeleteSubscriptionTraffic(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, id)
	return nil
}

type world struct {
	holders map[node.Hash][]string
	subs    map[string]*SubInfo
}

func (w *world) config(store Store) Config {
	return Config{
		Store:     store,
		HoldersOf: func(h node.Hash) []string { return w.holders[h] },
		NodesOf: func(id string) []node.Hash {
			var out []node.Hash
			for h, ids := range w.holders {
				for _, x := range ids {
					if x == id {
						out = append(out, h)
					}
				}
			}
			return out
		},
		SubInfo: func(id string) (SubInfo, bool) {
			info, ok := w.subs[id]
			if !ok {
				return SubInfo{}, false
			}
			return *info, true
		},
	}
}

var (
	hMetered = node.HashFromRawOptions([]byte(`{"type":"http","server":"a","server_port":1}`))
	hShared  = node.HashFromRawOptions([]byte(`{"type":"http","server":"b","server_port":1}`))
	hFree    = node.HashFromRawOptions([]byte(`{"type":"http","server":"c","server_port":1}`))
)

func newWorld() *world {
	return &world{
		holders: map[node.Hash][]string{
			hMetered: {"metered"},
			hShared:  {"metered", "free"},
			hFree:    {"free"},
		},
		subs: map[string]*SubInfo{
			"metered": {Name: "metered", Enabled: true, Quota: 1000},
			"free":    {Name: "free", Enabled: true},
		},
	}
}

func TestMeter_AttributesToAllHolders(t *testing.T) {
	w := newWorld()
	m := NewMeter(w.config(nil))
	m.CounterFor(hMetered).AddUp(100)
	m.CounterFor(hMetered).AddDown(50)
	m.CounterFor(hShared).AddDown(10)
	m.CounterFor(hFree).AddUp(7)
	m.Tick()

	if got := m.Usage("metered"); got != (Usage{Upload: 100, Download: 60}) {
		t.Fatalf("metered usage = %+v", got)
	}
	if got := m.Usage("free"); got != (Usage{Upload: 7, Download: 10}) {
		t.Fatalf("free usage = %+v", got)
	}
	// Counters are drained.
	m.Tick()
	if got := m.Usage("metered").Total(); got != 160 {
		t.Fatalf("double counted: %d", got)
	}
}

func TestMeter_QuotaDisablesAndBlocks(t *testing.T) {
	w := newWorld()
	m := NewMeter(w.config(nil))
	var fired []string
	m.SetOnQuotaExceeded(func(id string, used, quota int64) {
		fired = append(fired, id)
		w.subs[id].Enabled = false // what the control plane does
	})

	m.CounterFor(hMetered).AddDown(999)
	m.Tick()
	if len(fired) != 0 || m.IsExceeded("metered") {
		t.Fatal("must not trigger below quota")
	}

	m.CounterFor(hMetered).AddDown(1)
	m.Tick()
	if len(fired) != 1 || fired[0] != "metered" || !m.IsExceeded("metered") {
		t.Fatalf("fired = %v exceeded=%v", fired, m.IsExceeded("metered"))
	}
	if !m.CounterFor(hMetered).Blocked() {
		t.Fatal("metered-only node must be blocked")
	}
	if m.CounterFor(hShared).Blocked() {
		t.Fatal("node shared with an unlimited subscription must stay usable")
	}
	if m.CounterFor(hFree).Blocked() {
		t.Fatal("free node must not be blocked")
	}

	// Already disabled: no repeated callback.
	m.Tick()
	if len(fired) != 1 {
		t.Fatalf("callback repeated: %v", fired)
	}

	// Raising the quota unblocks on the next tick.
	w.subs["metered"].Quota = 5000
	m.Tick()
	if m.IsExceeded("metered") || m.CounterFor(hMetered).Blocked() {
		t.Fatal("raised quota should unblock")
	}
}

func TestMeter_ResetAndPersistence(t *testing.T) {
	w := newWorld()
	store := &memStore{rows: map[string]model.SubscriptionTraffic{
		"metered": {SubscriptionID: "metered", UploadBytes: 400, DownloadBytes: 700},
	}}
	m := NewMeter(w.config(store))
	if got := m.Usage("metered").Total(); got != 1100 {
		t.Fatalf("loaded usage = %d", got)
	}
	m.Tick()
	if !m.IsExceeded("metered") || !m.CounterFor(hMetered).Blocked() {
		t.Fatal("loaded usage over quota must block")
	}

	if err := m.Reset("metered", 250); err != nil {
		t.Fatal(err)
	}
	if got := m.Usage("metered"); got.Total() != 250 || m.IsExceeded("metered") || m.CounterFor(hMetered).Blocked() {
		t.Fatalf("after reset usage=%+v exceeded=%v", got, m.IsExceeded("metered"))
	}
	if r := store.rows["metered"]; r.UploadBytes+r.DownloadBytes != 250 {
		t.Fatalf("reset not persisted: %+v", r)
	}

	m.CounterFor(hFree).AddUp(5)
	m.Stop() // final tick + flush
	if r := store.rows["free"]; r.UploadBytes != 5 {
		t.Fatalf("stop did not flush: %+v", r)
	}

	m.Forget("metered")
	if _, ok := store.rows["metered"]; ok {
		t.Fatal("forget must delete persisted usage")
	}
}

func TestWrapConn_CountsAndCutsOnBlock(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := &Counter{}
	conn := WrapConn(a, c)

	go func() {
		buf := make([]byte, 16)
		n, _ := b.Read(buf)
		_, _ = b.Write(buf[:n])
	}()
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if n, err := conn.Read(buf); err != nil || n != 5 {
		t.Fatalf("read n=%d err=%v", n, err)
	}
	if c.up.Load() != 5 || c.down.Load() != 5 {
		t.Fatalf("up=%d down=%d", c.up.Load(), c.down.Load())
	}

	c.blocked.Store(true)
	if _, err := conn.Write([]byte("x")); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("blocked write err = %v", err)
	}
	if _, err := conn.Read(buf); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("blocked read err = %v", err)
	}
	// Half-close on a conn that does not support it must report so.
	if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err == nil {
		t.Fatal("CloseWrite on net.Pipe must report unsupported")
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.00 KiB", 50 << 30: "50.00 GiB"} {
		if got := FormatBytes(n); got != want {
			t.Errorf("FormatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
