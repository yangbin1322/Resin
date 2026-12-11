package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/service"
	"github.com/Resinat/Resin/internal/subscription"
	"github.com/Resinat/Resin/internal/traffic"
)

// attachMeter mirrors cmd/resin newTrafficMeter for the test control plane.
func attachMeter(cp *service.ControlPlaneService) *traffic.Meter {
	m := traffic.NewMeter(traffic.Config{
		Store: cp.Engine,
		HoldersOf: func(h node.Hash) []string {
			entry, ok := cp.Pool.GetEntry(h)
			if !ok {
				return nil
			}
			return entry.SubscriptionIDs()
		},
		NodesOf: func(id string) []node.Hash {
			sub := cp.SubMgr.Lookup(id)
			if sub == nil {
				return nil
			}
			var out []node.Hash
			sub.ManagedNodes().RangeNodes(func(h node.Hash, _ subscription.ManagedNode) bool {
				out = append(out, h)
				return true
			})
			return out
		},
		SubInfo: func(id string) (traffic.SubInfo, bool) {
			sub := cp.SubMgr.Lookup(id)
			if sub == nil {
				return traffic.SubInfo{}, false
			}
			return traffic.SubInfo{Name: sub.Name(), Enabled: sub.Enabled(), Quota: sub.TrafficQuotaBytes()}, true
		},
	})
	m.SetOnQuotaExceeded(func(id string, _, _ int64) {
		_, _ = cp.UpdateSubscription(id, json.RawMessage(`{"enabled":false}`))
	})
	cp.Traffic = m
	return m
}

func TestSubscriptionTrafficQuotaFlow(t *testing.T) {
	srv, cp, _ := newControlPlaneTestServer(t)
	meter := attachMeter(cp)

	created := doJSONRequest(t, srv, http.MethodPost, "/api/v1/subscriptions", map[string]any{
		"name": "metered", "source_type": "local", "content": "http://127.0.0.1:1",
		"traffic_quota_bytes": 1000,
	}, true)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	body := decodeJSONMap(t, created)
	if body["traffic_quota_bytes"] != float64(1000) || body["traffic_used_bytes"] != float64(0) {
		t.Fatalf("created = %v", body)
	}
	id := body["id"].(string)
	path := "/api/v1/subscriptions/" + id

	raw := []byte(`{"type":"http","server":"127.0.0.1","server_port":1}`)
	hash := node.HashFromRawOptions(raw)
	cp.SubMgr.Lookup(id).ManagedNodes().StoreNode(hash, subscription.ManagedNode{Tags: []string{"p1"}})
	cp.Pool.AddNodeFromSub(hash, raw, id)

	meter.CounterFor(hash).AddUp(300)
	meter.CounterFor(hash).AddDown(1200)
	meter.Tick()

	body = decodeJSONMap(t, doJSONRequest(t, srv, http.MethodGet, path, nil, true))
	if body["enabled"] != false || body["traffic_quota_exceeded"] != true || body["traffic_used_bytes"] != float64(1500) {
		t.Fatalf("after quota: %v", body)
	}
	if !meter.CounterFor(hash).Blocked() {
		t.Fatal("node must be blocked once over quota")
	}

	if rec := doJSONRequest(t, srv, http.MethodPatch, path, map[string]any{"enabled": true}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("enable over quota should be refused: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(t, srv, http.MethodPatch, path, map[string]any{"traffic_quota_bytes": -1}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative quota: %d", rec.Code)
	}

	// Raising the quota in the same patch allows enabling.
	rec := doJSONRequest(t, srv, http.MethodPatch, path, map[string]any{"enabled": true, "traffic_quota_bytes": 5000}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("raise+enable: %d %s", rec.Code, rec.Body.String())
	}
	meter.Tick()
	if meter.CounterFor(hash).Blocked() {
		t.Fatal("raised quota should unblock")
	}

	// Calibrate usage from the provider dashboard.
	rec = doJSONRequest(t, srv, http.MethodPost, path+"/actions/reset-traffic", map[string]any{"used_bytes": 4200}, true)
	if rec.Code != http.StatusOK || decodeJSONMap(t, rec)["traffic_used_bytes"] != float64(4200) {
		t.Fatalf("calibrate: %d %s", rec.Code, rec.Body.String())
	}
	// Empty body resets to zero.
	rec = doJSONRequest(t, srv, http.MethodPost, path+"/actions/reset-traffic", nil, true)
	if rec.Code != http.StatusOK || decodeJSONMap(t, rec)["traffic_used_bytes"] != float64(0) {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(t, srv, http.MethodPost, path+"/actions/reset-traffic", map[string]any{"bogus": 1}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", rec.Code)
	}

	// Lowering the quota below current usage on an enabled subscription is
	// accepted; the meter disables it on the next tick.
	if rec := doJSONRequest(t, srv, http.MethodPost, path+"/actions/reset-traffic", map[string]any{"used_bytes": 100}, true); rec.Code != http.StatusOK {
		t.Fatalf("calibrate: %d", rec.Code)
	}
	if rec := doJSONRequest(t, srv, http.MethodPatch, path, map[string]any{"traffic_quota_bytes": 50}, true); rec.Code != http.StatusOK {
		t.Fatalf("lower quota on enabled sub: %d %s", rec.Code, rec.Body.String())
	}
	meter.Tick()
	if body := decodeJSONMap(t, doJSONRequest(t, srv, http.MethodGet, path, nil, true)); body["enabled"] != false {
		t.Fatalf("lowered quota should disable: %v", body)
	}
	if rec := doJSONRequest(t, srv, http.MethodPatch, path, map[string]any{"traffic_quota_bytes": 5000, "enabled": true}, true); rec.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body.String())
	}

	// Persisted across a reload.
	rows, err := cp.Engine.ListSubscriptions()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == id && r.TrafficQuotaBytes != 5000 {
			t.Fatalf("persisted quota = %d", r.TrafficQuotaBytes)
		}
	}

	// Deleting the subscription drops its usage row.
	if rec := doJSONRequest(t, srv, http.MethodDelete, path, nil, true); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}
	usage, _ := cp.Engine.ListSubscriptionTraffic()
	for _, u := range usage {
		if u.SubscriptionID == id {
			t.Fatal("usage row must be deleted with the subscription")
		}
	}
}
