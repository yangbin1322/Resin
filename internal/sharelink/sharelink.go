// Package sharelink converts sing-box outbound options (as stored in the node
// pool) back into client share links (vmess://, vless://, ss://, ...) that
// v2rayN / v2rayNG / Shadowrocket style clients can import.
package sharelink

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// ErrUnsupported is returned for outbound types without a share-link format.
var ErrUnsupported = errors.New("unsupported outbound type")

// listable decodes either a JSON string or an array of strings.
type listable []string

func (l *listable) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		if one != "" {
			*l = []string{one}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*l = many
	return nil
}

func (l listable) first() string {
	for _, v := range l {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

type tlsOptions struct {
	Enabled    bool     `json:"enabled"`
	ServerName string   `json:"server_name"`
	Insecure   bool     `json:"insecure"`
	ALPN       listable `json:"alpn"`
	UTLS       *struct {
		Enabled     bool   `json:"enabled"`
		Fingerprint string `json:"fingerprint"`
	} `json:"utls"`
	Reality *struct {
		Enabled   bool   `json:"enabled"`
		PublicKey string `json:"public_key"`
		ShortID   string `json:"short_id"`
	} `json:"reality"`
}

type transportOptions struct {
	Type                string              `json:"type"`
	Path                string              `json:"path"`
	Host                listable            `json:"host"`
	Headers             map[string]listable `json:"headers"`
	ServiceName         string              `json:"service_name"`
	MaxEarlyData        uint32              `json:"max_early_data"`
	EarlyDataHeaderName string              `json:"early_data_header_name"`
}

type outbound struct {
	Type       string `json:"type"`
	Server     string `json:"server"`
	ServerPort uint16 `json:"server_port"`

	UUID     string `json:"uuid"`
	Password string `json:"password"`
	Username string `json:"username"`
	Version  string `json:"version"`

	// vmess
	Security string `json:"security"`
	AlterID  int    `json:"alter_id"`
	// vless
	Flow string `json:"flow"`
	// shadowsocks
	Method     string `json:"method"`
	Plugin     string `json:"plugin"`
	PluginOpts string `json:"plugin_opts"`
	// hysteria / hysteria2
	ServerPorts listable        `json:"server_ports"`
	UpMbps      int             `json:"up_mbps"`
	DownMbps    int             `json:"down_mbps"`
	Auth        string          `json:"auth_str"`
	Obfs        json.RawMessage `json:"obfs"`
	// tuic
	CongestionControl string `json:"congestion_control"`
	UDPRelayMode      string `json:"udp_relay_mode"`

	TLS       *tlsOptions       `json:"tls"`
	Transport *transportOptions `json:"transport"`
}

// Encode converts one sing-box outbound JSON into a share link named name.
func Encode(raw json.RawMessage, name string) (string, error) {
	var ob outbound
	if err := json.Unmarshal(raw, &ob); err != nil {
		return "", fmt.Errorf("decode outbound: %w", err)
	}
	if ob.Server == "" || ob.ServerPort == 0 {
		return "", fmt.Errorf("outbound missing server/port")
	}
	switch strings.ToLower(ob.Type) {
	case "vmess":
		return encodeVMess(ob, name)
	case "vless":
		return encodeVLESS(ob, name), nil
	case "trojan":
		return encodeTrojan(ob, name), nil
	case "shadowsocks":
		return encodeShadowsocks(ob, name)
	case "hysteria2":
		return encodeHysteria2(ob, name), nil
	case "hysteria":
		return encodeHysteria(ob, name), nil
	case "tuic":
		return encodeTUIC(ob, name), nil
	case "anytls":
		return encodeAnyTLS(ob, name), nil
	case "socks":
		return encodeSocks(ob, name), nil
	case "http":
		return encodeHTTP(ob, name), nil
	default:
		return "", fmt.Errorf("%w: %s", ErrUnsupported, ob.Type)
	}
}

// ---------------------------------------------------------------------------
// helpers

func hostPort(ob outbound) string {
	return net.JoinHostPort(ob.Server, strconv.Itoa(int(ob.ServerPort)))
}

func fragment(name string) string {
	if name == "" {
		return ""
	}
	return "#" + url.PathEscape(name)
}

// buildQuery encodes params in insertion order, skipping empty values.
type query struct{ keys, vals []string }

func (q *query) set(k, v string) {
	if v == "" {
		return
	}
	q.keys = append(q.keys, k)
	q.vals = append(q.vals, v)
}

func (q *query) encode() string {
	if len(q.keys) == 0 {
		return ""
	}
	var b strings.Builder
	for i, k := range q.keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(q.vals[i]))
	}
	return "?" + b.String()
}

func (t *tlsOptions) sni() string {
	if t == nil {
		return ""
	}
	return t.ServerName
}

func (t *tlsOptions) fingerprint() string {
	if t == nil || t.UTLS == nil || !t.UTLS.Enabled {
		return ""
	}
	return t.UTLS.Fingerprint
}

func (t *tlsOptions) alpn() string {
	if t == nil {
		return ""
	}
	return strings.Join(t.ALPN, ",")
}

func (t *tlsOptions) reality() bool {
	return t != nil && t.Reality != nil && t.Reality.Enabled
}

func boolFlag(v bool) string {
	if v {
		return "1"
	}
	return ""
}

// transportFields returns (network, host, path, serviceName) in the
// v2rayN share-link vocabulary.
func transportFields(t *transportOptions) (network, host, path string) {
	if t == nil || t.Type == "" {
		return "tcp", "", ""
	}
	switch t.Type {
	case "ws":
		network = "ws"
		if h := t.Headers["Host"].first(); h != "" {
			host = h
		} else if h := t.Headers["host"].first(); h != "" {
			host = h
		}
		path = t.Path
		if t.MaxEarlyData > 0 {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			if path == "" {
				path = "/"
			}
			path += sep + "ed=" + strconv.FormatUint(uint64(t.MaxEarlyData), 10)
		}
	case "grpc":
		network = "grpc"
		path = t.ServiceName
	case "http":
		network = "h2"
		host = strings.Join(t.Host, ",")
		path = t.Path
	case "httpupgrade":
		network = "httpupgrade"
		host = t.Host.first()
		path = t.Path
	case "quic":
		network = "quic"
	default:
		network = t.Type
	}
	return network, host, path
}

// applyStdTransport fills the query keys shared by vless:// and trojan://.
func applyStdTransport(q *query, t *transportOptions) {
	network, host, path := transportFields(t)
	q.set("type", network)
	if network == "grpc" {
		q.set("serviceName", path)
		q.set("mode", "gun")
		return
	}
	q.set("host", host)
	q.set("path", path)
}

// ---------------------------------------------------------------------------
// encoders

func encodeVMess(ob outbound, name string) (string, error) {
	network, host, path := transportFields(ob.Transport)
	security := ob.Security
	if security == "" {
		security = "auto"
	}
	v := map[string]string{
		"v":    "2",
		"ps":   name,
		"add":  ob.Server,
		"port": strconv.Itoa(int(ob.ServerPort)),
		"id":   ob.UUID,
		"aid":  strconv.Itoa(ob.AlterID),
		"scy":  security,
		"net":  network,
		"type": "none",
		"host": host,
		"path": path,
		"tls":  "",
	}
	if network == "grpc" {
		v["type"] = "gun"
	}
	if ob.TLS != nil && ob.TLS.Enabled {
		v["tls"] = "tls"
		v["sni"] = ob.TLS.sni()
		v["alpn"] = ob.TLS.alpn()
		v["fp"] = ob.TLS.fingerprint()
		if ob.TLS.Insecure {
			v["allowInsecure"] = "1"
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return "vmess://" + base64.StdEncoding.EncodeToString(b), nil
}

func encodeVLESS(ob outbound, name string) string {
	q := &query{}
	q.set("encryption", "none")
	q.set("flow", ob.Flow)
	switch {
	case ob.TLS.reality():
		q.set("security", "reality")
		q.set("sni", ob.TLS.sni())
		fp := ob.TLS.fingerprint()
		if fp == "" {
			fp = "chrome"
		}
		q.set("fp", fp)
		q.set("pbk", ob.TLS.Reality.PublicKey)
		q.set("sid", ob.TLS.Reality.ShortID)
	case ob.TLS != nil && ob.TLS.Enabled:
		q.set("security", "tls")
		q.set("sni", ob.TLS.sni())
		q.set("fp", ob.TLS.fingerprint())
		q.set("alpn", ob.TLS.alpn())
		q.set("allowInsecure", boolFlag(ob.TLS.Insecure))
	default:
		q.set("security", "none")
	}
	applyStdTransport(q, ob.Transport)
	return "vless://" + url.PathEscape(ob.UUID) + "@" + hostPort(ob) + q.encode() + fragment(name)
}

func encodeTrojan(ob outbound, name string) string {
	q := &query{}
	if ob.TLS.reality() {
		q.set("security", "reality")
		q.set("sni", ob.TLS.sni())
		q.set("fp", ob.TLS.fingerprint())
		q.set("pbk", ob.TLS.Reality.PublicKey)
		q.set("sid", ob.TLS.Reality.ShortID)
	} else {
		q.set("security", "tls")
		q.set("sni", ob.TLS.sni())
		q.set("fp", ob.TLS.fingerprint())
		q.set("alpn", ob.TLS.alpn())
		if ob.TLS != nil {
			q.set("allowInsecure", boolFlag(ob.TLS.Insecure))
		}
	}
	applyStdTransport(q, ob.Transport)
	return "trojan://" + url.PathEscape(ob.Password) + "@" + hostPort(ob) + q.encode() + fragment(name)
}

func encodeShadowsocks(ob outbound, name string) (string, error) {
	if ob.Method == "" {
		return "", fmt.Errorf("shadowsocks: missing method")
	}
	var userinfo string
	if strings.HasPrefix(ob.Method, "2022-") {
		// SIP022: userinfo must be percent-encoded, not base64.
		userinfo = url.PathEscape(ob.Method) + ":" + url.PathEscape(ob.Password)
	} else {
		userinfo = base64.RawURLEncoding.EncodeToString([]byte(ob.Method + ":" + ob.Password))
	}
	q := &query{}
	if ob.Plugin != "" {
		plugin := ob.Plugin
		if ob.PluginOpts != "" {
			plugin += ";" + ob.PluginOpts
		}
		q.set("plugin", plugin)
	}
	return "ss://" + userinfo + "@" + hostPort(ob) + q.encode() + fragment(name), nil
}

func encodeHysteria2(ob outbound, name string) string {
	q := &query{}
	q.set("sni", ob.TLS.sni())
	if ob.TLS != nil {
		q.set("insecure", boolFlag(ob.TLS.Insecure))
	}
	q.set("alpn", ob.TLS.alpn())
	if len(ob.Obfs) > 0 {
		var obfs struct {
			Type     string `json:"type"`
			Password string `json:"password"`
		}
		if json.Unmarshal(ob.Obfs, &obfs) == nil && obfs.Type != "" {
			q.set("obfs", obfs.Type)
			q.set("obfs-password", obfs.Password)
		}
	}
	if len(ob.ServerPorts) > 0 {
		q.set("mport", strings.ReplaceAll(strings.Join(ob.ServerPorts, ","), ":", "-"))
	}
	return "hysteria2://" + url.PathEscape(ob.Password) + "@" + hostPort(ob) + q.encode() + fragment(name)
}

func encodeHysteria(ob outbound, name string) string {
	q := &query{}
	q.set("protocol", "udp")
	q.set("auth", ob.Auth)
	q.set("peer", ob.TLS.sni())
	if ob.TLS != nil {
		q.set("insecure", boolFlag(ob.TLS.Insecure))
	}
	if ob.UpMbps > 0 {
		q.set("upmbps", strconv.Itoa(ob.UpMbps))
	}
	if ob.DownMbps > 0 {
		q.set("downmbps", strconv.Itoa(ob.DownMbps))
	}
	q.set("alpn", ob.TLS.alpn())
	if len(ob.Obfs) > 0 {
		var obfs string
		if json.Unmarshal(ob.Obfs, &obfs) == nil {
			q.set("obfsParam", obfs)
		}
	}
	return "hysteria://" + hostPort(ob) + q.encode() + fragment(name)
}

func encodeTUIC(ob outbound, name string) string {
	q := &query{}
	q.set("congestion_control", ob.CongestionControl)
	q.set("udp_relay_mode", ob.UDPRelayMode)
	q.set("sni", ob.TLS.sni())
	q.set("alpn", ob.TLS.alpn())
	if ob.TLS != nil {
		q.set("allow_insecure", boolFlag(ob.TLS.Insecure))
	}
	userinfo := url.PathEscape(ob.UUID) + ":" + url.PathEscape(ob.Password)
	return "tuic://" + userinfo + "@" + hostPort(ob) + q.encode() + fragment(name)
}

func encodeAnyTLS(ob outbound, name string) string {
	q := &query{}
	q.set("sni", ob.TLS.sni())
	q.set("fp", ob.TLS.fingerprint())
	if ob.TLS != nil {
		q.set("insecure", boolFlag(ob.TLS.Insecure))
	}
	return "anytls://" + url.PathEscape(ob.Password) + "@" + hostPort(ob) + q.encode() + fragment(name)
}

func encodeSocks(ob outbound, name string) string {
	// v2rayN format: socks://base64(user:pass)@host:port#name
	userinfo := ""
	if ob.Username != "" || ob.Password != "" {
		userinfo = base64.StdEncoding.EncodeToString([]byte(ob.Username+":"+ob.Password)) + "@"
	}
	return "socks://" + userinfo + hostPort(ob) + fragment(name)
}

func encodeHTTP(ob outbound, name string) string {
	scheme := "http"
	if ob.TLS != nil && ob.TLS.Enabled {
		scheme = "https"
	}
	userinfo := ""
	if ob.Username != "" || ob.Password != "" {
		userinfo = url.UserPassword(ob.Username, ob.Password).String() + "@"
	}
	return scheme + "://" + userinfo + hostPort(ob) + fragment(name)
}
