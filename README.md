# WebServer (Go)

这是一个基于 Go 语言开发的高性能前端服务器，专门针对 **Cloudflare CDN** 与 **直连模式 (Let's Encrypt 自动证书)** 双轨并行优化定制。项目集成了 WebSocket 转发、gRPC 支持、多域名动态路由以及静态文件托管功能。新版本已全面支持根据配置自动识别并动态切换本地长期证书与 Let's Encrypt 自动申请机制。

### 核心特性

- **双轨证书与代理模式**:
  - **CDN 模式**: 充分利用 Cloudflare 的网络加速与安全防护，结合自建 Workers 有效解决 ECH 缓存过期导致的网络连通性问题。证书由本地 `certs` 目录的源服务器证书提供支持。
  - **直连模式 (Let's Encrypt)**: 完美集成 Let's Encrypt 自动证书申请与续签机制。当开启白名单校验且匹配域名时，服务器自动截获 80 端口流量完成 HTTP-01 验证，下发证书并自动缓存至 `autocerts` 目录。
- **智能协议转发**:
  - **WebSocket**: 针对 `/ws` 路径深度优化，完美支持 V2Ray 等协议的持久连接，通过 `FlushInterval: -1` 实现数据的实时零延迟透传。路由命中要求请求同时携带 `Upgrade: websocket` 与 `Connection: Upgrade` 头（RFC 6455 升级校验）。**注意 HTTP/2 限制**：WebSocket over HTTP/2（RFC 8441 extended CONNECT）不携带 Upgrade 头，此类请求不会命中 WebSocket 路由而落入静态文件处理（404）；V2Ray 客户端通常使用 HTTP/1.1，实际影响极小。
  - **RESTful API**: 精准区分 `/getapi` 和 `/postapi` 并将其高效转发至不同的后端服务端口。
  - **gRPC**: 完美支持 `/grpcapi` 路径的高性能流量转发。
  - **SearXNG 搜索**: 自动拦截 `/sxng` 路径并进行本地代理转发。
- **静态文件托管**: 默认将未匹配其他路由的根路径 `/` 映射到本地的 `./html` 目录；出于安全考虑，**目录列表已禁用**（目录请求一律返回 404，不展示目录结构、不自动服务 `index.html`），且静态目录内 `config.json`、`v5_conf.json`、`server_conf.json`、`acme_dns_auth` 等已知凭据文件一律拒绝公开访问（返回 404）。
- **HTTP 自动重定向**: 80 端口默认将普通 HTTP 流量安全地执行 301 永久重定向至 HTTPS，并在 Let's Encrypt 验证时智能让行。

### 运行前置条件

在部署和运行本项目之前，**必须**依次确认并满足以下前置条件：

**通用条件：**

1. **必须拥有自有域名**: 项目运行必须绑定并依赖自有的独立域名。
2. **脚本安全审查**: 在将 `deploy.sh` 复制到服务器运行之前，**必须先行查看、逐行审计并完全理解 `deploy.sh` 中的每一行命令**，切勿盲目执行。

**若选择 CDN 模式 (推荐)：** 3. **域名接入 Cloudflare CDN**: 域名必须已开启 Cloudflare 的 CDN 代理（即小黄云状态），并将解析准确指向服务器的真实 IP。4. **配置源服务器证书**: 必须在 Cloudflare 后台生成“源服务器证书”（Origin Certificate），并将获取的证书文件放入 `certs` 文件夹下。5. **防火墙限制源站访问（重要）**: 必须通过防火墙（iptables / nftables / 云安全组等）将源站 80/443 端口配置为**仅接受 Cloudflare 官方 IP 段**（权威列表见 <https://www.cloudflare.com/ips/>），拒绝其余所有入站连接。否则攻击者可绕过 CDN 直连源站，伪造 `Host` 触发 301 开放重定向、伪造 `X-Forwarded-For` 头绕过每 IP 限流。`deploy.sh` 在 CDN 模式部署时会询问并自动配置（默认开启，支持 ufw / firewalld / iptables，网段实时拉取官方列表）；代码层另有 `cdnOnly` 配置项兜底（见下方配置文件说明，CDN 模式下默认启用）：80/443 在应用层强制校验连接来源必须属于 Cloudflare IP 段，即使防火墙配置遗漏也无法直连绕过。

- **自动同步**: 在运行 `deploy.sh` 脚本前，可将 `certs` 文件夹与 `deploy.sh` 放在同一目录下，脚本会自动将证书复制到目标部署目录。

6. **自建 Cloudflare Workers 服务**: 必须在 Cloudflare 上建立并配置用于解析 ECH 的 Workers 服务。此举是为了解决“先有鸡还是先有蛋”的问题（即当 ECH 过期后无法直接科学上网，导致无法访问官方的 ECH 解析服务，必须通过自建的 Workers 服务来进行中转解析）。

**若选择直连模式 (非 CDN)：** 7. **直接解析**: 域名必须直接解析至本服务器 IP（不可开启 CDN 代理）。8. **端口开放**: 服务器的 80 和 443 端口必须对外开放，以确保 Let's Encrypt 证书申请（HTTP-01 挑战）流程不被拦截。

### 自动化部署与目录结构

新版交互式部署脚本 `./deploy.sh` 运行流程：

1. 强制确认前期准备工作。
2. 动态询问是否使用 CDN 代理，并据此决定证书策略与客户端连接参数 (域名、IP、ECH 域名配置等)。
3. 自动生成服务端与 Windows 客户端对应的配置文件。其中客户端 `config.json`（含 VLESS UUID）生成在静态目录之外的 `client/` 目录，不会被公开下载；旧版本部署若曾把 `config.json` 生成在 `html/windows/` 下，脚本会自动将其迁移到 `client/`。

建议将项目统一部署在 `/usr/local/myserver/` 目录下，以确保环境的一致性与规范性。

```text
/usr/local/myserver/
├── webServer/
│   ├── webServer          # 编译后的 Go 可执行文件
│   ├── server_conf.json   # 动态生成的配置文件
│   ├── html/              # 静态文件根目录（Windows/Android 客户端程序下载目录）
│   ├── client/            # 客户端配置 config.json（含 UUID，不在静态目录，不公开）
│   ├── certs/             # Cloudflare 源服务器证书存放目录 (CDN 模式用)
│   └── autocerts/         # Let's Encrypt 自动证书缓存目录 (直连模式自动生成)
└── v5-result/
    ├── v5-result          # 后端核心组件
    └── v5_conf.json       # 服务端配置文件
```

### 安全提示（VLESS UUID）

- `v5_conf.json` 与客户端 `config.json` 中的 `id`（UUID）是 VLESS 的**唯一认证凭据**：任何拿到 UUID 的人都能使用你的代理，服务器 IP 可能被滥用甚至封禁。
- `deploy.sh` 将客户端 `config.json` 生成在 `client/` 目录（静态目录之外），`webServer` 也会拦截静态目录内 `config.json` 的公开访问，双重防止凭据泄露。
- 请通过 `scp` 等安全方式将 `config.json` 复制到客户端，**切勿**将其放入 `html/` 静态目录或通过公开链接分发。
- **请修改默认生成的 UUID**：部署后建议自行生成新的 UUID，同步更新 `v5_conf.json` 与客户端 `config.json`，再重启 `v5-result` 服务与客户端。
- **若 UUID 已泄露，请立即更换**：重新生成 UUID 并同步更新上述两个文件，重启 `v5-result` 服务与客户端。

### 配置文件说明 (server_conf.json)

- 端口字段（`v2rayPort` / `getApiPort` / `postApiPort` / `grpcApiPort` / `searxPort`）：兼容字符串（`"10001"`，历史写法）与数字（`10001`）两种形式；启动时统一校验必须在 1-65535 范围内，非法端口进程立即报错退出（fail-fast）。
- `"isWs"`: 配置用于 V2Ray 等协议的 WebSocket 路径（如 `/ws`）。注意：该 JSON 键名为历史遗留命名（并非布尔含义），代码中对应字段已重命名为 `WsPath`；键名保持不变以兼容旧配置。
- `"searxPort"`: SearXNG 搜索后端（`/sxng` 转发目标）的本地端口。
- `"isServers"` 与 `"servers"` 用于双轨路由策略控制（`isServers` 同为历史遗留键名，代码中对应字段已重命名为 `UseAutoCert`）：
  - **CDN 模式 (`"isServers": false`)**: 关闭域名白名单校验，所有 SNI 域名请求均回退使用本地 `certs` 目录下的长期证书。
  - **直连模式 (`"isServers": true`)**: 开启域名白名单机制。如果请求域名存在于 `"servers"` 列表中，系统将自动经由 Let's Encrypt 处理；若请求域名不在列表中，服务器将直接拒绝该 TLS 握手（不再回退到本地证书，避免通配符/多 SAN 证书绕过白名单）。白名单支持**子域名匹配**（与 `ECH.works` 的 `ALLOWED_DOMAINS` 语义一致）：填 `gzbao.uk` 即自动覆盖 `www.gzbao.uk` 等所有子域名；`evil-gzbao.uk` 等相似前缀域名不会误放行。
- `"acmeEmail"`: Let's Encrypt 账户邮箱（可选），用于证书到期/续签异常通知；留空则不通知。
- `"cdnOnly"`: 仅 CDN 模式（`"isServers": false`）下生效。**键缺省时 CDN 模式默认启用（安全默认）**：80/443 端口在代码层强制校验连接来源（`RemoteAddr`）必须属于 Cloudflare 官方 IP 段，非 CF 来源一律返回 403——即使防火墙配置遗漏，攻击者也无法直连源站绕过 CDN（伪造 Host 触发 301 开放重定向、伪造 XFF 绕过限流、直接访问后端 API）。显式设置 `"cdnOnly": false` 可退出该校验（行为与旧版一致，不推荐）。CF IP 段与限流共用同一份自动更新列表（每月远程拉取，离线回退本地缓存/内置兜底网段）。直连模式下开启属矛盾配置（源站本就面向公网开放），启动期直接报错拒绝。`deploy.sh` 在 CDN 模式部署时默认写入 `true`，并询问是否自动配置防火墙（默认开启，支持 ufw / firewalld / iptables）。
- `"apiRateLimit"` / `"apiRateBurst"`: `/getapi`、`/postapi`、`/grpcapi`、`/sxng` 等 API 路径的每 IP 令牌桶限流参数（每秒补充令牌数 / 桶容量突发上限）。留空或 ≤0 时使用默认值 20/40；`apiRateBurst` 必须 ≥1 或 ≤0，处于 (0,1) 区间时启动期直接报错拒绝（桶初始令牌 <1 会导致请求被全量限流）。超限请求返回 429 并记录审计日志。注意：这只是网关层的粗粒度防滥用，后端 API 自身的鉴权不可替代。
  - **真实客户端 IP 的提取**：CDN 模式下，仅当连接的 `RemoteAddr` 属于 Cloudflare 官方 IP 段时，才信任 `X-Forwarded-For` 并取**最右条目**作为真实客户端 IP（Cloudflare 会把真实客户端 IP 追加到 XFF 末尾）；`RemoteAddr` 非 Cloudflare（源站被直连）或直连模式下，一律忽略 XFF 只用对端地址，防止伪造 XFF 绕过限流。因此**必须配合防火墙将源站 80/443 限制为仅接受 Cloudflare IP 段**（见上方前置条件第 5 条）。
  - **Cloudflare IP 段自动更新**：用于判定 `RemoteAddr` 是否属于 Cloudflare 的网段会**每 1 个月自动从官方源远程拉取更新**（`https://www.cloudflare.com/ips-v4` 与 `/ips-v6`），拉取结果落盘到配置同目录的 `cloudflare_ips.json` 缓存，重启后优先加载缓存、免重复拉取。回退链为：远程拉取 → 本地缓存 → 内置硬编码兜底网段，任何一步失败都自动降级，保证离线/受限网络下限流始终可用。无需手动维护网段列表。

配置文件示例：

```json
{
  "v2rayPort": "10001",
  "getApiPort": "10002",
  "postApiPort": "10003",
  "grpcApiPort": "10004",
  "searxPort": "8080",
  "isWs": "/ws",
  "isServers": true,
  "servers": ["yourdomain.com"],
  "cdnOnly": false,
  "acmeEmail": "",
  "apiRateLimit": 20,
  "apiRateBurst": 40
}
```

### 运行方式

- 默认读取当前目录下的 `server_conf.json`，也可通过 `-conf` 参数指定配置文件路径：`./webServer -conf /path/to/server_conf.json`。
- `certs`、`autocerts`、`html` 目录均相对**配置文件所在目录**解析，因此不再强依赖 systemd 的 `WorkingDirectory`。
- 任一端口（80/443）监听失败时进程会立即以非零码退出，由 systemd 自动重启，避免"只监听 80、没有 443"的半死状态。
- gRPC 转发（`/grpcapi`）以 HTTP/2 明文（h2c）连接后端 `127.0.0.1:grpcApiPort`，后端服务需使用 h2c handler 包装（如 `golang.org/x/net/http2/h2c`）。

### 附录：Cloudflare Workers ECH 解析服务脚本

自建 Workers 脚本的**唯一权威来源**是项目根目录的 [`ECH.works`](./ECH.works) 文件，请直接将 `ECH.works` 的内容粘贴到 Cloudflare Workers 编辑器中部署。本文档不再重复维护代码副本，避免两处代码不一致。

该脚本的作用：通过自建中转节点提供不依赖官方域名的安全 DOH 解析（HTTPS/SVCB HTTPS 记录 type 65 中的 ECH 配置），彻底打通网络初始连通性（解决 ECH 过期后无法访问官方解析服务的"先有鸡还是先有蛋"问题）。

接口约定：

- 路径：`/v1/ech`（兼容过渡路径 `/getech`），其余路径返回 404。
- 参数：`?domain=<域名>`，缺失时返回 400；域名格式非法或不在白名单内返回 403。
- 返回：ECH 配置的 Base64 文本（`text/plain`，缓存 300 秒）；记录中无 ECH 时返回 404。
- 白名单：部署后请在 `ECH.works` 顶部的 `ALLOWED_DOMAINS` 数组中填入自己的域名（含子域名匹配），防止 Worker 被滥用为任意域名的开放 DoH 解析中转；留空数组表示不限制（不推荐公开部署）。速率限制请配合 Cloudflare 控制台的 WAF/Rate Limiting 规则（按路径 `/v1/ech` 设阈值）实现。
