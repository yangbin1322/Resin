package sharelink

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Resinat/Resin/internal/subscription"
)

// roundTrip encodes raw into a link, parses it back with Resin's own
// subscription parser and returns the parsed outbound (tag removed).
func roundTrip(t *testing.T, raw string, name string) (string, map[string]any) {
	t.Helper()
	link, err := Encode(json.RawMessage(raw), name)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	nodes, err := subscription.ParseGeneralSubscription([]byte(link))
	if err != nil || len(nodes) != 1 {
		t.Fatalf("parse %q: nodes=%d err=%v", link, len(nodes), err)
	}
	var got map[string]any
	if err := json.Unmarshal(nodes[0].RawOptions, &got); err != nil {
		t.Fatal(err)
	}
	if nodes[0].Tag != name {
		t.Errorf("tag = %q, want %q (link %s)", nodes[0].Tag, name, link)
	}
	delete(got, "tag")
	return link, got
}

func normalize(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "tag")
	return m
}

func TestRoundTripExact(t *testing.T) {
	cases := map[string]string{
		"vless-reality": `{"type":"vless","server":"1.2.3.4","server_port":443,"uuid":"bc912911-ebd1-4df7-85aa-8173ff03637c","flow":"xtls-rprx-vision","tls":{"enabled":true,"server_name":"www.example.com","reality":{"enabled":true,"public_key":"PUBKEY","short_id":"ab12"},"utls":{"enabled":true,"fingerprint":"chrome"}}}`,
		"vless-ws-tls":  `{"type":"vless","server":"cdn.example.com","server_port":443,"uuid":"bc912911-ebd1-4df7-85aa-8173ff03637c","tls":{"enabled":true,"server_name":"sni.example.com"},"transport":{"type":"ws","path":"/ws","headers":{"Host":"h.example.com"}}}`,
		"vless-grpc":    `{"type":"vless","server":"1.2.3.4","server_port":443,"uuid":"bc912911-ebd1-4df7-85aa-8173ff03637c","tls":{"enabled":true,"server_name":"g.example.com"},"transport":{"type":"grpc","service_name":"svc"}}`,
		"vless-plain":   `{"type":"vless","server":"1.2.3.4","server_port":80,"uuid":"bc912911-ebd1-4df7-85aa-8173ff03637c"}`,
		"trojan-ws":     `{"type":"trojan","server":"t.example.com","server_port":443,"password":"p@ss word","tls":{"enabled":true,"server_name":"t.example.com","insecure":true},"transport":{"type":"ws","path":"/tr","headers":{"Host":"t.example.com"}}}`,
		"hy2-obfs":      `{"type":"hysteria2","server":"5.6.7.8","server_port":8443,"password":"secret","tls":{"enabled":true,"server_name":"hy.example.com","insecure":true},"obfs":{"type":"salamander","password":"ob"}}`,
		"http-auth":     `{"type":"http","server":"pool.proxys.io","server_port":10000,"username":"user1","password":"Bra:x/y"}`,
		"ss-aead":       `{"type":"shadowsocks","server":"9.9.9.9","server_port":8388,"method":"aes-256-gcm","password":"pw:with:colons"}`,
		"ss-2022":       `{"type":"shadowsocks","server":"9.9.9.9","server_port":8388,"method":"2022-blake3-aes-128-gcm","password":"YWJjZGVmZ2hpamtsbW5vcA=="}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			link, got := roundTrip(t, raw, "🇺🇸 US | node "+name)
			want := normalize(t, raw)
			if !reflect.DeepEqual(got, want) {
				gb, _ := json.Marshal(got)
				wb, _ := json.Marshal(want)
				t.Errorf("round trip mismatch\nlink: %s\n got: %s\nwant: %s", link, gb, wb)
			}
		})
	}
}

// Fields the parser fills with defaults or normalizes differently; compare
// only the connection-relevant ones.
func TestRoundTripVMess(t *testing.T) {
	raw := `{"type":"vmess","server":"103.14.27.207","server_port":1270,"uuid":"5c040f1d-45db-43bd-8d46-e4950e433735","security":"auto","alter_id":0,"tls":{"enabled":true,"server_name":"xmfhlpy.com"},"transport":{"type":"ws","path":"/v","headers":{"Host":"xmfhlpy.com"}}}`
	link, got := roundTrip(t, raw, "BR vmess")
	if !strings.HasPrefix(link, "vmess://") {
		t.Fatalf("link = %s", link)
	}
	for _, k := range []string{"server", "server_port", "uuid"} {
		if got[k] == nil {
			t.Errorf("missing %s in %v", k, got)
		}
	}
	tls, _ := got["tls"].(map[string]any)
	if tls == nil || tls["server_name"] != "xmfhlpy.com" {
		t.Errorf("tls = %v", got["tls"])
	}
	tr, _ := got["transport"].(map[string]any)
	if tr == nil || tr["type"] != "ws" || tr["path"] != "/v" {
		t.Errorf("transport = %v", got["transport"])
	}
}

func TestFixedFormats(t *testing.T) {
	cases := map[string]string{
		// v2rayN socks format: base64(user:pass) userinfo.
		`{"type":"socks","server":"1.1.1.1","server_port":1080,"username":"u","password":"p"}`:                                                                                           "socks://dTpw@1.1.1.1:1080#s",
		`{"type":"anytls","server":"5.6.7.8","server_port":443,"password":"pw","tls":{"enabled":true,"server_name":"a.example.com","insecure":true}}`:                                    "anytls://pw@5.6.7.8:443?sni=a.example.com&insecure=1#s",
		`{"type":"tuic","server":"5.6.7.8","server_port":443,"uuid":"id","password":"pw","congestion_control":"bbr","tls":{"enabled":true,"server_name":"t.example.com","alpn":["h3"]}}`: "tuic://id:pw@5.6.7.8:443?congestion_control=bbr&sni=t.example.com&alpn=h3#s",
		`{"type":"http","server":"::1","server_port":8080}`: "http://[::1]:8080#s",
	}
	for raw, want := range cases {
		got, err := Encode(json.RawMessage(raw), "s")
		if err != nil || got != want {
			t.Errorf("Encode(%s) = %q, %v; want %q", raw, got, err, want)
		}
	}
}

func TestUnsupported(t *testing.T) {
	_, err := Encode(json.RawMessage(`{"type":"wireguard","server":"1.1.1.1","server_port":51820}`), "x")
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}
