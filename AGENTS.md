# AGENTS.md — 本项目 AI 代理行为约定

## 构建验证与模块拉取限制（重要）

在沙箱或受限环境中执行构建验证（`go build ./...`、`go vet ./...` 等）时，若因以下原因导致模块拉取失败：

- 模块缓存 `/home/dmin/go`（GOMODCACHE）所在文件系统为**只读**（报错 `read-only file system`）；
- 缓存中缺失所需模块（如 `golang.org/x/net`、`golang.org/x/sys`、`github.com/fsnotify/fsnotify` 等），且网络受限无法下载。

**代理必须遵守以下流程，禁止擅自变通：**

1. **立即停止**当前操作，不得继续尝试任何绕过手段。
2. **向用户说明**具体受限原因（只读挂载、缺失哪些模块、哪些代理域名被拦截等）。
3. **把需要执行的命令交给用户**，由用户在自己的终端自行执行。
4. **禁止**未经用户同意擅自：
   - 改用替代模块源（如 `goproxy.cn`、`goproxy.io`、阿里云镜像等第三方代理）；
   - 自建 `file://` 本地模块代理或手工构造模块缓存；
   - 重定向 `GOMODCACHE`、修改 `GOPROXY`/`GOSUMDB`/`GOFLAGS` 等 go 环境配置；
   - 使用 `-mod=mod` 等会改写项目文件（`go.mod`/`go.sum`）的构建方式。

## 项目文件保护

- 验证构建时默认使用 readonly 模式（不加 `-mod=mod`），避免 go 改写 `go.mod`（例如把 `// indirect` 依赖移入直接依赖块）。
- 若任何操作意外改动了 `go.mod`/`go.sum`，必须立即用 `git checkout` 还原并向用户说明。