package outbound

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/testutil"
	"github.com/Resinat/Resin/internal/traffic"
)

func TestNodeOutbound_CountsTrafficAndHonoursQuotaBlock(t *testing.T) {
	payload := strings.Repeat("x", 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	entry := newTestEntry(`{"type":"traffic-test"}`)
	pool := &mockPool{}
	pool.addEntry(entry)

	counter := &traffic.Counter{}
	mgr := NewOutboundManager(pool, &testutil.StubOutboundBuilder{})
	mgr.SetTrafficCounter(func(h node.Hash) *traffic.Counter {
		if h != entry.Hash {
			t.Fatalf("unexpected hash %s", h.Hex())
		}
		return counter
	})
	mgr.EnsureNodeOutbound(entry.Hash)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	body, _, err := mgr.Fetch(ctx, entry.Hash, srv.URL)
	if err != nil || len(body) != len(payload) {
		t.Fatalf("fetch: len=%d err=%v", len(body), err)
	}
	up, down := counter.Pending()
	if up <= 0 || down < int64(len(payload)) {
		t.Fatalf("counted up=%d down=%d, want up>0 and down>=%d", up, down, len(payload))
	}

	counter.SetBlocked(true)
	if _, _, err := mgr.Fetch(ctx, entry.Hash, srv.URL); err == nil || !errors.Is(err, traffic.ErrQuotaExceeded) && !strings.Contains(err.Error(), traffic.ErrQuotaExceeded.Error()) {
		t.Fatalf("blocked fetch err = %v", err)
	}
}
