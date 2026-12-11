package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/service"
	"github.com/Resinat/Resin/internal/subscription"
	"github.com/Resinat/Resin/internal/testutil"
)

func TestSubscriptionActiveProbeDisabledContract(t *testing.T) {
	srv, cp, _ := newControlPlaneTestServer(t)
	created := doJSONRequest(t, srv, http.MethodPost, "/api/v1/subscriptions", map[string]any{
		"name": "metered", "source_type": "local", "content": "socks5://127.0.0.1:1080",
		"active_probe_disabled": true,
	}, true)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	body := decodeJSONMap(t, created)
	if body["active_probe_disabled"] != true {
		t.Fatalf("created flag = %v", body["active_probe_disabled"])
	}
	id := body["id"].(string)
	for _, value := range []bool{false, true} {
		patched := doJSONRequest(t, srv, http.MethodPatch, "/api/v1/subscriptions/"+id, map[string]any{"active_probe_disabled": value}, true)
		if patched.Code != http.StatusOK {
			t.Fatalf("patch: %d %s", patched.Code, patched.Body.String())
		}
		if decodeJSONMap(t, patched)["active_probe_disabled"] != value || cp.SubMgr.Lookup(id).ActiveProbeDisabled() != value {
			t.Fatalf("patched flag mismatch, want %v", value)
		}
		rows, err := cp.Engine.ListSubscriptions()
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.ID == id && row.ActiveProbeDisabled != value {
				t.Fatalf("persisted flag = %v, want %v", row.ActiveProbeDisabled, value)
			}
		}
	}
	bad := doJSONRequest(t, srv, http.MethodPatch, "/api/v1/subscriptions/"+id, map[string]any{"active_probe_disabled": "yes"}, true)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid patch: %d", bad.Code)
	}
}

// addExportNode registers a node in sub with the given health.
func addExportNode(t *testing.T, cp *service.ControlPlaneService, sub *subscription.Subscription, raw, tag string, healthy bool, latency time.Duration) node.Hash {
	t.Helper()
	hash := node.HashFromRawOptions([]byte(raw))
	sub.ManagedNodes().StoreNode(hash, subscription.ManagedNode{Tags: []string{tag}})
	cp.Pool.AddNodeFromSub(hash, []byte(raw), sub.ID)
	entry, ok := cp.Pool.GetEntry(hash)
	if !ok {
		t.Fatal("node missing")
	}
	ob := testutil.NewNoopOutbound()
	entry.Outbound.Store(&ob)
	entry.SetEgressIP(netip.MustParseAddr("203.0.113.9"))
	entry.LatencyTable.LoadEntry("cloudflare.com", node.DomainLatencyStats{Ewma: latency, LastUpdated: time.Now()})
	if healthy {
		entry.CircuitOpenSince.Store(0)
	}
	return hash
}

func exportRequest(t *testing.T, srv *Server, path, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestExportNodes(t *testing.T) {
	srv, cp, runtimeCfg := newControlPlaneTestServer(t)
	sub := subscription.NewSubscription("11111111-1111-4111-8111-111111111111", "free", "https://example.com/sub", true, false)
	cp.SubMgr.Register(sub)

	addExportNode(t, cp, sub, `{"type":"vless","server":"1.2.3.4","server_port":443,"uuid":"bc912911-ebd1-4df7-85aa-8173ff03637c","tls":{"enabled":true,"server_name":"a.example.com"}}`, "fast", true, 50*time.Millisecond)
	addExportNode(t, cp, sub, `{"type":"shadowsocks","server":"5.6.7.8","server_port":8388,"method":"aes-256-gcm","password":"pw"}`, "slow", true, 400*time.Millisecond)
	addExportNode(t, cp, sub, `{"type":"trojan","server":"9.9.9.9","server_port":443,"password":"pw","tls":{"enabled":true,"server_name":"t.example.com"}}`, "broken", false, 30*time.Millisecond)
	addExportNode(t, cp, sub, `{"type":"wireguard","server":"8.8.8.8","server_port":51820}`, "wg", true, 20*time.Millisecond)

	// JSON: healthy only, sorted by latency, wireguard skipped as unsupported.
	rec := exportRequest(t, srv, "/api/v1/nodes/export?format=json", testAdminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("json export: %d %s", rec.Code, rec.Body.String())
	}
	var resp exportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Total != 2 || resp.Skipped != 1 {
		t.Fatalf("total=%d skipped=%d items=%+v", resp.Total, resp.Skipped, resp.Items)
	}
	if resp.Items[0].Type != "vless" || resp.Items[1].Type != "shadowsocks" {
		t.Fatalf("unexpected order: %s, %s", resp.Items[0].Type, resp.Items[1].Type)
	}
	if !strings.HasPrefix(resp.Items[0].Link, "vless://") || !strings.Contains(resp.Items[0].Name, "free/fast") {
		t.Fatalf("item0 = %+v", resp.Items[0])
	}

	// Default base64 format via ?token= (what v2rayN uses).
	rec = exportRequest(t, srv, "/api/v1/nodes/export?token="+testAdminToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("base64 export: %d %s", rec.Code, rec.Body.String())
	}
	decoded, err := base64.StdEncoding.DecodeString(rec.Body.String())
	if err != nil {
		t.Fatalf("body is not base64: %v", err)
	}
	lines := strings.Split(string(decoded), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "vless://") || !strings.HasPrefix(lines[1], "ss://") {
		t.Fatalf("decoded lines = %q", lines)
	}

	// Filters.
	for path, want := range map[string]int{
		"/api/v1/nodes/export?format=json&healthy=all":                    3,
		"/api/v1/nodes/export?format=json&healthy=false":                  1,
		"/api/v1/nodes/export?format=json&max_latency_ms=100":             1,
		"/api/v1/nodes/export?format=json&types=ss":                       1,
		"/api/v1/nodes/export?format=json&exclude_types=vless":            1,
		"/api/v1/nodes/export?format=json&limit=1":                        1,
		"/api/v1/nodes/export?format=json&tag_keyword=slow":               1,
		"/api/v1/nodes/export?format=json&healthy=all&types=trojan,vless": 2,
	} {
		rec := exportRequest(t, srv, path, testAdminToken)
		var r exportResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &r) != nil || r.Total != want {
			t.Errorf("%s: code=%d total=%d want %d body=%s", path, rec.Code, r.Total, want, rec.Body.String())
		}
	}

	// Platform by name.
	name := "Exp"
	if _, err := cp.CreatePlatform(service.CreatePlatformRequest{Name: &name, RegexFilters: []string{"^free/fast$"}}); err != nil {
		t.Fatal(err)
	}
	rec = exportRequest(t, srv, "/api/v1/nodes/export?format=plain&platform=Exp", testAdminToken)
	if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), "://") != 1 {
		t.Fatalf("platform export: %d %q", rec.Code, rec.Body.String())
	}
	if rec := exportRequest(t, srv, "/api/v1/nodes/export?platform=Nope", testAdminToken); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown platform: %d", rec.Code)
	}
	if rec := exportRequest(t, srv, "/api/v1/nodes/export?format=xml", testAdminToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad format: %d", rec.Code)
	}

	// Auth.
	if rec := exportRequest(t, srv, "/api/v1/nodes/export", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := exportRequest(t, srv, "/api/v1/nodes/export?token=wrong", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", rec.Code)
	}

	// Export-only token works for export but not for the rest of the API.
	env := *cp.EnvCfg
	env.ExportToken = "export-only-token"
	srv2 := NewServer(0, testAdminToken, service.SystemInfo{}, runtimeCfg, &env, cp, 1<<20, nil, nil)
	if rec := exportRequest(t, srv2, "/api/v1/nodes/export?token=export-only-token", ""); rec.Code != http.StatusOK {
		t.Fatalf("export token on export: %d %s", rec.Code, rec.Body.String())
	}
	if rec := exportRequest(t, srv2, "/api/v1/nodes", "export-only-token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("export token must not unlock admin API: %d", rec.Code)
	}
	if rec := exportRequest(t, srv2, "/api/v1/nodes/export?token="+testAdminToken, ""); rec.Code != http.StatusOK {
		t.Fatalf("admin token on export: %d", rec.Code)
	}
}

func TestExportGatewayMode(t *testing.T) {
	_, cp, runtimeCfg := newControlPlaneTestServer(t)
	env := *cp.EnvCfg
	env.ProxyToken = "proxy-tok"
	srv := NewServer(2260, testAdminToken, service.SystemInfo{}, runtimeCfg, &env, cp, 1<<20, nil, nil)
	name := "Resi"
	if _, err := cp.CreatePlatform(service.CreatePlatformRequest{Name: &name}); err != nil {
		t.Fatal(err)
	}

	rec := exportRequest(t, srv, "/api/v1/nodes/export?mode=gateway&platform=Resi&count=2&proto=both&host=203.0.113.5&format=json", testAdminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("gateway export: %d %s", rec.Code, rec.Body.String())
	}
	var resp exportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Total != 4 {
		t.Fatalf("total = %d items=%+v", resp.Total, resp.Items)
	}
	socks := resp.Items[0].Link
	if !strings.HasPrefix(socks, "socks://") || !strings.Contains(socks, "@203.0.113.5:2260#") {
		t.Fatalf("socks link = %s", socks)
	}
	cred := strings.TrimPrefix(strings.SplitN(socks, "@", 2)[0], "socks://")
	decoded, err := base64.StdEncoding.DecodeString(cred)
	if err != nil || string(decoded) != "Resi.acc1:proxy-tok" {
		t.Fatalf("socks credentials = %q err=%v", decoded, err)
	}
	if resp.Items[1].Link != "http://Resi.acc1:proxy-tok@203.0.113.5:2260#Resin%20Resi%20acc1%20HTTP" {
		t.Fatalf("http link = %s", resp.Items[1].Link)
	}

	// Explicit accounts, default host from request, base64 output.
	rec = exportRequest(t, srv, "/api/v1/nodes/export?mode=gateway&platform=Resi&accounts=alice,bob&proto=http&format=plain", testAdminToken)
	lines := strings.Split(rec.Body.String(), "\n")
	if rec.Code != http.StatusOK || len(lines) != 2 || !strings.HasPrefix(lines[1], "http://Resi.bob:proxy-tok@example.com:2260#") {
		t.Fatalf("explicit accounts: %d %q", rec.Code, rec.Body.String())
	}

	for path, code := range map[string]int{
		"/api/v1/nodes/export?mode=gateway&platform=Nope":              http.StatusNotFound,
		"/api/v1/nodes/export?mode=gateway&platform=Resi&proto=ftp":    http.StatusBadRequest,
		"/api/v1/nodes/export?mode=gateway&platform=Resi&accounts=a:b": http.StatusBadRequest,
		"/api/v1/nodes/export?mode=gateway&platform=Resi&count=0":      http.StatusBadRequest,
		"/api/v1/nodes/export?mode=gateway&platform=Resi&count=1001":   http.StatusBadRequest,
		"/api/v1/nodes/export?mode=weird":                              http.StatusBadRequest,
		"/api/v1/nodes/export?mode=gateway&platform=Resi&port=70000":   http.StatusBadRequest,
		"/api/v1/nodes/export?mode=gateway&platform=Resi&count=1000":   http.StatusOK,
	} {
		if rec := exportRequest(t, srv, path, testAdminToken); rec.Code != code {
			t.Errorf("%s: %d, want %d (%s)", path, rec.Code, code, rec.Body.String())
		}
	}
}
