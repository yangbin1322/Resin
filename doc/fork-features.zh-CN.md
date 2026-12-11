[English](fork-features.md) | 简体中文

# Fork 扩展功能说明

本 fork（[yangbin1322/Resin](https://github.com/yangbin1322/Resin)）在上游 [Resinat/Resin](https://github.com/Resinat/Resin) 的基础上增加了以下功能，主要面向「按流量计费的代理（如住宅代理流量包）」与「把健康节点交给客户端使用」两类场景：

| 功能 | 一句话说明 |
|---|---|
| [按订阅禁用主动探测](#1-按订阅禁用主动探测) | 计费代理不做周期性延迟 / 出口探测，避免探测消耗流量 |
| [订阅流量统计与上限](#2-订阅流量统计与上限) | 按订阅统计真实流量（含探测），到达上限自动停用并断开连接 |
| [导出节点分享链接](#3-导出节点分享链接) | 把健康节点导出为 `vless://`、`vmess://` 等链接 / v2rayN 订阅 |
| [网关模式导出](#4-网关模式导出) | 导出指向 Resin 自身的 socks/http 入口，客户端享受粘性与故障切换且看不到上游凭据 |
| [镜像自动构建](#5-镜像与部署) | 推送即测试并构建 `ghcr.io/yangbin1322/resin` 镜像 |

所有新增字段均通过数据库迁移自动添加（state.db 迁移 12、13），老数据可直接升级。

---

## 1. 按订阅禁用主动探测

上游 Resin 会对所有节点做周期性主动探测（默认每 1 小时延迟探测、每 3 小时权威域名探测、每天出口 IP 探测）。对按流量计费的代理，这部分流量会持续消耗套餐。

订阅新增字段 **`active_probe_disabled`**（WebUI：订阅编辑 →「禁用主动探测」）。开启后，**仅被这类订阅持有**的节点：

- 不再进行周期性延迟探测和出口 IP 探测；
- 由事件触发的异步探测（订阅重新启用、模式切换、中继恢复等）同样跳过；
- **仅在以下情况探测一次**：
  - 节点首次加入、还不知道出口 IP 时（否则无法参与路由）；
  - 节点处于熔断状态时，按 `MaxLatencyTestInterval`（默认 1 小时）最多探测一次，用于恢复；
- WebUI / API 中**手动触发**的探测不受影响；
- 若同一节点同时被另一个普通订阅持有，则照常探测。

```bash
# 创建时开启
curl -X POST http://HOST:2260/api/v1/subscriptions \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"residential","source_type":"local","content":"http://user:pass@host:10000","active_probe_disabled":true}'

# 对已有订阅开启
curl -X PATCH http://HOST:2260/api/v1/subscriptions/$SUB_ID \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"active_probe_disabled":true}'
```

> 建议顺序：先开启 `active_probe_disabled`，再导入或启用节点，避免首次全量探测之外的额外流量。

---

## 2. 订阅流量统计与上限

### 统计口径

流量在**每个节点的出站连接**上计数，因此代理请求与主动探测都会被统计——与上游服务商的计费口径一致。节点的流量会累加到所有持有该节点的订阅上。

- 统计值包括上行（`traffic_upload_bytes`）与下行（`traffic_download_bytes`），二者之和为 `traffic_used_bytes`；
- 每 5 秒汇总一次，每 30 秒及关闭时写入 state.db（`subscription_traffic` 表），重启不丢失；
- 统计的是代理协议承载的应用层字节，协议握手等少量额外开销不计入，与服务商数据可能有少许差异，可用「校准」对齐。

### 流量上限

订阅新增字段 **`traffic_quota_bytes`**（WebUI：订阅编辑 →「流量上限 (GB)」，1 GB = 1024³ 字节；0 或留空表示不限）。

- 用量达到上限的 **90%** 时在日志中告警一次；
- 达到 **100%** 时：
  - 订阅被**自动停用**，`last_error` 记录原因；
  - 该订阅（且没有其他未超额订阅持有）的节点被**阻断**：新连接被拒绝，**已有长连接被立即切断**；
- 超额状态下直接启用订阅会被拒绝（HTTP 400）。需先**调高上限**（可与启用在同一个 PATCH 中完成）或**重置/校准用量**；
- 对已启用订阅调低上限到低于当前用量是允许的，订阅会在下一个统计周期被停用。

```bash
# 设置 50 GB 上限
curl -X PATCH http://HOST:2260/api/v1/subscriptions/$SUB_ID \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"traffic_quota_bytes":53687091200}'

# 调高上限并重新启用
curl -X PATCH http://HOST:2260/api/v1/subscriptions/$SUB_ID \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"traffic_quota_bytes":107374182400,"enabled":true}'
```

### 重置 / 校准用量

```
POST /api/v1/subscriptions/{id}/actions/reset-traffic
```

- 空 body：用量清零；
- `{"used_bytes": N}`：把用量设为 N（例如服务商后台显示的已用量），用于校准。

WebUI：订阅详情 →「流量统计」→「重置/校准」。订阅列表的「流量」列显示 `已用 / 上限`，超额时标红。

### 订阅接口新增字段

| 字段 | 类型 | 说明 |
|---|---|---|
| `active_probe_disabled` | bool | 是否禁用主动探测（可写） |
| `traffic_quota_bytes` | int | 流量上限，0 = 不限（可写） |
| `traffic_upload_bytes` | int | 已用上行（只读） |
| `traffic_download_bytes` | int | 已用下行（只读） |
| `traffic_used_bytes` | int | 已用总量（只读） |
| `traffic_quota_exceeded` | bool | 是否已超额（只读） |

---

## 3. 导出节点分享链接

```
GET /api/v1/nodes/export
```

把节点池中的节点转换为客户端可导入的分享链接。支持协议：`vmess`、`vless`（含 reality）、`trojan`、`shadowsocks`（含 2022）、`hysteria2`、`hysteria`、`tuic`、`anytls`、`socks`、`http`。WireGuard、SSH 等没有通用分享格式的节点会被跳过并计入 `skipped`。

### 鉴权

v2rayN 等订阅客户端无法设置请求头，因此该接口额外支持 `?token=`：

- 管理员 Token（`RESIN_ADMIN_TOKEN`）；
- 或**仅导出 Token**：环境变量 `RESIN_EXPORT_TOKEN`。该 Token 只能访问导出接口，访问其他管理 API 会返回 401。

两种 Token 都可以放在 `Authorization: Bearer ...` 头或 `?token=` 参数中。

### 参数

| 参数 | 默认 | 说明 |
|---|---|---|
| `format` | `base64` | `base64`（v2rayN 订阅）/ `plain`（每行一条）/ `json`（含延迟、地区、IP） |
| `platform` / `platform_id` | — | 只导出某个平台可路由的节点 |
| `subscription_id` | — | 只导出某个订阅的节点 |
| `region` | — | 出口地区，如 `us`、`jp` |
| `tag_keyword` | — | 按 `订阅名/节点名` 子串过滤 |
| `healthy` | `true` | `true` / `false` / `all` |
| `max_latency_ms` | — | 只要延迟不高于该值的节点 |
| `types` | — | 只要这些协议，如 `vless,vmess,ss,hy2` |
| `exclude_types` | — | 排除这些协议，如 `http,socks` |
| `sort` | `latency` | `latency`（延迟升序）/ `tag` |
| `limit` | 0（不限） | 最多导出多少条 |
| `name` | 完整 | 节点名格式，默认 `US \| 订阅/节点 \| 123ms`；`tag` 只用原名 |

`types` 与 `exclude_types` 的区别：前者是「只保留」（白名单），后者是「去掉」（黑名单）；同时使用时先按 `types` 保留再按 `exclude_types` 排除。协议名支持简写：`ss`、`hy2`、`socks5`。

### 示例

```text
# v2rayN 订阅：延迟 300ms 以内的美国节点，排除 http/socks
http://HOST:2260/api/v1/nodes/export?token=EXPORT_TOKEN&region=us&max_latency_ms=300&exclude_types=http,socks

# 查看 JSON
curl "http://HOST:2260/api/v1/nodes/export?token=EXPORT_TOKEN&format=json&limit=20"
```

> ⚠️ 原始链接中包含节点凭据。若节点池里有付费代理（如住宅代理），请用 `exclude_types`、`platform` 等参数排除，或改用下面的网关模式。

---

## 4. 网关模式导出

```
GET /api/v1/nodes/export?mode=gateway
```

生成**指向 Resin 自身**的 socks/http 代理入口，而不是原始节点链接。每个「账号」对应一条链接，用户名为 `平台.账号`，密码为 `RESIN_PROXY_TOKEN`。好处：

- 上游节点凭据不会出现在客户端；
- 同一账号保持粘性出口 IP，节点故障时 Resin 自动切换；
- 订阅内容稳定，不随节点增减变化。

| 参数 | 默认 | 说明 |
|---|---|---|
| `platform` | `Default` | 平台名 |
| `count` | 1 | 自动生成的账号数（1–1000） |
| `account_prefix` | `acc` | 自动生成账号名前缀：`acc1`、`acc2`… |
| `accounts` | — | 指定账号名列表，如 `alice,bob`（优先于 `count`） |
| `proto` | `socks` | `socks` / `http` / `both` |
| `host` | 请求的 Host | 客户端连接的地址 |
| `port` | `RESIN_PORT` | 客户端连接的端口 |
| `format` | `base64` | 同上 |

```text
# 5 个粘性出口，给 v2rayN 订阅
http://HOST:2260/api/v1/nodes/export?token=EXPORT_TOKEN&mode=gateway&platform=Resi&count=5
```

生成的链接形如：

```text
socks://<base64(Resi.acc1:PROXY_TOKEN)>@HOST:2260#Resin Resi acc1
http://Resi.acc1:PROXY_TOKEN@HOST:2260#Resin Resi acc1
```

> ⚠️ 网关链接中包含代理 Token，持有导出 Token 的人即可获得代理使用权限，请妥善保管订阅地址。

---

## 5. 镜像与部署

推送到本 fork 的 `master` / `main` / `feat/**` 分支或 `fork-v*` 标签时，GitHub Actions（`.github/workflows/fork-image.yml`）会：

1. 运行 `go vet` 与全部 Go 测试；
2. 构建并推送镜像到 `ghcr.io/yangbin1322/resin`，标签包括：
   - `<分支名>`（如 `feat-metered-probe-and-export`）
   - `sha-<短提交号>`（不可变，推荐用于部署）
   - `fork-latest`（最近一次成功构建）
   - `<标签名>`（如 `fork-v1.0.0`）

Docker Compose 示例：

```yaml
services:
  resin:
    image: ghcr.io/yangbin1322/resin:fork-latest   # 生产建议固定为 sha-xxxxxxx
    container_name: resin
    restart: unless-stopped
    environment:
      RESIN_ADMIN_TOKEN: "change-me-admin"
      RESIN_PROXY_TOKEN: "change-me-proxy"
      RESIN_EXPORT_TOKEN: "change-me-export"   # 可选：仅导出 Token
      RESIN_LISTEN_ADDRESS: 0.0.0.0
      RESIN_PORT: 2260
    ports:
      - "2260:2260"
    volumes:
      - ./data/cache:/var/cache/resin
      - ./data/state:/var/lib/resin
      - ./data/log:/var/log/resin
```

升级：修改镜像标签后执行 `docker compose up -d`。包含数据库迁移的版本升级前建议先停止容器并备份 `data/` 目录。

> 本 fork 的数据库版本高于上游。切回上游官方镜像会丢失上述功能（例如重新开始探测计费代理），且上游可能无法识别新增的迁移版本，请勿随意切换。

---

## 6. 典型场景：住宅代理流量包

1. 导入住宅代理（本地订阅，一行一个 `http://user:pass@host:port`），**同时**开启「禁用主动探测」；
2. 设置「流量上限」为套餐大小（建议略小于实际值），并用服务商后台的已用量「校准」；
3. 新建平台（如 `Resi`），正则过滤 `^订阅名/`；在 `Default` 平台加排除规则 `!^订阅名/`，避免与免费节点混用；
4. 客户端使用网关模式导出的链接，或直接以 `Resi.账号:PROXY_TOKEN` 作为代理认证；
5. 在 WebUI 订阅列表的「流量」列随时查看用量；到达上限会自动停用并断开，不会超额。
