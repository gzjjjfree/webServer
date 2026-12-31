package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/net/idna"
)

// CertManager 管理本地证书目录（CDN 模式）：持有证书切片与读写锁，
// 支持 SIGHUP 触发的并发安全热重载
type CertManager struct {
	certDir string
	mu      sync.RWMutex
	certs   []tls.Certificate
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
	// 有白名单时仅放行白名单域名（含子域名）；无白名单（CDN 模式）时用空白名单拒绝所有 ACME 请求
	if len(conf.Servers) > 0 {
		acmeManager.HostPolicy = hostWhitelistPolicy(conf.Servers...)
	} else {
		acmeManager.HostPolicy = autocert.HostWhitelist()
	}
	return acmeManager
}

// domainMatches 判断 hostname 是否命中白名单域名：精确匹配，或 hostname 是 domain 的子域名。
// 子域名匹配必须用 "." + domain 前缀比较（如 "www.gzbao.uk" 命中 "gzbao.uk"），
// 防止 "evil-gzbao.uk"、"notgzbao.uk" 等相似前缀域名被误放行；
// 域名大小写不敏感，统一 ToLower 后比较
func domainMatches(domain, hostname string) bool {
	if strings.EqualFold(hostname, domain) {
		return true
	}
	return strings.HasSuffix(strings.ToLower(hostname), "."+strings.ToLower(domain))
}

// hostInWhitelist 判断主机名是否命中域名白名单（精确匹配或子域名匹配，
// 与 ECH.works 的 isDomainAllowed 语义一致：填 gzbao.uk 即覆盖 www.gzbao.uk 等子域名）。
// 白名单为空时任何主机名都不命中（与直连模式 TLS 层"空列表拒绝所有"的行为一致）
func hostInWhitelist(servers []string, hostname string) bool {
	for _, domain := range servers {
		if domainMatches(domain, hostname) {
			return true
		}
	}
	return false
}

// hostWhitelistPolicy 构建支持子域名匹配的 autocert HostPolicy：
// 语义与 hostInWhitelist 一致（精确匹配 + "." 前缀子域名匹配），并复刻
// autocert.HostWhitelist 的 IDNA 处理（白名单条目经 idna.Lookup.ToASCII 转 Punycode，
// 转换失败的条目静默忽略；Manager.GetCertificate 调用策略前也会先将 SNI 转为 Punycode）。
// 必须与 TLS 层白名单校验同步修改：否则白名单填 gzbao.uk 时，www.gzbao.uk
// 通过 hostInWhitelist 校验后会在 ACME 层被 autocert.HostWhitelist 的精确匹配拒绝，握手仍然失败
func hostWhitelistPolicy(hosts ...string) autocert.HostPolicy {
	whitelist := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if asciiHost, err := idna.Lookup.ToASCII(h); err == nil {
			whitelist = append(whitelist, asciiHost)
		}
	}
	return func(_ context.Context, host string) error {
		for _, domain := range whitelist {
			if domainMatches(domain, host) {
				return nil
			}
		}
		return fmt.Errorf("域名不在白名单内: %s", host)
	}
}

// newHTTPServer 构建 80 端口的 HTTP Server：优先响应 Let's Encrypt 校验请求，其余请求 301 重定向到 HTTPS。
// 直连模式（UseAutoCert=true）下对 Host 头做域名白名单校验：r.Host 完全由客户端控制，
// 不校验则 Host: evil.com 会被 301 到 https://evil.com，构成 Host 头注入/开放重定向面
// （钓鱼链接、缓存投毒辅助），非白名单 Host 一律返回 421 Misdirected Request。
// CDN 模式（UseAutoCert=false）不做 Host 白名单（多域名经 CF 接入属正常形态），
// 但 cdnOnly 在 CDN 模式下默认启用（cdnOnlyEnabled）：非 Cloudflare IP 来源
// 一律 403，防止源站被绕过 CDN 直接访问时伪造 Host 触发 301 开放重定向
// （详见 withCDNOnly）；显式配置 cdnOnly: false 可退出（不推荐）
func newHTTPServer(conf *Config, acmeManager *autocert.Manager) *http.Server {
	appLog.WriteInfoLog("正在初始化 80 端口 HTTP Server（HTTPS 重定向 + ACME 校验响应）...")

	// 创建一个跳转处理器
	baseRedirectHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 拆分 Host 头为主机名与端口（无端口时 port 为空）
		hostname, port := r.Host, ""
		if h, p, err := net.SplitHostPort(r.Host); err == nil {
			hostname, port = h, p
		}

		// 直连模式：Host 必须命中域名白名单（与 443 端口 TLS 白名单策略一致），
		// 否则拒绝重定向，防止 Host 头注入/开放重定向
		if conf.UseAutoCert && !hostInWhitelist(conf.Servers, hostname) {
			appLog.WriteWarnLog("Host 不在白名单内，拒绝重定向: " + sanitizeLogField(r.Host))
			http.Error(w, "invalid host", http.StatusMisdirectedRequest)
			return
		}

		// 拼接新的 HTTPS URL：仅剥离默认的 :80 端口，保留其他非标准端口，
		// 避免形如 example.com:8080 的请求被重定向到 https://example.com（端口丢失）
		host := hostname
		if port != "" && port != "80" {
			host = net.JoinHostPort(hostname, port)
		}

		// 使用 301 (Permanent Redirect) 对 SEO 友好。
		// 必须用 EscapedPath() 而非解码后的 Path：含空格、% 等字符的路径
		// 直接拼接会生成畸形 Location 头（未转义字符破坏 URL 结构）
		target := "https://" + host + r.URL.EscapedPath()
		if len(r.URL.RawQuery) > 0 {
			target += "?" + r.URL.RawQuery
		}

		// 日志脱敏：只记 host+path，不落盘 query string（可能携带 token）；
		// 每请求日志降为 Debug 级并清洗控制字符，避免高并发 I/O 瓶颈与日志注入
		appLog.WriteDebugLog(fmt.Sprintf("[Redirect] HTTP -> HTTPS: %s%s", sanitizeLogField(host), sanitizeLogField(r.URL.Path)))
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})

	// cdnOnly 在 CDN 模式下默认启用（cdnOnlyEnabled）：80 端口同样强制只接受
	// Cloudflare IP 段，防止源站被绕过 CDN 直接访问时伪造 Host 触发 301
	// 开放重定向（钓鱼链接、缓存投毒辅助）。
	// 校验置于 ACME 处理器外层：CDN 模式 ACME 白名单为空（本就不处理挑战），
	// 且直连挑战流量也不应来自非 CF 来源
	var handler http.Handler = acmeManager.HTTPHandler(baseRedirectHandler)
	if conf.cdnOnlyEnabled() {
		handler = withCDNOnly(handler)
	}

	return &http.Server{
		Addr:    ":80",
		Handler: handler,
		// Slowloris 类 DoS 防护：限制读取请求头/空闲连接的时间。
		// ReadTimeout/WriteTimeout 保持 0（不限制）：因承载 WebSocket 长连接；
		// 细粒度的按请求读 deadline 已由 router.go 的 withReadDeadline
		// （http.ResponseController）在 API 路由层实现
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// newHTTPSServer 构建 443 端口的 HTTPS Server：加载本地证书，白名单域名走 ACME 自动证书。
// 证书目录（certs）相对配置文件所在目录解析（baseDir）。
// 同时返回 CertManager，供 main 在收到 SIGHUP 时触发证书热重载
func newHTTPSServer(conf *Config, acmeManager *autocert.Manager, handler http.Handler, baseDir string) (*http.Server, *CertManager, error) {
	appLog.WriteInfoLog("正在初始化 HTTPS Server，扫描证书文件夹...")

	// 1. 初始化管理器
	cm := &CertManager{certDir: filepath.Join(baseDir, "certs")}

	// 2. 初始加载
	if err := cm.LoadCerts(); err != nil {
		return nil, nil, fmt.Errorf("初始加载证书失败: %w", err)
	}

	// CDN 模式（UseAutoCert=false）的 TLS 握手完全依赖本地证书：
	// 若证书目录不存在或没有任何有效证书对（*.pem + 对应 *.key），
	// 每次握手都会因"未找到匹配的证书"失败，服务处于"假启动"状态
	// （端口在监听、进程看似正常，但所有请求都不可用）。
	// 此处 fail-fast，让 systemd 能感知并提示运维放置证书。
	// 直连模式（UseAutoCert=true）依赖 Let's Encrypt，无本地证书属正常，不校验。
	// 注：此刻尚未有并发访问（SIGHUP 监听在 main 中之后才注册），直接读取 len(cm.certs) 安全
	if !conf.UseAutoCert && len(cm.certs) == 0 {
		return nil, nil, fmt.Errorf("CDN 模式必须使用本地证书，但证书目录中未找到任何有效证书对（*.pem + 对应 *.key）: %s", cm.certDir)
	}

	// 3. 将证书切片配置到自定义的 Server 结构体中
	server := &http.Server{
		Addr:      ":443",
		Handler:   handler, // 主路由
		TLSConfig: cm.GetConfig(conf, acmeManager),
		// Slowloris 类 DoS 防护：直连模式下 443 直接暴露，
		// 慢速连接会耗尽文件描述符，必须限制读头/空闲超时。
		// ReadTimeout/WriteTimeout 保持 0（不限制）：因承载 WebSocket/gRPC 长连接；
		// 细粒度的按请求读 deadline 已由 router.go 的 withReadDeadline
		// （http.ResponseController）在 API 路由层实现（/grpcapi 除外）
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	appLog.WriteInfoLog("HTTPS Server 初始化成功（证书加载完成）...")
	return server, cm, nil
}

// LoadCerts 扫描证书目录，加载所有 *.pem（且存在对应 *.key）的证书对。
// 目录不存在或无有效证书对时返回 nil（视为"无本地证书"）：直连模式
// （UseAutoCert=true）完全依赖 Let's Encrypt，通常没有本地 certs/ 目录，
// 不应因此导致进程启动失败（否则 systemd Restart=always 会陷入无限重启）。
// CDN 模式（UseAutoCert=false）的"无证书即假启动"防护由调用方
// newHTTPSServer 负责（启动期 fail-fast），此处不感知运行模式。
func (cm *CertManager) LoadCerts() error {
	files, err := os.ReadDir(cm.certDir)
	if err != nil {
		if os.IsNotExist(err) {
			appLog.WriteWarnLog(fmt.Sprintf("证书目录不存在，跳过本地证书加载: %s", cm.certDir))
			return nil
		}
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
				appLog.WriteErrLog(fmt.Sprintf("跳过证书 [%s]: %v", prefix, err))
				continue
			}
			tempCerts = append(tempCerts, pair)
			appLog.WriteInfoLog(fmt.Sprintf("成功加载/更新证书: %s", prefix))
		}
	}

	cm.mu.Lock()
	// 热重载保护：SIGHUP 触发的重载若扫描不到任何有效证书对
	// （如证书目录被误清空/挂载异常），保留现有证书继续服务，
	// 避免一次误操作导致 CDN 模式全部 TLS 握手失败；
	// 启动期 cm.certs 为空，不命中此分支，行为不变
	if len(tempCerts) == 0 && len(cm.certs) > 0 {
		cm.mu.Unlock()
		appLog.WriteWarnLog(fmt.Sprintf("证书扫描结果为空，保留现有 %d 张证书继续服务: %s", len(cm.certs), cm.certDir))
		return nil
	}
	cm.certs = tempCerts
	cm.mu.Unlock()
	return nil
}

// GetConfig 获取用于 http.Server 的 TLSConfig：
//   - 直连模式 (UseAutoCert=true)：强制域名白名单，非白名单域名直接拒绝握手，
//     避免本地通配符/多 SAN 证书"回退"绕过白名单；
//   - CDN 模式 (UseAutoCert=false)：使用本地长期证书按 SNI 匹配。
//
// MinVersion 显式设为 TLS 1.2：面向公网的网关不应依赖 Go 运行时默认值
// （默认值随 Go 版本变化，历史上曾允许协商出 TLS 1.0/1.1），
// 显式收紧可保证握手版本下限稳定，消除降级协商面。
func (cm *CertManager) GetConfig(conf *Config, acmeManager *autocert.Manager) *tls.Config {
	return &tls.Config{
		// 显式收紧最低协议版本，避免协商出已弃用的 TLS 1.0/1.1
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			// 直连模式：强制白名单校验
			// SNI 完全由客户端控制，落盘前清洗控制字符防日志注入；
			// 成功匹配类日志降为 Debug 级（每握手都触发），拒绝类保留 Info 供安全审计
			sni := sanitizeLogField(hello.ServerName)
			if conf != nil && conf.UseAutoCert {
				// 复用 hostInWhitelist（大小写不敏感 + 子域名匹配），与 80 端口
				// Host 校验及 hostWhitelistPolicy（内部经 idna.Lookup.ToASCII）
				// 语义统一，避免 SNI 为 GOOD.COM 时 80 端口 301 成功、443 握手被拒
				if hostInWhitelist(conf.Servers, hello.ServerName) {
					appLog.WriteDebugLog("域名在白名单列表内，使用 Let's Encrypt 自动处理: " + sni)
					return acmeManager.GetCertificate(hello)
				}
				appLog.WriteInfoLog("域名不在白名单列表内，拒绝 TLS 握手: " + sni)
				return nil, fmt.Errorf("域名不在白名单内: %s", hello.ServerName)
			}

			// CDN 模式：走 Cloudflare 代理，使用本地长期证书
			cm.mu.RLock()
			defer cm.mu.RUnlock()

			// 自动匹配 SNI 域名
			for _, cert := range cm.certs {
				if err := hello.SupportsCertificate(&cert); err == nil {
					appLog.WriteDebugLog("提供本地长期证书域名为: " + sni)
					return &cert, nil
				}
			}

			appLog.WriteInfoLog("未找到匹配的本地证书: " + sni)
			return nil, fmt.Errorf("未找到匹配的证书: %s", hello.ServerName)
		},
	}
}
