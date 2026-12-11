English | [简体中文](fork-features.zh-CN.md)

# Fork Features

This fork ([yangbin1322/Resin](https://github.com/yangbin1322/Resin)) extends upstream [Resinat/Resin](https://github.com/Resinat/Resin) for two scenarios: **metered proxies** (e.g. residential traffic plans) and **handing healthy nodes to clients**.

| Feature | Summary |
|---|---|
| [Per-subscription active probe opt-out](#1-per-subscription-active-probe-opt-out) | No periodic latency/egress probes on metered proxies |
| [Subscription traffic metering & quota](#2-subscription-traffic-metering--quota) | Real per-subscription traffic (probes included); auto-disable and cut connections at the quota |
| [Share-link export](#3-share-link-export) | Export healthy nodes as `vless://`, `vmess://`… links / v2rayN subscription |
| [Gateway export](#4-gateway-export) | Export socks/http entries pointing at Resin itself: sticky exits, failover, no upstream credentials |
| [Image CI](#5-image--deployment) | Every push is tested and published as `ghcr.io/yangbin1322/resin` |

New fields are added by state.db migrations 12 and 13; existing data upgrades in place.

---

## 1. Per-subscription active probe opt-out

Subscription field **`active_probe_disabled`** (WebUI: *Disable Active Probing*). Nodes held **only** by such subscriptions:

- skip periodic latency and egress probes, and event-triggered async probes (re-enable, mode change, relay recovery…);
- are probed **once** when added without a known egress IP (required for routing), and when circuit-open at most once per `MaxLatencyTestInterval` (default 1h) to recover;
- still accept **manual** probes from the WebUI/API;
- keep normal probing if another regular subscription also holds them.

```bash
curl -X PATCH http://HOST:2260/api/v1/subscriptions/$SUB_ID \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"active_probe_disabled":true}'
```

## 2. Subscription traffic metering & quota

Bytes are counted on **every node outbound connection**, so proxied traffic and probes are both included — the same bytes an upstream provider bills. A node's bytes are added to every subscription holding it. Usage is rolled up every 5s and persisted every 30s and on shutdown.

Subscription field **`traffic_quota_bytes`** (WebUI: *Traffic Quota (GB)*, 1 GB = 1024³ bytes, 0/empty = unlimited):

- at **90%** a one-time warning is logged;
- at **100%** the subscription is **disabled** and its nodes are **blocked**: new dials are refused and **live connections are cut**;
- enabling an over-quota subscription returns 400 — raise the quota (can be done in the same PATCH) or reset usage first;
- lowering the quota of an enabled subscription below its usage is allowed; it is disabled on the next tick.

Reset / calibrate: `POST /api/v1/subscriptions/{id}/actions/reset-traffic` with an empty body (reset to 0) or `{"used_bytes": N}` (e.g. the provider dashboard value).

New subscription response fields: `active_probe_disabled`, `traffic_quota_bytes`, `traffic_upload_bytes`, `traffic_download_bytes`, `traffic_used_bytes`, `traffic_quota_exceeded`.

## 3. Share-link export

`GET /api/v1/nodes/export` converts nodes to share links: `vmess`, `vless` (incl. reality), `trojan`, `shadowsocks` (incl. 2022), `hysteria2`, `hysteria`, `tuic`, `anytls`, `socks`, `http`. Types without a common link format (WireGuard, SSH…) are counted in `skipped`.

**Auth:** the admin token, or the export-only token `RESIN_EXPORT_TOKEN` (cannot access any other admin API), via `Authorization: Bearer` or `?token=` (for subscription clients that cannot set headers).

| Param | Default | Meaning |
|---|---|---|
| `format` | `base64` | `base64` (v2rayN subscription) / `plain` / `json` |
| `platform` / `platform_id` | — | Only nodes routable by this platform |
| `subscription_id` | — | Only this subscription's nodes |
| `region` | — | Egress region, e.g. `us` |
| `tag_keyword` | — | Substring of `subscription/tag` |
| `healthy` | `true` | `true` / `false` / `all` |
| `max_latency_ms` | — | Latency upper bound |
| `types` | — | Allow-list, e.g. `vless,vmess,ss,hy2` |
| `exclude_types` | — | Deny-list, e.g. `http,socks` |
| `sort` | `latency` | `latency` / `tag` |
| `limit` | 0 (all) | Max links |
| `name` | full | `US \| sub/tag \| 123ms`, or `tag` |

```text
http://HOST:2260/api/v1/nodes/export?token=EXPORT_TOKEN&region=us&max_latency_ms=300&exclude_types=http,socks
```

> ⚠️ Raw links contain node credentials. Exclude paid proxies (`exclude_types`, `platform`) or use gateway mode.

## 4. Gateway export

`GET /api/v1/nodes/export?mode=gateway` emits entries that point at **Resin itself**, one per account (`Platform.Account` / `RESIN_PROXY_TOKEN`): upstream credentials stay hidden, each account keeps a sticky exit, and Resin fails over automatically.

| Param | Default | Meaning |
|---|---|---|
| `platform` | `Default` | Platform name |
| `count` | 1 | Generated accounts (1–1000) |
| `account_prefix` | `acc` | Prefix for generated accounts |
| `accounts` | — | Explicit list, e.g. `alice,bob` |
| `proto` | `socks` | `socks` / `http` / `both` |
| `host` / `port` | request Host / `RESIN_PORT` | Address clients connect to |
| `format` | `base64` | As above |

> ⚠️ Gateway links embed the proxy token; anyone holding the export token gains proxy access.

## 5. Image & deployment

Pushes to `master`, `main`, `feat/**` or `fork-v*` tags run `.github/workflows/fork-image.yml`: `go vet` + all Go tests, then publish `ghcr.io/yangbin1322/resin` with tags `<branch>`, `sha-<short>` (immutable, recommended), `fork-latest` and `<tag>`.

```yaml
services:
  resin:
    image: ghcr.io/yangbin1322/resin:fork-latest   # pin sha-xxxxxxx in production
    restart: unless-stopped
    environment:
      RESIN_ADMIN_TOKEN: "change-me-admin"
      RESIN_PROXY_TOKEN: "change-me-proxy"
      RESIN_EXPORT_TOKEN: "change-me-export"   # optional, export-only
      RESIN_LISTEN_ADDRESS: 0.0.0.0
      RESIN_PORT: 2260
    ports: ["2260:2260"]
    volumes:
      - ./data/cache:/var/cache/resin
      - ./data/state:/var/lib/resin
      - ./data/log:/var/log/resin
```

Back up `data/` before upgrades that add migrations. This fork's schema is ahead of upstream; switching back to the upstream image drops these features (metered proxies would be probed again).
