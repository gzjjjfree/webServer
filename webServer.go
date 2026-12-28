package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gzjjjfree/loggz"
	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/net/http2"
)

func main() {
	// 0. 命令行参数：通过 -conf 指定配置文件路径；
	// certs / autocerts / html 均相对配置文件所在目录解析，不再强依赖进程工作目录
	confPath := flag.String("conf", "server_conf.json", "JSON 配置文件路径")
	flag.Parse()

	// 1. 读取配置（fail-fast：失败立即以非零码退出，便于 systemd 感知并重启）
	conf, err := loadConfig(*confPath)
	if err != nil {
		loggz.WriteErrLog(fmt.Sprintf("服务器初始化失败: %v", err))
		os.Exit(1)
	}
	baseDir := filepath.Dir(*confPath)

	// 2. 构建路由处理器（后端端口非法时 fail-fast，避免延迟到运行时才晦涩失败）
	handler, err := buildRouter(conf, baseDir)
	if err != nil {
		loggz.WriteErrLog(fmt.Sprintf("路由构建失败: %v", err))
		os.Exit(1)
	}

	// 3. 初始化 Let's Encrypt 自动证书管理器
	acmeManager := newACMEManager(conf, baseDir)

	// 4. 构建 80 / 443 两个 HTTP Server（先构建，便于后续优雅停机时调用 Shutdown）
	httpServer := newHTTPServer(acmeManager)
	httpsServer, err := newHTTPSServer(conf, acmeManager, handler, baseDir)
	if err != nil {
		loggz.WriteErrLog(fmt.Sprintf("HTTPS 服务器初始化失败: %v", err))
		os.Exit(1)
	}

	// 5. 启动监听；启动错误通过 channel 回传 main，
	// 避免"只监听 80、没有 443"的半死状态（systemd 误认为服务正常而不重启）
	errCh := make(chan error, 2)
	go func() { errCh <- httpServer.ListenAndServe() }()
	go func() { errCh <- httpsServer.ListenAndServeTLS("", "") }()
	// 监听 goroutine 已启动后再记录，避免"日志先于实际监听"的时序误导
	loggz.WriteInfoLog("服务器正在启动，监听 80 / 443 端口...")

	// 6. 等待退出信号（Ctrl+C / SIGTERM）或监听失败
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case <-ctx.Done():
		loggz.WriteInfoLog("收到退出信号，开始优雅停机...")
		gracefulShutdown(httpServer, httpsServer)
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			// fail-fast：任一端口监听失败，关闭另一个 server 并以非零码退出，交由 systemd 拉起
			loggz.WriteErrLog(fmt.Sprintf("端口监听失败，进程退出: %v", err))
			gracefulShutdown(httpServer, httpsServer)
			os.Exit(1)
		}
	}

	loggz.WriteInfoLog("优雅停机完成，进程退出")
}

// gracefulShutdown 优雅停机两个 server：停止接受新连接，等待在途请求
// （含 V2Ray WebSocket 长连接）处理完毕，最多等待 10 秒，超时后强制关闭剩余连接
func gracefulShutdown(httpServer, httpsServer *http.Server) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		loggz.WriteErrLog(fmt.Sprintf("80端口优雅停机异常: %v", err))
	}
	if err := httpsServer.Shutdown(shutdownCtx); err != nil {
		loggz.WriteErrLog(fmt.Sprintf("443端口优雅停机异常: %v", err))
	}
}

// Port 后端端口号。JSON 中兼容字符串（"10001"，历史写法）与数字（10001）两种形式，
// 统一解析为 int；加载配置时校验取值范围 1-65535，非法即 fail-fast，
// 避免非法端口延迟到拼接代理 URL 时才晦涩失败
type Port int

// UnmarshalJSON 兼容字符串与数字两种 JSON 端口写法
func (p *Port) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	if s == "" || s == "null" {
		return nil // 缺省保持 0，由 validate 统一报错
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return fmt.Errorf("端口值 [%s] 不是合法整数", s)
	}
	*p = Port(n)
	return nil
}

// Config 对应 JSON 配置文件结构。
// 注意：JSON 键名（isWs / isServers 等）为历史遗留命名，保持不变以兼容
// 已部署的 server_conf.json；Go 字段名已按真实语义重命名
type Config struct {
	V2rayPort   Port `json:"v2rayPort"`
	GetApiPort  Port `json:"getApiPort"`
	PostApiPort Port `json:"postApiPort"`
	GrpcApiPort Port `json:"grpcApiPort"`
	SearxPort   Port `json:"searxPort"`
	// WsPath 为 WebSocket（V2Ray）转发路径，如 "/ws"；空字符串表示不启用该路由。
	// JSON 键名 isWs 为历史遗留命名（并非布尔含义），保持不变以兼容旧配置
	WsPath string `json:"isWs"`
	// UseAutoCert 表示是否启用"直连 + Let's Encrypt 自动证书"模式：
	// true 时仅放行 servers 白名单域名并走 ACME，非白名单域名拒绝 TLS 握手；
	// false 为 CDN 模式，使用本地 certs 目录证书按 SNI 匹配。
	// JSON 键名 isServers 为历史遗留命名，保持不变以兼容旧配置
	UseAutoCert bool     `json:"isServers"`
	Servers     []string `json:"servers"`
	// AcmeEmail 为 Let's Encrypt 账户邮箱（证书到期/续签异常通知），可为空
	AcmeEmail string `json:"acmeEmail"`
	// ApiRateLimit / ApiRateBurst 为 API 路径的每 IP 令牌桶限流参数：
	// 每秒补充的令牌数（请求速率）与桶容量（突发上限）；<=0 时使用默认值 20/40
	ApiRateLimit float64 `json:"apiRateLimit"`
	ApiRateBurst float64 `json:"apiRateBurst"`
}

// validate 校验配置合法性（启动期 fail-fast）：所有后端端口必须在 1-65535 范围内
func (c *Config) validate() error {
	ports := []struct {
		name string
		port Port
	}{
		{"v2rayPort", c.V2rayPort},
		{"getApiPort", c.GetApiPort},
		{"postApiPort", c.PostApiPort},
		{"grpcApiPort", c.GrpcApiPort},
		{"searxPort", c.SearxPort},
	}
	for _, p := range ports {
		if p.port < 1 || p.port > 65535 {
			return fmt.Errorf("配置项 %s 端口 [%d] 非法，必须在 1-65535 范围内", p.name, p.port)
		}
	}
	return nil
}

type CertManager struct {
	certDir string
	mu      sync.RWMutex
	certs   []tls.Certificate
}

// loadConfig 读取并解析 JSON 配置文件
func loadConfig(path string) (*Config, error) {
	confFile, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("无法读取配置文件: %w", err)
	}

	var conf Config
	if err := json.Unmarshal(confFile, &conf); err != nil {
		return nil, fmt.Errorf("配置文件解析失败: %w", err)
	}
	if err := conf.validate(); err != nil {
		return nil, err
	}
	return &conf, nil
}

// newACMEManager 初始化 Let's Encrypt 自动证书管理器；
// 如果配置启用了白名单验证，则将域名注入 HostPolicy 策略中。
// 证书缓存目录相对配置文件所在目录解析（baseDir）
func newACMEManager(conf *Config, baseDir string) *autocert.Manager {
	acmeManager := &autocert.Manager{
		Prompt: autocert.AcceptTOS,
		Cache:  autocert.DirCache(filepath.Join(baseDir, "autocerts")), // 证书缓存目录
		Email:  conf.AcmeEmail,                                         // 证书到期/续签异常通知邮箱（可为空）
	}
	// 始终设置 HostPolicy，消除"策略为 nil = 接受任意域名"的隐患：
	// 有白名单时仅放行白名单域名；无白名单（CDN 模式）时用空白名单拒绝所有 ACME 请求
	if len(conf.Servers) > 0 {
		acmeManager.HostPolicy = autocert.HostWhitelist(conf.Servers...)
	} else {
		acmeManager.HostPolicy = autocert.HostWhitelist()
	}
	return acmeManager
}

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

// ============================================================
// IP 级令牌桶限流（纯标准库实现，避免引入 golang.org/x/time 依赖）
// 用于 /getapi、/postapi、/grpcapi、/sxng 等 API 路径的粗粒度防滥用；
// 后端 API 自身的鉴权仍不可替代此层
// ============================================================

type rateBucket struct {
	tokens float64
	last   time.Time
}

type ipRateLimiter struct {
	mu        sync.Mutex
	buckets   map[string]*rateBucket
	rps       float64 // 每秒补充令牌数
	burst     float64 // 桶容量（突发上限）
	lastSweep time.Time
}

func newIPRateLimiter(rps, burst float64) *ipRateLimiter {
	return &ipRateLimiter{
		buckets:   make(map[string]*rateBucket),
		rps:       rps,
		burst:     burst,
		lastSweep: time.Now(),
	}
}

// clientIP 提取客户端 IP：
// trustXFF=true（CDN 模式）时优先取 X-Forwarded-For 第一跳（真实客户端），
// 否则只用对端地址，避免直连模式下伪造 XFF 绕过限流
func clientIP(r *http.Request, trustXFF bool) string {
	if trustXFF {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if i := strings.IndexByte(xff, ','); i >= 0 {
				return strings.TrimSpace(xff[:i])
			}
			return strings.TrimSpace(xff)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// allow 判断该 IP 是否还有剩余配额（令牌桶：按时间补充令牌，取走一个）
func (l *ipRateLimiter) allow(ip string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	// 定期清扫长时间不活跃的桶，防止内存随 IP 数量无限增长
	if now.Sub(l.lastSweep) > 5*time.Minute {
		for k, b := range l.buckets {
			if now.Sub(b.last) > 10*time.Minute {
				delete(l.buckets, k)
			}
		}
		l.lastSweep = now
	}

	b, ok := l.buckets[ip]
	if !ok {
		b = &rateBucket{tokens: l.burst, last: now}
		l.buckets[ip] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * l.rps
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// rateLimited 包装 handler：超出每 IP 配额时记录审计日志并返回 429
func rateLimited(l *ipRateLimiter, trustXFF bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r, trustXFF)
		if !l.allow(ip) {
			loggz.WriteWarnLog(fmt.Sprintf("触发限流，拒绝请求: ip=%s path=%s", ip, r.URL.Path))
			http.Error(w, "429 Too Many Requests", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withHSTS 为直连模式追加 HSTS 安全响应头（CDN 模式由 Cloudflare 兜底，不重复设置）
func withHSTS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		next.ServeHTTP(w, r)
	})
}

// 辅助函数：创建反向代理；后端端口非法（url.Parse 失败）时返回错误，由调用方 fail-fast。
// stream=true 用于 WebSocket/gRPC 等流式场景（FlushInterval=-1 关闭缓冲）；
// 普通 HTTP API 用 100ms 刷新间隔，避免全量禁缓冲带来的额外 syscall
func newProxy(port Port, prefix string, stream bool) (*httputil.ReverseProxy, error) {
	target := fmt.Sprintf("http://127.0.0.1:%d", port)
	targetURL, err := url.Parse(target)
	if err != nil {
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
			loggz.WriteErrLog(fmt.Sprintf("代理转发失败 [%s] %s: %v", prefix, req.URL.Path, err))
			http.Error(rw, "502 Bad Gateway", http.StatusBadGateway)
		},

		Rewrite: func(r *httputil.ProxyRequest) {
			// 设置目标地址
			// SetURL 会自动处理目标主机的 Scheme 和 Host，并保留查询参数
			r.SetURL(targetURL)

			// 确保 V2Ray 收到的是真实域名而不是 127.0.0.1
			r.Out.Host = r.In.Host

			// 路径重写逻辑：与路由层的 matchPrefix 规则保持一致
			if prefix != "" && prefix != "/ws" {
				// 确保 prefix 以 "/" 开头且不以 "/" 结尾（规范化处理）
				cleanPrefix := "/" + strings.Trim(prefix, "/")

				// 只有当请求路径恰好是该前缀，或者以该前缀加 "/" 开头时才进行裁剪
				if matchPrefix(r.Out.URL.Path, cleanPrefix) {
					r.Out.URL.Path = "/" + strings.TrimPrefix(r.Out.URL.Path, cleanPrefix)
				}
			}

			// 安全增强：设置 X-Forwarded-For, X-Forwarded-Host, X-Forwarded-Proto
			// 它会自动移除客户端伪造的头部，并填入真实的代理链路信息
			r.SetXForwarded()
		},
	}

	return proxy, nil
}

// buildRouter 构建核心路由处理器：反向代理转发 + 静态文件服务。
// 静态文件目录（html）相对配置文件所在目录解析（baseDir）；
// 任一后端端口非法时返回错误，由 main fail-fast
func buildRouter(conf *Config, baseDir string) (http.Handler, error) {
	// 初始化反向代理：WebSocket / gRPC 为流式场景（关闭缓冲），普通 API 用 100ms 刷新
	v2rayProxy, err := newProxy(conf.V2rayPort, "/ws", true)
	if err != nil {
		return nil, err
	}
	getProxy, err := newProxy(conf.GetApiPort, "/getapi", false)
	if err != nil {
		return nil, err
	}
	postProxy, err := newProxy(conf.PostApiPort, "/postapi", false)
	if err != nil {
		return nil, err
	}
	grpcProxy, err := newProxy(conf.GrpcApiPort, "/grpcapi", true)
	if err != nil {
		return nil, err
	}

	// gRPC 要求端到端 HTTP/2：后端通常是 h2c（明文 HTTP/2）服务，
	// 默认 http.Transport 只支持 HTTP/1.1，会导致 gRPC 调用失败。
	// 这里改用 http2.Transport 直接以 HTTP/2 明文连接后端（后端需用 h2c handler 包装）
	grpcProxy.Transport = &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return net.Dial(network, addr)
		},
	}

	// 注册搜索代理路由（端口来自配置 searxPort）
	searxProxy, err := newProxy(conf.SearxPort, "/sxng", false)
	if err != nil {
		return nil, err
	}

	// API 路径每 IP 限流：默认 20 req/s、突发 40，可通过配置覆盖；
	// CDN 模式下信任 X-Forwarded-For 第一跳获取真实客户端 IP
	rps := conf.ApiRateLimit
	if rps <= 0 {
		rps = 20
	}
	burst := conf.ApiRateBurst
	if burst <= 0 {
		burst = rps * 2
	}
	limiter := newIPRateLimiter(rps, burst)
	trustXFF := !conf.UseAutoCert
	getHandler := rateLimited(limiter, trustXFF, getProxy)
	postHandler := rateLimited(limiter, trustXFF, postProxy)
	grpcHandler := rateLimited(limiter, trustXFF, grpcProxy)
	searxHandler := rateLimited(limiter, trustXFF, searxProxy)

	// 静态文件服务器
	fs := http.FileServer(http.Dir(filepath.Join(baseDir, "html")))

	// 大文件/二进制资源显式加 Cache-Control，减少重复传输
	// （http.FileServer 自带的 ETag/Last-Modified 只能配合条件请求省流量）
	cacheableExt := map[string]bool{
		".dat": true, ".exe": true, ".apk": true,
		".zip": true, ".7z": true, ".gz": true, ".xz": true, ".zst": true,
	}

	// 安全加固：config.json 含 VLESS UUID（唯一认证凭据），
	// 即使被误放入静态目录 html/ 也一律拒绝公开访问，统一返回 404
	staticHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(filepath.Base(r.URL.Path), "config.json") {
			loggz.WriteErrLog("已拦截 config.json 公开访问（含 VLESS 凭据）: " + r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if cacheableExt[strings.ToLower(filepath.Ext(r.URL.Path))] {
			w.Header().Set("Cache-Control", "public, max-age=604800")
		}
		fs.ServeHTTP(w, r)
	})

	// 核心路由逻辑
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// 优先判断 WebSocket (V2Ray)；先排除 isWs 未配置的情况，避免空路径误匹配
		if conf.WsPath != "" && path == conf.WsPath && strings.ToLower(r.Header.Get("Upgrade")) == "websocket" {
			loggz.WriteInfoLog("WebSocket 转发: " + path)
			v2rayProxy.ServeHTTP(w, r)
			return
		}

		// 判断 API 路径 (前缀匹配，与 Rewrite 裁剪规则一致)；均经过 IP 级限流
		if matchPrefix(path, "/getapi") {
			loggz.WriteInfoLog("GetAPI 转发: " + path)
			getHandler.ServeHTTP(w, r)
			return
		}

		if matchPrefix(path, "/postapi") {
			loggz.WriteInfoLog("PostAPI 转发: " + path)
			postHandler.ServeHTTP(w, r)
			return
		}

		if matchPrefix(path, "/grpcapi") {
			loggz.WriteInfoLog("gRPC 转发: " + path)
			grpcHandler.ServeHTTP(w, r)
			return
		}

		// 拦截搜索主接口
		if matchPrefix(path, "/sxng") {
			loggz.WriteInfoLog("SearXNG 搜索转发: " + path)
			searxHandler.ServeHTTP(w, r)
			return
		}

		// 静态文件（config.json 等凭据文件已被 staticHandler 拦截）；
		// 降为 Debug 级，避免高并发下每个静态资源请求都同步写 Info 日志
		loggz.WriteDebugLog("静态资源请求: " + path)
		staticHandler.ServeHTTP(w, r)
	})

	// 直连模式追加 HSTS 安全响应头（CDN 模式由 Cloudflare 兜底）
	if conf.UseAutoCert {
		handler = withHSTS(handler)
	}

	return handler, nil
}

// newHTTPServer 构建 80 端口的 HTTP Server：优先响应 Let's Encrypt 校验请求，其余请求 301 重定向到 HTTPS
func newHTTPServer(acmeManager *autocert.Manager) *http.Server {
	loggz.WriteInfoLog("正在初始化 80 端口 HTTP Server（HTTPS 重定向 + ACME 校验响应）...")

	// 创建一个跳转处理器
	baseRedirectHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 获取请求的主机名：仅剥离默认的 :80 端口，保留其他非标准端口，
		// 避免形如 example.com:8080 的请求被重定向到 https://example.com（端口丢失）
		host := r.Host
		if h, p, err := net.SplitHostPort(r.Host); err == nil {
			host = h
			if p != "80" {
				host = net.JoinHostPort(h, p)
			}
		}

		// 拼接新的 HTTPS URL
		// 使用 301 (Permanent Redirect) 对 SEO 友好
		target := "https://" + host + r.URL.Path
		if len(r.URL.RawQuery) > 0 {
			target += "?" + r.URL.RawQuery
		}

		// 日志脱敏：只记 host+path，不落盘 query string（可能携带 token）
		loggz.WriteInfoLog(fmt.Sprintf("[Redirect] HTTP -> HTTPS: %s%s", host, r.URL.Path))
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})

	return &http.Server{
		Addr:    ":80",
		Handler: acmeManager.HTTPHandler(baseRedirectHandler),
		// Slowloris 类 DoS 防护：限制读取请求头/空闲连接的时间。
		// ReadTimeout/WriteTimeout 保持 0（不限制）：因承载 WebSocket 长连接，
		// 需要更细粒度时用 http.ResponseController 按连接设置 deadline
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// newHTTPSServer 构建 443 端口的 HTTPS Server：加载本地证书，白名单域名走 ACME 自动证书。
// 证书目录（certs）相对配置文件所在目录解析（baseDir）
func newHTTPSServer(conf *Config, acmeManager *autocert.Manager, handler http.Handler, baseDir string) (*http.Server, error) {
	loggz.WriteInfoLog("正在初始化 HTTPS Server，扫描证书文件夹...")

	// 1. 初始化管理器
	cm := &CertManager{certDir: filepath.Join(baseDir, "certs")}

	// 2. 初始加载
	if err := cm.LoadCerts(); err != nil {
		return nil, fmt.Errorf("初始加载证书失败: %w", err)
	}

	// 3. 将证书切片配置到自定义的 Server 结构体中
	server := &http.Server{
		Addr:      ":443",
		Handler:   handler, // 主路由
		TLSConfig: cm.GetConfig(conf, acmeManager),
		// Slowloris 类 DoS 防护：直连模式下 443 直接暴露，
		// 慢速连接会耗尽文件描述符，必须限制读头/空闲超时。
		// ReadTimeout/WriteTimeout 保持 0（不限制）：因承载 WebSocket/gRPC 长连接
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	loggz.WriteInfoLog("HTTPS Server 初始化成功（证书加载完成）...")
	return server, nil
}

// LoadCerts 扫描证书目录，加载所有 *.pem（且存在对应 *.key）的证书对
func (cm *CertManager) LoadCerts() error {
	files, err := os.ReadDir(cm.certDir)
	if err != nil {
		return err
	}

	var tempCerts []tls.Certificate
	for _, file := range files {
		// 匹配逻辑：*.pem 且存在 *.key
		if !file.IsDir() && strings.HasSuffix(file.Name(), ".pem") && !strings.HasSuffix(file.Name(), ".key.pem") {
			prefix := strings.TrimSuffix(file.Name(), ".pem")
			certPath := filepath.Join(cm.certDir, file.Name())
			keyPath := filepath.Join(cm.certDir, prefix+".key")

			pair, err := tls.LoadX509KeyPair(certPath, keyPath)
			if err != nil {
				loggz.WriteErrLog(fmt.Sprintf("跳过证书 [%s]: %v", prefix, err))
				continue
			}
			tempCerts = append(tempCerts, pair)
			loggz.WriteInfoLog(fmt.Sprintf("成功加载/更新证书: %s", prefix))
		}
	}

	cm.mu.Lock()
	cm.certs = tempCerts
	cm.mu.Unlock()
	return nil
}

// GetConfig 获取用于 http.Server 的 TLSConfig：
//   - 直连模式 (UseAutoCert=true)：强制域名白名单，非白名单域名直接拒绝握手，
//     避免本地通配符/多 SAN 证书"回退"绕过白名单；
//   - CDN 模式 (UseAutoCert=false)：使用本地长期证书按 SNI 匹配。
func (cm *CertManager) GetConfig(conf *Config, acmeManager *autocert.Manager) *tls.Config {
	return &tls.Config{
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			// 直连模式：强制白名单校验
			if conf != nil && conf.UseAutoCert {
				for _, domain := range conf.Servers {
					if hello.ServerName == domain {
						loggz.WriteInfoLog("域名在白名单列表内，使用 Let's Encrypt 自动处理: " + hello.ServerName)
						return acmeManager.GetCertificate(hello)
					}
				}
				loggz.WriteInfoLog("域名不在白名单列表内，拒绝 TLS 握手: " + hello.ServerName)
				return nil, fmt.Errorf("域名不在白名单内: %s", hello.ServerName)
			}

			// CDN 模式：走 Cloudflare 代理，使用本地长期证书
			cm.mu.RLock()
			defer cm.mu.RUnlock()

			// 自动匹配 SNI 域名
			for _, cert := range cm.certs {
				if err := hello.SupportsCertificate(&cert); err == nil {
					loggz.WriteInfoLog("提供本地长期证书域名为: " + hello.ServerName)
					return &cert, nil
				}
			}

			loggz.WriteInfoLog("未找到匹配的本地证书: " + hello.ServerName)
			return nil, fmt.Errorf("未找到匹配的证书: %s", hello.ServerName)
		},
	}
}
