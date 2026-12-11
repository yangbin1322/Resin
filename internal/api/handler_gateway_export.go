package api

import (
	"encoding/base64"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Resinat/Resin/internal/service"
)

// GatewayExportConfig carries what gateway-mode export needs to build links
// that point at Resin itself.
type GatewayExportConfig struct {
	ProxyToken string
	Port       int
}

const maxGatewayAccounts = 1000

// handleGatewayExport serves GET /api/v1/nodes/export?mode=gateway.
//
// Instead of raw node links it emits proxy entries that go through Resin, one
// per account, so clients get sticky exits, health-based failover and never
// see upstream credentials.
//
// Query parameters:
//
//	platform        platform name (default "Default")
//	accounts        comma list of account names, e.g. alice,bob
//	count           number of generated accounts when accounts is empty (default 1, max 1000)
//	account_prefix  prefix for generated accounts (default "acc": acc1, acc2, ...)
//	proto           socks (default) | http | both
//	host            host clients connect to (default: Host of this request)
//	port            port clients connect to (default: RESIN_PORT)
//	format          base64 (default) | plain | json
func handleGatewayExport(w http.ResponseWriter, r *http.Request, cp *service.ControlPlaneService, gw GatewayExportConfig) {
	q := r.URL.Query()
	format, ok := parseExportFormat(w, r)
	if !ok {
		return
	}

	platform := strings.TrimSpace(q.Get("platform"))
	if platform == "" {
		platform = "Default"
	}
	if _, ok := cp.Pool.GetPlatformByName(platform); !ok {
		WriteError(w, http.StatusNotFound, "NOT_FOUND", "platform not found")
		return
	}

	var accounts []string
	if raw := strings.TrimSpace(q.Get("accounts")); raw != "" {
		for _, a := range strings.Split(raw, ",") {
			if a = strings.TrimSpace(a); a != "" {
				accounts = append(accounts, a)
			}
		}
	} else {
		count := 1
		if v := strings.TrimSpace(q.Get("count")); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > maxGatewayAccounts {
				writeInvalidArgument(w, "count: must be an integer between 1 and 1000")
				return
			}
			count = n
		}
		prefix := strings.TrimSpace(q.Get("account_prefix"))
		if prefix == "" {
			prefix = "acc"
		}
		for i := 1; i <= count; i++ {
			accounts = append(accounts, prefix+strconv.Itoa(i))
		}
	}
	if len(accounts) > maxGatewayAccounts {
		writeInvalidArgument(w, "accounts: at most 1000 accounts")
		return
	}
	for _, a := range accounts {
		if strings.ContainsAny(a, ":@/?# \t") {
			writeInvalidArgument(w, "accounts: names must not contain ':', '@', '/', '?', '#' or spaces")
			return
		}
	}

	protos := []string{"socks"}
	switch p := strings.ToLower(strings.TrimSpace(q.Get("proto"))); p {
	case "", "socks", "socks5":
	case "http":
		protos = []string{"http"}
	case "both":
		protos = []string{"socks", "http"}
	default:
		writeInvalidArgument(w, "proto: must be socks, http or both")
		return
	}

	host := strings.TrimSpace(q.Get("host"))
	if host == "" {
		host = r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		writeInvalidArgument(w, "host: cannot determine host, pass ?host=")
		return
	}
	port := gw.Port
	if v := strings.TrimSpace(q.Get("port")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			writeInvalidArgument(w, "port: must be 1-65535")
			return
		}
		port = n
	}
	if port <= 0 {
		writeInvalidArgument(w, "port: cannot determine port, pass ?port=")
		return
	}
	hostPort := net.JoinHostPort(host, strconv.Itoa(port))

	resp := exportResponse{Items: []exportedNode{}}
	for _, account := range accounts {
		user := platform + "." + account
		for _, proto := range protos {
			name := "Resin " + platform + " " + account
			if len(protos) > 1 {
				name += " " + strings.ToUpper(proto)
			}
			var link string
			switch proto {
			case "socks":
				cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + gw.ProxyToken))
				link = "socks://" + cred + "@" + hostPort + "#" + url.PathEscape(name)
			case "http":
				link = "http://" + url.UserPassword(user, gw.ProxyToken).String() + "@" + hostPort + "#" + url.PathEscape(name)
			}
			resp.Items = append(resp.Items, exportedNode{Name: name, Type: proto, Link: link, Healthy: true})
		}
	}
	resp.Total = len(resp.Items)
	writeExport(w, format, resp)
}
