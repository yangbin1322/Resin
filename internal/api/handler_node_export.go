package api

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/service"
	"github.com/Resinat/Resin/internal/sharelink"
)

func outboundType(raw json.RawMessage) string {
	var h struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &h)
	return strings.ToLower(h.Type)
}

// exportedNode is one item of the JSON export format.
type exportedNode struct {
	NodeHash  string   `json:"node_hash"`
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	Link      string   `json:"link"`
	Region    string   `json:"region,omitempty"`
	EgressIP  string   `json:"egress_ip,omitempty"`
	LatencyMs *float64 `json:"latency_ms,omitempty"`
	Healthy   bool     `json:"healthy"`
}

type exportResponse struct {
	Total   int            `json:"total"`
	Skipped int            `json:"skipped"`
	Items   []exportedNode `json:"items"`
}

// ExportAuthMiddleware accepts the admin token or the optional export-only
// token, either as "Authorization: Bearer <token>" or as "?token=<token>"
// (subscription clients such as v2rayN cannot send custom headers).
func ExportAuthMiddleware(adminToken, exportToken string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if adminToken == "" {
			next.ServeHTTP(w, r)
			return
		}
		token := r.URL.Query().Get("token")
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			token = auth[len("Bearer "):]
		}
		if token == "" {
			WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing token")
			return
		}
		if tokenEqual(token, adminToken) || (exportToken != "" && tokenEqual(token, exportToken)) {
			next.ServeHTTP(w, r)
			return
		}
		WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid token")
	})
}

func tokenEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// normalizeExportType maps user-facing aliases to sing-box outbound types.
func normalizeExportType(t string) string {
	switch t = strings.ToLower(strings.TrimSpace(t)); t {
	case "ss":
		return "shadowsocks"
	case "hy2":
		return "hysteria2"
	case "socks5":
		return "socks"
	default:
		return t
	}
}

func parseTypeSet(raw string) map[string]bool {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	set := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		if t := normalizeExportType(part); t != "" {
			set[t] = true
		}
	}
	return set
}

func exportNodeName(n service.NodeSummary, style string) string {
	tag := n.DisplayTag
	if tag == "" && len(n.Tags) > 0 {
		tag = n.Tags[0].Tag
	}
	if style == "tag" {
		return tag
	}
	var b strings.Builder
	if n.Region != "" {
		b.WriteString(strings.ToUpper(n.Region))
		b.WriteString(" | ")
	}
	b.WriteString(tag)
	if n.ReferenceLatencyMs != nil {
		b.WriteString(" | ")
		b.WriteString(strconv.Itoa(int(*n.ReferenceLatencyMs + 0.5)))
		b.WriteString("ms")
	}
	return b.String()
}

// HandleExportNodes returns a handler for GET /api/v1/nodes/export.
//
// Query parameters:
//
//	format          base64 (default, v2rayN subscription) | plain | json
//	platform        platform name   (or platform_id)
//	subscription_id restrict to one subscription
//	region          ISO code, e.g. us
//	tag_keyword     substring match on "<subscription>/<tag>"
//	healthy         true (default) | false | all
//	max_latency_ms  drop nodes slower than this (nodes without latency are dropped)
//	types           comma list, e.g. vless,vmess,trojan,ss,hy2
//	exclude_types   comma list, e.g. http,socks
//	sort            latency (default) | tag
//	limit           max number of links (0 = all)
//	name            full (default: "US | sub/tag | 123ms") | tag
//	mode            nodes (default) | gateway (links pointing at Resin itself;
//	                see handleGatewayExport)
func HandleExportNodes(cp *service.ControlPlaneService, gw GatewayExportConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch strings.ToLower(strings.TrimSpace(q.Get("mode"))) {
		case "", "nodes":
		case "gateway":
			handleGatewayExport(w, r, cp, gw)
			return
		default:
			writeInvalidArgument(w, "mode: must be nodes or gateway")
			return
		}
		filters := service.NodeFilters{}

		if name := strings.TrimSpace(q.Get("platform")); name != "" {
			plat, ok := cp.Pool.GetPlatformByName(name)
			if !ok {
				WriteError(w, http.StatusNotFound, "NOT_FOUND", "platform not found")
				return
			}
			id := plat.ID
			filters.PlatformID = &id
		} else {
			platformID, ok := parseOptionalUUIDQuery(w, r, "platform_id", "platform_id")
			if !ok {
				return
			}
			filters.PlatformID = platformID
		}
		subscriptionID, ok := parseOptionalUUIDQuery(w, r, "subscription_id", "subscription_id")
		if !ok {
			return
		}
		filters.SubscriptionID = subscriptionID
		if v := strings.ToLower(strings.TrimSpace(q.Get("region"))); v != "" {
			filters.Region = &v
		}
		if v := strings.TrimSpace(q.Get("tag_keyword")); v != "" {
			filters.TagKeyword = &v
		}

		healthyMode := strings.ToLower(strings.TrimSpace(q.Get("healthy")))
		switch healthyMode {
		case "", "true", "1":
			healthyMode = "true"
		case "false", "0", "all":
		default:
			writeInvalidArgument(w, "healthy: must be true, false or all")
			return
		}

		var maxLatency float64
		if v := strings.TrimSpace(q.Get("max_latency_ms")); v != "" {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f <= 0 {
				writeInvalidArgument(w, "max_latency_ms: must be a positive number")
				return
			}
			maxLatency = f
		}
		limit := 0
		if v := strings.TrimSpace(q.Get("limit")); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				writeInvalidArgument(w, "limit: must be a non-negative integer")
				return
			}
			limit = n
		}
		format, ok := parseExportFormat(w, r)
		if !ok {
			return
		}
		sortBy := strings.ToLower(strings.TrimSpace(q.Get("sort")))
		if sortBy == "" {
			sortBy = "latency"
		}
		if sortBy != "latency" && sortBy != "tag" {
			writeInvalidArgument(w, "sort: must be latency or tag")
			return
		}
		nameStyle := strings.ToLower(strings.TrimSpace(q.Get("name")))
		includeTypes := parseTypeSet(q.Get("types"))
		excludeTypes := parseTypeSet(q.Get("exclude_types"))

		nodes, err := cp.ListNodes(filters)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		// Filter by health / latency before sorting.
		kept := nodes[:0]
		for _, n := range nodes {
			healthy := n.IsHealthyAndEnabled()
			if healthyMode == "true" && !healthy {
				continue
			}
			if healthyMode == "false" && healthy {
				continue
			}
			if maxLatency > 0 && (n.ReferenceLatencyMs == nil || *n.ReferenceLatencyMs > maxLatency) {
				continue
			}
			kept = append(kept, n)
		}
		nodes = kept

		if sortBy == "latency" {
			slices.SortStableFunc(nodes, func(a, b service.NodeSummary) int {
				switch {
				case a.ReferenceLatencyMs == nil && b.ReferenceLatencyMs == nil:
					return strings.Compare(nodeTagSortKey(a), nodeTagSortKey(b))
				case a.ReferenceLatencyMs == nil:
					return 1
				case b.ReferenceLatencyMs == nil:
					return -1
				case *a.ReferenceLatencyMs < *b.ReferenceLatencyMs:
					return -1
				case *a.ReferenceLatencyMs > *b.ReferenceLatencyMs:
					return 1
				}
				return strings.Compare(a.NodeHash, b.NodeHash)
			})
		} else {
			sortNodeSummaries(nodes, Sorting{SortBy: "tag", SortOrder: "asc"})
		}

		resp := exportResponse{Items: []exportedNode{}}
		for _, n := range nodes {
			if limit > 0 && len(resp.Items) >= limit {
				break
			}
			h, err := node.ParseHex(n.NodeHash)
			if err != nil {
				continue
			}
			entry, ok := cp.Pool.GetEntry(h)
			if !ok || len(entry.RawOptions) == 0 {
				continue
			}
			typ := outboundType(entry.RawOptions)
			if includeTypes != nil && !includeTypes[typ] {
				continue
			}
			if excludeTypes[typ] {
				continue
			}
			link, err := sharelink.Encode(entry.RawOptions, exportNodeName(n, nameStyle))
			if err != nil {
				// Unsupported types (wireguard, ssh, ...) or malformed options.
				resp.Skipped++
				continue
			}
			resp.Items = append(resp.Items, exportedNode{
				NodeHash:  n.NodeHash,
				Name:      exportNodeName(n, nameStyle),
				Type:      typ,
				Link:      link,
				Region:    n.Region,
				EgressIP:  n.EgressIP,
				LatencyMs: n.ReferenceLatencyMs,
				Healthy:   n.IsHealthyAndEnabled(),
			})
		}
		resp.Total = len(resp.Items)
		writeExport(w, format, resp)
	}
}

func parseExportFormat(w http.ResponseWriter, r *http.Request) (string, bool) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "base64"
	}
	if format != "base64" && format != "plain" && format != "json" {
		writeInvalidArgument(w, "format: must be base64, plain or json")
		return "", false
	}
	return format, true
}

// writeExport renders links as a base64 subscription, plain lines or JSON.
func writeExport(w http.ResponseWriter, format string, resp exportResponse) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Resin-Export-Total", strconv.Itoa(resp.Total))
	w.Header().Set("X-Resin-Export-Skipped", strconv.Itoa(resp.Skipped))
	if format == "json" {
		WriteJSON(w, http.StatusOK, resp)
		return
	}
	lines := make([]string, len(resp.Items))
	for i, it := range resp.Items {
		lines[i] = it.Link
	}
	body := strings.Join(lines, "\n")
	if format == "base64" {
		body = base64.StdEncoding.EncodeToString([]byte(body))
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Profile-Update-Interval", "1")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}
