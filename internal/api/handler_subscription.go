package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Resinat/Resin/internal/service"
)

func subscriptionMatchesKeyword(s service.SubscriptionResponse, keyword string) bool {
	contains := func(v string) bool {
		return strings.Contains(strings.ToLower(v), keyword)
	}

	return contains(s.ID) || contains(s.Name) || contains(s.URL) || contains(s.SourceType)
}

func filterSubscriptionsByKeyword(subs []service.SubscriptionResponse, rawKeyword string) []service.SubscriptionResponse {
	keyword := strings.ToLower(strings.TrimSpace(rawKeyword))
	if keyword == "" {
		return subs
	}
	filtered := make([]service.SubscriptionResponse, 0, len(subs))
	for _, sub := range subs {
		if subscriptionMatchesKeyword(sub, keyword) {
			filtered = append(filtered, sub)
		}
	}
	return filtered
}

func subscriptionSortKey(sortBy string, s service.SubscriptionResponse) string {
	switch sortBy {
	case "created_at":
		return s.CreatedAt
	case "last_checked":
		return s.LastChecked
	case "last_updated":
		return s.LastUpdated
	default:
		return s.Name
	}
}

// HandleListSubscriptions returns a handler for GET /api/v1/subscriptions.
func HandleListSubscriptions(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		enabled, ok := parseBoolQueryOrWriteInvalid(w, r, "enabled")
		if !ok {
			return
		}
		subs, err := cp.ListSubscriptions(enabled)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		subs = filterSubscriptionsByKeyword(subs, r.URL.Query().Get("keyword"))

		sorting, ok := parseSortingOrWriteInvalid(
			w,
			r,
			[]string{"name", "created_at", "last_checked", "last_updated"},
			"created_at",
			"asc",
		)
		if !ok {
			return
		}
		SortSlice(subs, sorting, func(s service.SubscriptionResponse) string {
			return subscriptionSortKey(sorting.SortBy, s)
		})

		pg, ok := parsePaginationOrWriteInvalid(w, r)
		if !ok {
			return
		}
		WritePage(w, http.StatusOK, subs, pg)
	}
}

// HandleGetSubscription returns a handler for GET /api/v1/subscriptions/{id}.
func HandleGetSubscription(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := requireUUIDPathParam(w, r, "id", "subscription_id")
		if !ok {
			return
		}
		s, err := cp.GetSubscription(id)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, s)
	}
}

// HandleCreateSubscription returns a handler for POST /api/v1/subscriptions.
func HandleCreateSubscription(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req service.CreateSubscriptionRequest
		if err := DecodeBody(r, &req); err != nil {
			writeDecodeBodyError(w, err)
			return
		}
		s, err := cp.CreateSubscription(req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusCreated, s)
	}
}

// HandleUpdateSubscription returns a handler for PATCH /api/v1/subscriptions/{id}.
func HandleUpdateSubscription(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := requireUUIDPathParam(w, r, "id", "subscription_id")
		if !ok {
			return
		}
		body, ok := readRawBodyOrWriteInvalid(w, r)
		if !ok {
			return
		}
		s, err := cp.UpdateSubscription(id, body)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, s)
	}
}

// HandleDeleteSubscription returns a handler for DELETE /api/v1/subscriptions/{id}.
func HandleDeleteSubscription(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := requireUUIDPathParam(w, r, "id", "subscription_id")
		if !ok {
			return
		}
		if err := cp.DeleteSubscription(id); err != nil {
			writeServiceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// HandleRefreshSubscription returns a handler for POST /api/v1/subscriptions/{id}/actions/refresh.
func HandleRefreshSubscription(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := requireUUIDPathParam(w, r, "id", "subscription_id")
		if !ok {
			return
		}
		if err := cp.RefreshSubscription(id); err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

// HandleResetSubscriptionTraffic returns a handler for
// POST /api/v1/subscriptions/{id}/actions/reset-traffic.
// Optional body: {"used_bytes": N} to calibrate against the provider dashboard.
func HandleResetSubscriptionTraffic(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := requireUUIDPathParam(w, r, "id", "subscription_id")
		if !ok {
			return
		}
		raw, ok := readRawBodyOrWriteInvalid(w, r)
		if !ok {
			return
		}
		var used int64
		if len(strings.TrimSpace(string(raw))) > 0 {
			var body struct {
				UsedBytes *int64 `json:"used_bytes"`
			}
			dec := json.NewDecoder(strings.NewReader(string(raw)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&body); err != nil {
				writeInvalidArgument(w, "invalid request body: "+err.Error())
				return
			}
			if body.UsedBytes != nil {
				used = *body.UsedBytes
			}
		}
		resp, err := cp.ResetSubscriptionTraffic(id, used)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, resp)
	}
}

// HandleCleanupSubscriptionCircuitOpenNodes returns a handler for
// POST /api/v1/subscriptions/{id}/actions/cleanup-circuit-open-nodes.
func HandleCleanupSubscriptionCircuitOpenNodes(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := requireUUIDPathParam(w, r, "id", "subscription_id")
		if !ok {
			return
		}
		cleanedCount, err := cp.CleanupSubscriptionCircuitOpenNodes(id)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, map[string]int{"cleaned_count": cleanedCount})
	}
}
