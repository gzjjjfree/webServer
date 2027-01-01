package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/http2"
)

// 固定 API 路由前缀常量：buildRouter 路由表与 Config.validate 的 isWs
// 冲突校验共用同一份定义，避免两处字面量漂移
const (
	getAPIPrefix  = "/getapi"
	postAPIPrefix = "/postapi"
	grpcAPIPrefix = "/grpcapi"
	searxPrefix   = "/sxng"
)

// apiRoutePrefixes 为全部固定 API 路由前缀列表
var apiRoutePrefixes = []string{getAPIPrefix, postAPIPrefix, grpcAPIPrefix, searxPrefix}

// matchPrefix 判断 path 是否命中路由前缀：
// 仅当路径恰好等于前缀、或以"前缀/"开头时才算命中，
// 防止 /getapifoo 之类路径被误匹配进 /getapi 路由。
// 路由判断与 newProxy 的 Rewrite 裁剪必须使用同一规则，保持一致
func matchPrefix(path, prefix string) bool {
	if prefix == "" {
		return false // 空前缀不命中任何路径，避免误匹配
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// isWebSocketUpgrade 判断请求是否为合法的 WebSocket 升级请求（RFC 6455 §4.1/4.2）：
// 必须同时携带 Upgrade: websocket 与 Connection 头中的 upgrade token。
// Connection 是逗号分隔的 token 列表（如 "keep-alive, Upgrade"），逐项做
// 大小写不敏感比较。仅校验 Upgrade 头会把伪造/误发的普通 GET 送进代理，
// 故两项必须同时满足
func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, token := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}

// maxAPIBodySize 为 API 路由（/getapi、/postapi、/grpcapi、/sxng）的
// 请求体大小上限（10 MiB）：防止超大上传滥用带宽/内存。
// 个人项目取宽松值，避免误伤正常的搜索 API 与大 JSON 请求；
// WebSocket 升级请求无请求体，不受影响
const maxAPIBodySize = 10 << 20

// withBodyLimit 包装 handler：用 http.MaxBytesReader 限制请求体大小。
// 超限时 ReverseProxy 转发会收到读取错误（走 ErrorHandler 返回 502），
// 客户端收到错误响应而非无限上传
func withBodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxAPIBodySize)
		next.ServeHTTP(w, r)
	})
}

// apiBodyReadTimeout 为 API 路由读取请求体的时间上限（slow-body DoS 防护）：
// 80/443 Server 的 ReadTimeout 为 0（承载 WebSocket/gRPC 长连接），
// 攻击者可每几秒滴一个字节慢速发送 body，长期占用连接与 goroutine。
// 已路由到 API 的请求在此按连接设置读 deadline，超时后 body 读取失败，
// ReverseProxy 走 ErrorHandler 返回 502，连接得以释放
const apiBodyReadTimeout = 60 * time.Second

// withReadDeadline 包装 handler：通过 http.ResponseController 为当前请求
// 设置连接级读 deadline，限制请求体读取时长（与 withBodyLimit 的体积上限互补）。
// 仅作用于已路由到 API 的请求；WebSocket 连接被 hijack 且不经过此中间件，不受影响。
// 注意：/grpcapi 不套用此中间件——gRPC 是长连接流式场景，合法流可能在
// apiBodyReadTimeout 内无消息往来，设置 deadline 会误断正常流
func withReadDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// httptest.ResponseRecorder 等非真实 server 环境不支持 SetReadDeadline，
		// 失败时跳过即可，不影响转发；真实 server 下均生效
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(apiBodyReadTimeout))
		next.ServeHTTP(w, r)
	})
}

// withHSTS 为直连模式追加 HSTS 安全响应头（CDN 模式由 Cloudflare 兜底，不重复设置）。
// includeSubDomains 已经用户确认：白名单域名的所有子域名均走 TLS，
// 无纯 HTTP 子域名，追加后浏览器会对全部子域名强制 HTTPS
func withHSTS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		next.ServeHTTP(w, r)
	})
}

// withCDNOnly 为 CDN 模式（cdnOnly 启用，CDN 模式下默认启用）追加"仅 Cloudflare
// 可访问"校验：r.RemoteAddr 不属于当前生效的 Cloudflare 官方 IP 段（isCloudflareIP）
// 即返回 403 Forbidden。代码层兜底 README 前置条件"防火墙仅放行 CF IP 段"：即使防火墙
// 配置遗漏，攻击者也无法直连源站绕过 CDN（伪造 Host 触发 301 开放重定向、
// 伪造 XFF 绕过每 IP 限流、直接访问后端 API）。
// 网段列表与限流共用同一份数据（startCFIPAutoUpdate 每月远程拉取，离线回退
// 本地缓存/内置兜底网段），校验始终可用；RemoteAddr 非法（解析失败）时
// isCloudflareIP 返回 false，同样拒绝（fail-closed）。
// 拒绝日志保留 Info 级供安全审计（RemoteAddr 为套接字地址，非用户可控文本，
// 无日志注入风险，无需 sanitizeLogField）
func withCDNOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isCloudflareIP(r.RemoteAddr) {
			next.ServeHTTP(w, r)
			return
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		appLog.WriteInfoLog("非 Cloudflare IP 直连源站，拒绝请求(cdnOnly): " + host)
		http.Error(w, "forbidden", http.StatusForbidden)
	})
}

// 辅助函数：创建反向代理；后端端口非法（url.Parse 失败）时返回错误，由调用方 fail-fast。
// stream=true 用于 WebSocket/gRPC 等流式场景（FlushInterval=-1 关闭缓冲）；
// 普通 HTTP API 用 100ms 刷新间隔，避免全量禁缓冲带来的额外 syscall。
// trimPrefix 控制转发前是否裁剪请求路径中的前缀：
//   - true（/getapi 等 API 路由）：/getapi/users → 后端收到 /users；
//   - false（WebSocket 路由）：原样透传，后端 V2Ray 按完整路径匹配，
//     v5_conf.json 的 wsSettings.path 必须与 prefix（即 isWs 配置值）一致；
//   - trustXFF：CDN 模式（!UseAutoCert）为 true，语义与限流器一致，
//     决定 clientIP 是否信任 XFF（详见 clientIP 注释）
func newProxy(port Port, prefix string, stream bool, trimPrefix bool, trustXFF bool) (*httputil.ReverseProxy, error) {
	target := fmt.Sprintf("http://127.0.0.1:%d", port)
	targetURL, err := url.Parse(target)
	if err != nil {
		// 理论上不可达：port 已由 validate() 保证为 1-65535 的合法整数，
		// 纯数字端口拼出的 URL 不会解析失败；此分支仅作防御性保留
		return nil, fmt.Errorf("后端端口 [%d] 非法: %w", port, err)
	}

	// 在 Go 1.20+ 中，推荐直接初始化 ReverseProxy 结构体或使用 Rewrite 逻辑
	flushInterval := 100 * time.Millisecond
	if stream {
		// 💡 针对 V2Ray WebSocket 和 gRPC 的流式传输优化，关闭内部缓冲
		flushInterval = -1
	}

	proxy := &httputil.ReverseProxy{
		FlushInterval: flushInterval,

		// 自定义错误处理：后端宕机/连接失败时记录日志并返回 502，
		// 避免默认行为（写 stderr 并断开连接）让客户端看到连接重置
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			appLog.WriteErrLog(fmt.Sprintf("代理转发失败 [%s] %s: %v", prefix, sanitizeLogField(req.URL.Path), err))
			http.Error(rw, "502 Bad Gateway", http.StatusBadGateway)
		},

		Rewrite: func(r *httputil.ProxyRequest) {
			// 设置目标地址
			// SetURL 会自动处理目标主机的 Scheme 和 Host，并保留查询参数
			r.SetURL(targetURL)

			// 确保 V2Ray 收到的是真实域名而不是 127.0.0.1
			r.Out.Host = r.In.Host

			// 路径重写逻辑：与路由层的 matchPrefix 规则保持一致；
			// 仅 API 类前缀需要裁剪（trimPrefix=true），WebSocket 透传转发
			// 依赖 trimPrefix=false（后端按完整路径匹配，禁止在此裁剪）
			if trimPrefix && prefix != "" {
				// 确保 prefix 以 "/" 开头且不以 "/" 结尾（规范化处理）
				cleanPrefix := "/" + strings.Trim(prefix, "/")

				// 只有当请求路径恰好是该前缀，或者以该前缀加 "/" 开头时才进行裁剪。
				// TrimPrefix 结果已自带子路径的前导 "/"，不能再拼接（否则
				// "/getapi/users" 会被改写成 "//users"，后端路由无法匹配）；
				// 路径恰好等于前缀时 TrimPrefix 返回空串，补为 "/"
				if matchPrefix(r.Out.URL.Path, cleanPrefix) {
					trimmed := strings.TrimPrefix(r.Out.URL.Path, cleanPrefix)
					if trimmed == "" {
						trimmed = "/"
					}
					r.Out.URL.Path = trimmed
				}
			}

			// 安全增强：设置 X-Forwarded-For, X-Forwarded-Host, X-Forwarded-Proto
			// 它会自动移除客户端伪造的头部，并填入真实的代理链路信息
			r.SetXForwarded()

			// 关键：以覆盖写入方式下发真实客户端 IP（X-Real-IP）。
			// 原因：SetXForwarded 对已有 XFF 是追加而非覆盖（客户端伪造值
			// 会被挤到链路左侧），后端若按惯例取 XFF 最左条目会被伪造值
			// 绕过其 IP 维度限流。此处用与限流器同一套 clientIP 规则
			// （仅 CDN 模式且对端属 Cloudflare IP 段时才信任 XFF 最右条目，
			// 其余情况取对端地址）解析出可信 IP，Set 覆盖掉客户端伪造值，
			// 后端应以此头为准做 IP 维度决策
			r.Out.Header.Set("X-Real-IP", clientIP(r.In, trustXFF))
		},
	}

	return proxy, nil
}

// route 为表驱动路由条目：新增路由只需在 buildRouter 的 routes 表中追加一行，
// 匹配规则、handler 包装与路由日志均由循环统一处理，无需再改分发逻辑。
// 字段语义：
//   - prefix：匹配前缀。API 路由按 matchPrefix 规则前缀匹配（与 Rewrite
//     裁剪规则一致）；ws=true 时要求路径精确等于 prefix；
//   - proxy：该路由的反向代理（newProxy 构建，stream/trimPrefix 参数
//     按路由语义传入）；
//   - handler：包装后的最终处理器（限流 + 读 deadline + 体积上限），
//     由 buildRouter 循环统一赋值；
//   - logName：路由命中时的 Debug 日志名；
//   - ws=true：WebSocket 路由（V2Ray 透传，不裁剪前缀），额外要求请求满足
//     RFC 6455 升级校验（Upgrade: websocket 且 Connection 含 upgrade token，
//     见 isWebSocketUpgrade），且 isWs 未配置（conf.WsPath 为空）时不启用；
//   - noReadDeadline=true：流式长连接场景（gRPC）不设读 deadline，
//     避免合法流在 apiBodyReadTimeout 内无消息往来被误断（体积上限仍生效）
type route struct {
	prefix         string
	proxy          *httputil.ReverseProxy
	handler        http.Handler
	logName        string
	ws             bool
	noReadDeadline bool
}

// noDirListFS 包装 http.FileSystem：对目录请求返回 fs.ErrNotExist，
// 使 http.FileServer 直接返回 404。效果：禁用目录列表与 index.html
// 自动服务（含目录 URL 的 301 尾斜杠重定向），攻击者无法枚举静态目录
// 的目录结构与隐藏文件；普通文件请求不受影响
type noDirListFS struct {
	http.FileSystem
}

func (f noDirListFS) Open(name string) (http.File, error) {
	file, err := f.FileSystem.Open(name)
	if err != nil {
		return nil, err
	}
	stat, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if stat.IsDir() {
		file.Close()
		return nil, fs.ErrNotExist
	}
	return file, nil
}

// buildRouter 构建核心路由处理器：反向代理转发 + 静态文件服务。
// 静态文件目录（html）相对配置文件所在目录解析（baseDir）；
// 任一后端端口非法时返回错误，由 main fail-fast
func buildRouter(conf *Config, baseDir string) (http.Handler, error) {
	// WebSocket 转发前缀使用配置的 isWs 值（透传，不裁剪前缀）：
	// 后端 V2Ray 按完整路径匹配，v5_conf.json 的 wsSettings.path 必须与 isWs 一致。
	// isWs 为空时路由本身不启用，前缀回退默认值仅作占位
	wsPrefix := conf.WsPath
	if wsPrefix == "" {
		wsPrefix = defaultWsPath
	}
	// 自定义 isWs 时显式告警：路由能匹配但后端路径不一致会静默失败，
	// 启动期提示用户同步修改 v5_conf.json，避免无报错的连接失败
	if conf.WsPath != "" && conf.WsPath != defaultWsPath {
		appLog.WriteWarnLog(fmt.Sprintf("isWs 已自定义为 [%s]：请同步将 v5-result 的 v5_conf.json 与客户端 config.json 中 wsSettings.path 改为 [%s]，否则 WebSocket 连接将失败", conf.WsPath, conf.WsPath))
	}

	// API 路由共享的连接池 Transport：未显式设置时 ReverseProxy 使用
	// http.DefaultTransport，其 MaxIdleConnsPerHost 默认仅 2，高并发下对
	// 单一后端（127.0.0.1:port）的连接复用受限，产生大量 TCP churn。
	// Proxy: nil 显式忽略环境代理变量（HTTP_PROXY 等），避免回环流量被
	// 意外劫持到外部代理。gRPC 路由另行使用 http2.Transport（见下方）
	apiTransport := &http.Transport{
		Proxy:               nil,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}

	// 是否信任 XFF：CDN 模式（非自动证书）为 true。限流器（clientIP）与
	// 转发层（X-Real-IP 下发）共用此标志，保证两处对"真实客户端 IP"的
	// 判定规则一致（详见 clientIP 注释）
	trustXFF := !conf.UseAutoCert

	// 初始化反向代理：WebSocket / gRPC 为流式场景（关闭缓冲），普通 API 用 100ms 刷新
	v2rayProxy, err := newProxy(conf.V2rayPort, wsPrefix, true, false, trustXFF)
	if err != nil {
		return nil, err
	}
	getProxy, err := newProxy(conf.GetApiPort, getAPIPrefix, false, true, trustXFF)
	if err != nil {
		return nil, err
	}
	postProxy, err := newProxy(conf.PostApiPort, postAPIPrefix, false, true, trustXFF)
	if err != nil {
		return nil, err
	}
	grpcProxy, err := newProxy(conf.GrpcApiPort, grpcAPIPrefix, true, true, trustXFF)
	if err != nil {
		return nil, err
	}
	searxProxy, err := newProxy(conf.SearxPort, searxPrefix, false, true, trustXFF)
	if err != nil {
		return nil, err
	}

	// 共享连接池赋给各 HTTP/1.1 代理。WebSocket 代理的连接虽被 hijack
	// 不走连接池，但升级请求本身同样受益于此（尤其 Proxy: nil）
	v2rayProxy.Transport = apiTransport
	getProxy.Transport = apiTransport
	postProxy.Transport = apiTransport
	searxProxy.Transport = apiTransport

	// gRPC 要求端到端 HTTP/2：后端通常是 h2c（明文 HTTP/2）服务，
	// 默认 http.Transport 只支持 HTTP/1.1，会导致 gRPC 调用失败。
	// 这里改用 http2.Transport 直接以 HTTP/2 明文连接后端（后端需用 h2c handler 包装）
	grpcProxy.Transport = &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return net.Dial(network, addr)
		},
		// 连接保活：后端假死（TCP 未断开但不再响应）时，空闲连接经
		// ReadIdleTimeout 触发 PING 探活，PingTimeout 内无 PING ACK 即
		// 判定连接失效并关闭，避免死连接长期滞留占用资源
		ReadIdleTimeout: 90 * time.Second,
		PingTimeout:     20 * time.Second,
	}

	// API 路径每 IP 限流：默认 20 req/s、突发 40，可通过配置覆盖；
	// CDN 模式下仅当 RemoteAddr 属于 Cloudflare 官方 IP 段时才信任
	// X-Forwarded-For 最右条目获取真实客户端 IP（详见 clientIP）。
	//
	// 有意设计：四条 API 路由（/getapi、/postapi、/grpcapi、/sxng）共享
	// 同一个 limiter 实例（即同一 IP 的配额跨路由合并计算）。理由：
	// 1) 本层定位是粗粒度防滥用，不是精细配额，无需按路由隔离；
	// 2) 共享实例避免每路由一份桶表带来的内存与清扫开销；
	// 3) 副作用是某一路由的突增会消耗其他路由配额，属可接受折衷
	rps := conf.ApiRateLimit
	if rps <= 0 {
		rps = 20
	}
	burst := conf.ApiRateBurst
	if burst <= 0 {
		burst = rps * 2
	}
	// 防御性钳制：burst < 1 时令牌桶初始 tokens < 1，每个请求都会被拒绝
	// （API 全量 429）。validate() 已在启动期拒绝 (0,1) 区间配置，
	// 此处兜底防止绕过校验的构造路径（如测试直接构造 Config）触发同一问题
	if burst < 1 {
		burst = 1
	}
	limiter := newIPRateLimiter(rps, burst)

	// 路由表：按顺序匹配，首个命中即转发。新增路由在此追加一行即可
	routes := []route{
		{prefix: wsPrefix, proxy: v2rayProxy, logName: "WebSocket 转发", ws: true},
		{prefix: getAPIPrefix, proxy: getProxy, logName: "GetAPI 转发"},
		{prefix: postAPIPrefix, proxy: postProxy, logName: "PostAPI 转发"},
		{prefix: grpcAPIPrefix, proxy: grpcProxy, logName: "gRPC 转发", noReadDeadline: true},
		{prefix: searxPrefix, proxy: searxProxy, logName: "SearXNG 搜索转发"},
	}

	// 统一包装 handler：请求体防护叠加在限流之内侧——先限流，再设读
	// deadline（slow-body 防护），最后限体积；被限流的请求不会消耗读取
	// body 的资源。noReadDeadline 的路由（gRPC 流式场景）跳过读 deadline
	for i := range routes {
		h := withBodyLimit(routes[i].proxy)
		if !routes[i].noReadDeadline {
			h = withReadDeadline(h)
		}
		routes[i].handler = rateLimited(limiter, trustXFF, h)
	}

	// 安全加固：已知凭据文件名（小写键，匹配时对请求路径取小写比较）
	// 即使被误放入静态目录 html/ 也一律拒绝公开访问，统一返回 404：
	//   - config.json：客户端配置，含 VLESS UUID（唯一认证凭据）
	//   - v5_conf.json：服务端配置，含相同 UUID 与入站/出站凭据
	//   - server_conf.json：服务器配置（端口/域名白名单等）
	//   - acme_dns_auth：ACME DNS-01 凭据（含 Cloudflare API token 等）
	// 注意：这是"已知凭据名"黑名单而非通用 .json 拦截——静态目录中可能有
	// 正常需要公开的 json 资源；新增凭据文件时须同步维护此列表。
	// 目录列表已由 noDirListFS 禁用（目录请求一律 404），降低了未登记
	// 凭据文件被目录枚举发现的暴露面，但黑名单仍是凭据文件的最后防线
	blockedStaticFiles := map[string]bool{
		"config.json":      true,
		"v5_conf.json":     true,
		"server_conf.json": true,
		"acme_dns_auth":    true,
	}

	// 静态文件服务器：noDirListFS 禁用目录列表（目录请求返回 404，
	// 不泄露目录结构与 index.html），普通文件正常服务
	fileServer := http.FileServer(noDirListFS{http.Dir(filepath.Join(baseDir, "html"))})

	// 大文件/二进制资源显式加 Cache-Control，减少重复传输
	// （http.FileServer 自带的 ETag/Last-Modified 只能配合条件请求省流量）
	cacheableExt := map[string]bool{
		".dat": true, ".exe": true, ".apk": true,
		".zip": true, ".7z": true, ".gz": true, ".xz": true, ".zst": true,
	}

	staticHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockedStaticFiles[strings.ToLower(filepath.Base(r.URL.Path))] {
			appLog.WriteErrLog("已拦截凭据文件公开访问: " + sanitizeLogField(r.URL.Path))
			http.NotFound(w, r)
			return
		}
		// 基础安全响应头：nosniff 禁止浏览器 MIME 嗅探（配合凭据文件拦截，
		// 防止文本凭据被嗅探为可执行/脚本类型）；DENY 禁止静态页被 iframe 嵌套
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		if cacheableExt[strings.ToLower(filepath.Ext(r.URL.Path))] {
			w.Header().Set("Cache-Control", "public, max-age=604800")
		}
		fileServer.ServeHTTP(w, r)
	})

	// 核心路由逻辑。
	// 每请求路由日志统一降为 Debug 级并清洗 path（r.URL.Path 是解码后的值，
	// %0a 可注入换行伪造日志行）：高并发下避免逐请求同步写 Info 日志的 I/O 串行化瓶颈
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 路由匹配用原始 path，日志落盘用清洗后的 path（防注入）
		path := r.URL.Path
		logPath := sanitizeLogField(path)

		// 按路由表顺序匹配，首个命中即转发（均经过 IP 级限流）
		for i := range routes {
			rt := &routes[i]
			matched := false
			if rt.ws {
				// WebSocket (V2Ray)：精确匹配 + RFC 6455 升级头校验
				// （Upgrade: websocket 且 Connection 含 upgrade token）；
				// 先排除 isWs 未配置的情况，避免空路径误匹配。
				// 注意：HTTP/2 下的 WebSocket（RFC 8441 extended CONNECT）
				// 无 Upgrade 头，不会命中此路由而落入静态处理（404），
				// 详见 README 的 HTTP/2 限制说明
				matched = conf.WsPath != "" && path == rt.prefix && isWebSocketUpgrade(r)
			} else {
				// API 路径：前缀匹配（与 Rewrite 裁剪规则一致）
				matched = matchPrefix(path, rt.prefix)
			}
			if matched {
				appLog.WriteDebugLog(rt.logName + ": " + logPath)
				rt.handler.ServeHTTP(w, r)
				return
			}
		}

		// 静态文件（config.json 等凭据文件已被 staticHandler 拦截）；
		// 降为 Debug 级，避免高并发下每个静态资源请求都同步写 Info 日志
		appLog.WriteDebugLog("静态资源请求: " + logPath)
		staticHandler.ServeHTTP(w, r)
	})

	// 直连模式追加 HSTS 安全响应头（CDN 模式由 Cloudflare 兜底）
	if conf.UseAutoCert {
		handler = withHSTS(handler)
	}

	// cdnOnly 在 CDN 模式下默认启用（cdnOnlyEnabled）：代码层强制只接受
	// Cloudflare IP 段，兜底防火墙遗漏（直连模式源站本就面向公网开放，
	// cdnOnlyEnabled 恒返回 false；validate() 已拒绝两模式同开的矛盾配置）
	if conf.cdnOnlyEnabled() {
		handler = withCDNOnly(handler)
	}

	return handler, nil
}
