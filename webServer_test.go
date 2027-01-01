package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

// ============================================================
// matchPrefix 路由前缀匹配规则
// ============================================================

func TestMatchPrefix(t *testing.T) {
	cases := []struct {
		path, prefix string
		want         bool
	}{
		{"/getapi", "/getapi", true},       // 恰好等于前缀
		{"/getapi/", "/getapi", true},      // 前缀加斜杠
		{"/getapi/users", "/getapi", true}, // 前缀子路径
		{"/getapifoo", "/getapi", false},   // 相似前缀不得误匹配
		{"/getapiX", "/getapi", false},     // 相似前缀不得误匹配
		{"/postapi", "/getapi", false},     // 不同前缀
		{"", "/getapi", false},             // 空路径
		{"/ws", "/ws", true},               // WebSocket 路径
		{"/getapi", "", false},             // 空前缀不命中（避免误匹配所有路径）
	}
	for _, c := range cases {
		if got := matchPrefix(c.path, c.prefix); got != c.want {
			t.Errorf("matchPrefix(%q, %q) = %v, want %v", c.path, c.prefix, got, c.want)
		}
	}
}

// ============================================================
// 配置加载：端口字符串/数字兼容、范围校验、错误包装
// ============================================================

func writeConf(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server_conf.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// boolPtr 构造 *bool（Config.CDNOnly 为 *bool，区分"缺省"与"显式 false"）
func boolPtr(b bool) *bool { return &b }

const minConf = `{
	"v2rayPort": 10001,
	"getApiPort": 10002,
	"postApiPort": 10003,
	"grpcApiPort": 10004,
	"searxPort": 8080,
	"isWs": "/ws",
	"isServers": false,
	"servers": []
}`

func TestLoadConfigStringAndNumericPorts(t *testing.T) {
	// 历史写法：端口为字符串
	conf, err := loadConfig(writeConf(t, `{
		"v2rayPort": "10001",
		"getApiPort": "10002",
		"postApiPort": "10003",
		"grpcApiPort": "10004",
		"searxPort": "8080"
	}`))
	if err != nil {
		t.Fatalf("字符串端口配置应加载成功: %v", err)
	}
	if conf.V2rayPort != 10001 || conf.SearxPort != 8080 {
		t.Errorf("端口解析错误: v2rayPort=%d searxPort=%d", conf.V2rayPort, conf.SearxPort)
	}

	// 新写法：端口为数字
	conf, err = loadConfig(writeConf(t, minConf))
	if err != nil {
		t.Fatalf("数字端口配置应加载成功: %v", err)
	}
	if conf.GrpcApiPort != 10004 {
		t.Errorf("grpcApiPort=%d, want 10004", conf.GrpcApiPort)
	}
	if conf.WsPath != "/ws" {
		t.Errorf("WsPath=%q, want /ws", conf.WsPath)
	}
}

func TestLoadConfigInvalidPorts(t *testing.T) {
	cases := []struct {
		name string
		conf string
	}{
		{"端口为 0", `{"v2rayPort": 0, "getApiPort": 1, "postApiPort": 1, "grpcApiPort": 1, "searxPort": 1}`},
		{"端口为负数", `{"v2rayPort": -1, "getApiPort": 1, "postApiPort": 1, "grpcApiPort": 1, "searxPort": 1}`},
		{"端口超范围", `{"v2rayPort": 70000, "getApiPort": 1, "postApiPort": 1, "grpcApiPort": 1, "searxPort": 1}`},
		{"端口缺失", `{"getApiPort": 1, "postApiPort": 1, "grpcApiPort": 1, "searxPort": 1}`},
		{"端口非整数", `{"v2rayPort": "abc", "getApiPort": 1, "postApiPort": 1, "grpcApiPort": 1, "searxPort": 1}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err == nil {
				t.Errorf("非法端口配置应返回错误: %s", c.conf)
			}
		})
	}
}

// 两个后端服务配同一端口几乎必然是配置笔误（复制粘贴忘改），
// 后端占用 80/443 会与 webServer 自身监听冲突，均必须在启动期 fail-fast
func TestLoadConfigPortConflicts(t *testing.T) {
	failCases := []struct {
		name string
		conf string
	}{
		{"v2ray 与 getApi 同端口", `{"v2rayPort": 10001, "getApiPort": 10001, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 8080}`},
		{"postApi 与 searx 同端口", `{"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 8080, "grpcApiPort": 10004, "searxPort": 8080}`},
		{"grpc 与 searx 同端口", `{"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 8080, "searxPort": 8080}`},
		{"后端占用 80 端口", `{"v2rayPort": 80, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 8080}`},
		{"后端占用 443 端口", `{"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 443}`},
	}
	for _, c := range failCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err == nil {
				t.Errorf("端口重复配置应返回错误: %s", c.conf)
			}
		})
	}
	// 全部端口互不相同（含默认配置）应正常加载
	if _, err := loadConfig(writeConf(t, minConf)); err != nil {
		t.Errorf("端口互不相同的配置不应返回错误: %v", err)
	}
}

// 直连模式（isServers=true）白名单为空会导致所有 TLS 握手被拒、服务静默不可用，
// 必须在启动期 fail-fast；WsPath 非空时必须是以 / 开头、不以 / 结尾的合法路径
func TestLoadConfigValidateServersAndWsPath(t *testing.T) {
	const ports = `"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 8080`

	failCases := []struct {
		name string
		conf string
	}{
		{"直连模式白名单为空", `{` + ports + `,"isServers": true,"servers": [],"isWs": "/ws"}`},
		{"直连模式白名单缺失", `{` + ports + `,"isServers": true,"isWs": "/ws"}`},
		{"WsPath 不以 / 开头", `{` + ports + `,"isWs": "ws"}`},
		{"WsPath 以 / 结尾", `{` + ports + `,"isWs": "/ws/"}`},
	}
	for _, c := range failCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err == nil {
				t.Errorf("非法配置应返回错误: %s", c.conf)
			}
		})
	}

	okCases := []struct {
		name string
		conf string
	}{
		{"直连模式白名单非空", `{` + ports + `,"isServers": true,"servers": ["example.com"],"isWs": "/ws"}`},
		{"CDN 模式白名单为空合法", `{` + ports + `,"isServers": false,"servers": [],"isWs": "/ws"}`},
		{"WsPath 为空表示不启用", `{` + ports + `,"isWs": ""}`},
		{"WsPath 合法多级路径", `{` + ports + `,"isWs": "/v2ray/ws"}`},
	}
	for _, c := range okCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err != nil {
				t.Errorf("合法配置不应返回错误: %v", err)
			}
		})
	}
}

// apiRateBurst 处于 (0,1) 区间：令牌桶初始 tokens < 1，首个请求即被拒绝，
// 四条 API 路由全量 429 且无启动期告警，排查困难，必须启动期 fail-fast；
// <=0 为合法值（使用默认值），>=1 为合法值
func TestLoadConfigApiRateBurstRange(t *testing.T) {
	const ports = `"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 8080`

	failCases := []struct {
		name string
		conf string
	}{
		{"apiRateBurst=0.5", `{` + ports + `,"apiRateBurst": 0.5}`},
		{"apiRateBurst=0.999", `{` + ports + `,"apiRateBurst": 0.999}`},
	}
	for _, c := range failCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err == nil {
				t.Errorf("apiRateBurst 处于 (0,1) 区间应返回错误: %s", c.conf)
			}
		})
	}

	okCases := []struct {
		name string
		conf string
	}{
		{"apiRateBurst 缺省（使用默认）", `{` + ports + `}`},
		{"apiRateBurst=0（使用默认）", `{` + ports + `,"apiRateBurst": 0}`},
		{"apiRateBurst=-1（使用默认）", `{` + ports + `,"apiRateBurst": -1}`},
		{"apiRateBurst=1（边界值）", `{` + ports + `,"apiRateBurst": 1}`},
		{"apiRateBurst=40（常规值）", `{` + ports + `,"apiRateBurst": 40}`},
	}
	for _, c := range okCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err != nil {
				t.Errorf("合法配置不应返回错误: %v", err)
			}
		})
	}
}

func TestLoadConfigFileErrors(t *testing.T) {
	if _, err := loadConfig(filepath.Join(t.TempDir(), "nonexistent.json")); err == nil {
		t.Error("配置文件不存在时应返回错误")
	}
	if _, err := loadConfig(writeConf(t, `{invalid json`)); err == nil {
		t.Error("非法 JSON 应返回错误")
	}
}

// ============================================================
// 证书匹配：CDN 模式本地证书 SNI 匹配 / 直连模式白名单拒绝
// ============================================================

// generateSelfSignedCert 生成自签名证书并写入 certDir（cert.pem + cert.key），返回证书 PEM 块
func generateSelfSignedCert(t *testing.T, certDir, domain string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: domain},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{domain},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := os.WriteFile(filepath.Join(certDir, domain+".pem"), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, domain+".key"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCertManagerLoadAndMatch(t *testing.T) {
	certDir := t.TempDir()
	generateSelfSignedCert(t, certDir, "example.com")

	cm := &CertManager{certDir: certDir}
	if err := cm.LoadCerts(); err != nil {
		t.Fatalf("LoadCerts 失败: %v", err)
	}
	if len(cm.certs) != 1 {
		t.Fatalf("应加载 1 张证书, 实际 %d", len(cm.certs))
	}

	// CDN 模式（UseAutoCert=false）：SNI 命中本地证书
	conf := &Config{UseAutoCert: false}
	tlsConf := cm.GetConfig(conf, nil)
	hello := &tls.ClientHelloInfo{
		ServerName:        "example.com",
		SupportedVersions: []uint16{tls.VersionTLS13, tls.VersionTLS12},
	}
	cert, err := tlsConf.GetCertificate(hello)
	if err != nil || cert == nil {
		t.Fatalf("CDN 模式应返回本地证书: cert=%v err=%v", cert, err)
	}

	// CDN 模式：未收录域名应报错
	if _, err := tlsConf.GetCertificate(&tls.ClientHelloInfo{ServerName: "unknown.com"}); err == nil {
		t.Error("未收录域名应返回错误")
	}
}

func TestCertManagerWhitelistReject(t *testing.T) {
	certDir := t.TempDir()
	// 即使本地存在证书，直连模式下非白名单域名也必须被拒绝（不得回退本地证书）
	generateSelfSignedCert(t, certDir, "evil.com")

	cm := &CertManager{certDir: certDir}
	if err := cm.LoadCerts(); err != nil {
		t.Fatalf("LoadCerts 失败: %v", err)
	}

	conf := &Config{UseAutoCert: true, Servers: []string{"good.com"}}
	tlsConf := cm.GetConfig(conf, nil)
	if _, err := tlsConf.GetCertificate(&tls.ClientHelloInfo{ServerName: "evil.com"}); err == nil {
		t.Error("直连模式下非白名单域名应拒绝握手")
	}
}

// ============================================================
// 域名白名单：精确匹配 + 子域名匹配（与 ECH.works isDomainAllowed 语义一致）
// ============================================================

func TestHostInWhitelistSubdomains(t *testing.T) {
	servers := []string{"gzbao.uk", "good.com"}
	cases := []struct {
		hostname string
		want     bool
	}{
		{"gzbao.uk", true},           // 精确匹配
		{"www.gzbao.uk", true},       // 子域名匹配
		{"a.b.gzbao.uk", true},       // 多级子域名匹配
		{"WWW.GZBAO.UK", true},       // 子域名大小写不敏感
		{"Good.COM", true},           // 精确匹配大小写不敏感
		{"evil-gzbao.uk", false},     // 相似前缀域名不得误放行
		{"notgzbao.uk", false},       // 后缀拼接域名不得误放行
		{"gzbao.uk.evil.com", false}, // 反向拼接域名不得误放行
		{"good.com.evil.com", false},
		{"evil.com", false},
	}
	for _, c := range cases {
		if got := hostInWhitelist(servers, c.hostname); got != c.want {
			t.Errorf("hostInWhitelist(%q) = %v, want %v", c.hostname, got, c.want)
		}
	}
	// 白名单为空时任何主机名都不命中（与 TLS 层"空列表拒绝所有"行为一致）
	if hostInWhitelist(nil, "gzbao.uk") || hostInWhitelist([]string{}, "www.gzbao.uk") {
		t.Error("空白名单不应命中任何主机名")
	}
}

// ACME HostPolicy 必须与 TLS 层白名单语义同步：子域名在两层都放行，
// 否则 www.gzbao.uk 通过 hostInWhitelist 后仍会在 ACME 层被拒绝
func TestACMEHostPolicySubdomains(t *testing.T) {
	policy := hostWhitelistPolicy("gzbao.uk")
	ctx := context.Background()
	allowed := []string{"gzbao.uk", "www.gzbao.uk", "a.b.gzbao.uk", "WWW.GZBAO.UK"}
	for _, host := range allowed {
		if err := policy(ctx, host); err != nil {
			t.Errorf("域名 %q 应放行, 实际被拒绝: %v", host, err)
		}
	}
	denied := []string{"evil-gzbao.uk", "notgzbao.uk", "gzbao.uk.evil.com", "evil.com"}
	for _, host := range denied {
		if err := policy(ctx, host); err == nil {
			t.Errorf("域名 %q 应拒绝, 实际被放行", host)
		}
	}
	// 空白名单策略拒绝所有（CDN 模式 ACME 语义不变）
	if err := hostWhitelistPolicy()(ctx, "gzbao.uk"); err == nil {
		t.Error("空白名单应拒绝所有域名")
	}
}

// 直连模式下子域名 SNI 应通过白名单校验进入 ACME 证书处理流程
// （缓存无证书时 ACME 返回"无可用证书"类错误，而非白名单拒绝）；
// 相似前缀域名仍必须被白名单拒绝
func TestCertManagerWhitelistSubdomainAccepted(t *testing.T) {
	cm := &CertManager{certDir: t.TempDir()}
	conf := &Config{UseAutoCert: true, Servers: []string{"gzbao.uk"}}
	tlsConf := cm.GetConfig(conf, &autocert.Manager{Cache: autocert.DirCache(t.TempDir())})

	if _, err := tlsConf.GetCertificate(&tls.ClientHelloInfo{ServerName: "www.gzbao.uk"}); err != nil && strings.Contains(err.Error(), "域名不在白名单内") {
		t.Errorf("子域名 SNI 应通过白名单校验，却被拒绝: %v", err)
	}
	if _, err := tlsConf.GetCertificate(&tls.ClientHelloInfo{ServerName: "evil-gzbao.uk"}); err == nil || !strings.Contains(err.Error(), "域名不在白名单内") {
		t.Errorf("相似前缀域名应被白名单拒绝: %v", err)
	}
}

// CDN 模式（UseAutoCert=false）下本地证书是 TLS 握手的硬性依赖：
// 证书目录不存在或无有效证书对时，newHTTPSServer 必须 fail-fast，
// 否则服务"假启动"（端口监听正常但所有握手失败）；
// 直连模式（UseAutoCert=true）依赖 Let's Encrypt，无本地证书属正常
func TestNewHTTPSServerCDNModeRequiresLocalCerts(t *testing.T) {
	cdnConf := &Config{UseAutoCert: false}
	autoConf := &Config{UseAutoCert: true, Servers: []string{"example.com"}}
	minACME := &autocert.Manager{Cache: autocert.DirCache(t.TempDir())}

	// CDN 模式 + 证书目录不存在 → fail-fast
	if _, _, err := newHTTPSServer(cdnConf, nil, http.NotFoundHandler(), t.TempDir()); err == nil {
		t.Error("CDN 模式证书目录不存在时 newHTTPSServer 应返回错误（fail-fast）")
	}

	// CDN 模式 + 证书目录存在但为空 → fail-fast
	emptyBase := t.TempDir()
	if err := os.Mkdir(filepath.Join(emptyBase, "certs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := newHTTPSServer(cdnConf, nil, http.NotFoundHandler(), emptyBase); err == nil {
		t.Error("CDN 模式证书目录为空时 newHTTPSServer 应返回错误（fail-fast）")
	}

	// CDN 模式 + 证书对全部无效（只有 .pem 无 .key）→ fail-fast
	brokenBase := t.TempDir()
	brokenCertDir := filepath.Join(brokenBase, "certs")
	if err := os.Mkdir(brokenCertDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenCertDir, "example.com.pem"), []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := newHTTPSServer(cdnConf, nil, http.NotFoundHandler(), brokenBase); err == nil {
		t.Error("CDN 模式无有效证书对时 newHTTPSServer 应返回错误（fail-fast）")
	}

	// CDN 模式 + 有效证书对 → 正常启动
	okBase := t.TempDir()
	okCertDir := filepath.Join(okBase, "certs")
	if err := os.Mkdir(okCertDir, 0o755); err != nil {
		t.Fatal(err)
	}
	generateSelfSignedCert(t, okCertDir, "example.com")
	if _, _, err := newHTTPSServer(cdnConf, nil, http.NotFoundHandler(), okBase); err != nil {
		t.Errorf("CDN 模式有有效证书时应正常启动: %v", err)
	}

	// 直连模式 + 无本地证书目录 → 正常启动（依赖 Let's Encrypt）
	if _, _, err := newHTTPSServer(autoConf, minACME, http.NotFoundHandler(), t.TempDir()); err != nil {
		t.Errorf("直连模式不应依赖本地证书: %v", err)
	}
}

// ============================================================
// 限流器基础行为
// ============================================================

func TestIPRateLimiterAllow(t *testing.T) {
	l := newIPRateLimiter(1, 2) // 1 req/s，突发 2
	if ok, _ := l.allow("1.2.3.4"); !ok {
		t.Fatal("突发容量内的首个请求应放行")
	}
	if ok, _ := l.allow("1.2.3.4"); !ok {
		t.Fatal("突发容量内的第二个请求应放行")
	}
	if ok, retry := l.allow("1.2.3.4"); ok {
		t.Error("超出突发容量应拒绝")
	} else if retry <= 0 {
		t.Error("被拒绝时应返回正的 Retry-After 时长")
	}
	// 不同 IP 配额独立
	if ok, _ := l.allow("5.6.7.8"); !ok {
		t.Error("其他 IP 应有独立配额")
	}
}

// NTP 时钟回拨（now 早于桶的 last）时不得扣减令牌造成误拒：
// 负时间间隔应跳过补充而非累加负值
func TestIPRateLimiterClockRollback(t *testing.T) {
	l := newIPRateLimiter(1, 2)
	ip := "1.2.3.4"
	// 模拟回拨：桶的 last 位于"未来"1 小时，当前时间相对为负间隔
	s := l.shardFor(ip)
	s.mu.Lock()
	s.buckets[ip] = &rateBucket{tokens: 1, last: time.Now().Add(time.Hour)}
	s.mu.Unlock()
	if ok, _ := l.allow(ip); !ok {
		t.Error("时钟回拨时不应扣减令牌导致误拒")
	}
}

// 确保 clientIP 在 trustXFF=false 或 RemoteAddr 非 Cloudflare 时忽略 XFF 头
// （防伪造 XFF 绕过限流，含源站被直连的场景）
func TestClientIPIgnoresXFFWhenUntrusted(t *testing.T) {
	// trustXFF=false：忽略 XFF，用 RemoteAddr
	r := &http.Request{Header: make(http.Header), RemoteAddr: "9.9.9.9:1234"}
	r.Header.Set("X-Forwarded-For", "1.1.1.1")
	if got := clientIP(r, false); got != "9.9.9.9" {
		t.Errorf("clientIP=%q, want 9.9.9.9", got)
	}
	// trustXFF=true 但 RemoteAddr 非 Cloudflare（源站被直连）：仍忽略 XFF
	if got := clientIP(r, true); got != "9.9.9.9" {
		t.Errorf("clientIP(trustXFF, non-CF)=%q, want 9.9.9.9", got)
	}
}

// 确保 clientIP 在 trustXFF=true 且 RemoteAddr 为 Cloudflare 时取 XFF 最右条目
// （Cloudflare 把真实客户端 IP 追加到 XFF 末尾，最右即真实客户端；
// 攻击者伪造的 XFF 值被挤到左侧，不影响取值）
func TestClientITakesRightmostXFFFromCloudflare(t *testing.T) {
	// 使用 Cloudflare IPv4 段（173.245.48.0/20）内的地址作为 RemoteAddr
	r := &http.Request{Header: make(http.Header), RemoteAddr: "173.245.48.1:1234"}
	r.Header.Set("X-Forwarded-For", "1.1.1.1, 2.2.2.2, 3.3.3.3")
	if got := clientIP(r, true); got != "3.3.3.3" {
		t.Errorf("clientIP=%q, want 3.3.3.3", got)
	}
	// 单一 XFF 值（CF 只追加一跳）也应正确取最右
	r2 := &http.Request{Header: make(http.Header), RemoteAddr: "104.16.0.1:1234"}
	r2.Header.Set("X-Forwarded-For", "5.5.5.5")
	if got := clientIP(r2, true); got != "5.5.5.5" {
		t.Errorf("clientIP=%q, want 5.5.5.5", got)
	}
}

// newProxy 的 Rewrite 必须以覆盖写入方式下发 X-Real-IP（clientIP 解析结果）：
// SetXForwarded 对已有 XFF 是追加而非覆盖，客户端伪造值会留在 XFF 左侧，
// 后端若取 XFF 最左条目做 IP 维度决策会被伪造值绕过；X-Real-IP 由本层
// Set 覆盖，后端以其为准即不可伪造。
func TestProxyRewriteSetsXRealIP(t *testing.T) {
	mkReq := func(remoteAddr, xff string) *http.Request {
		r := &http.Request{
			Header:     make(http.Header),
			RemoteAddr: remoteAddr,
			URL:        &url.URL{Path: "/getapi/users"},
			Method:     http.MethodGet,
		}
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	runRewrite := func(t *testing.T, in *http.Request, trustXFF bool) *httputil.ProxyRequest {
		t.Helper()
		proxy, err := newProxy(8080, "/getapi", false, true, trustXFF)
		if err != nil {
			t.Fatalf("newProxy: %v", err)
		}
		pr := &httputil.ProxyRequest{In: in, Out: in.Clone(context.Background())}
		proxy.Rewrite(pr)
		return pr
	}

	// 场景 1：CDN 模式，对端为 Cloudflare IP；XFF 为"伪造值, 真实客户端"，
	// 且客户端同时伪造了 X-Real-IP → 必须覆盖为 XFF 最右条目（真实客户端）
	in := mkReq("173.245.48.1:1234", "1.1.1.1, 9.8.7.6")
	in.Header.Set("X-Real-IP", "6.6.6.6")
	pr := runRewrite(t, in, true)
	if got := pr.Out.Header.Get("X-Real-IP"); got != "9.8.7.6" {
		t.Errorf("X-Real-IP=%q, want 9.8.7.6（应取 XFF 最右真实条目并覆盖伪造值）", got)
	}

	// 场景 2：直连模式（trustXFF=false），无论 XFF 与伪造 X-Real-IP 为何值，
	// 一律以对端地址覆盖写入（源站被直连时 XFF 不可信）
	in2 := mkReq("9.9.9.9:1234", "1.1.1.1, 2.2.2.2")
	in2.Header.Set("X-Real-IP", "6.6.6.6")
	pr2 := runRewrite(t, in2, false)
	if got := pr2.Out.Header.Get("X-Real-IP"); got != "9.9.9.9" {
		t.Errorf("X-Real-IP=%q, want 9.9.9.9（直连模式应取对端地址）", got)
	}

	// 场景 3：trustXFF=true 但对端非 Cloudflare IP（源站被直连），
	// XFF 不可信 → 同样回退对端地址
	in3 := mkReq("9.9.9.9:1234", "1.1.1.1, 2.2.2.2")
	pr3 := runRewrite(t, in3, true)
	if got := pr3.Out.Header.Get("X-Real-IP"); got != "9.9.9.9" {
		t.Errorf("X-Real-IP=%q, want 9.9.9.9（非 CF 对端应回退对端地址）", got)
	}
}

// 确保 isCloudflareIP 正确识别 Cloudflare 网段内外的地址
func TestIsCloudflareIP(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"173.245.48.1:443", true},   // CF IPv4 段内
		{"104.16.0.1:443", true},     // CF IPv4 段内
		{"192.168.1.1:443", false},   // 非 CF
		{"9.9.9.9:443", false},       // 非 CF
		{"[2400:cb00::1]:443", true}, // CF IPv6 段内
		{"[2001:db8::1]:443", false}, // 非 CF
		{"not-an-ip", false},         // 非法地址
	}
	for _, c := range cases {
		if got := isCloudflareIP(c.addr); got != c.want {
			t.Errorf("isCloudflareIP(%q)=%v, want %v", c.addr, got, c.want)
		}
	}
}

// ============================================================
// 80 端口重定向：直连模式 Host 白名单校验（防 Host 注入/开放重定向）
// ============================================================

func TestHTTPServerHostWhitelist(t *testing.T) {
	// 最小化 acmeManager（仅 DirCache）：非 /.well-known/acme-challenge/ 路径
	// 一律透传给 fallback，测试只关心重定向处理器的 Host 校验逻辑
	acmeManager := &autocert.Manager{Cache: autocert.DirCache(t.TempDir())}
	conf := &Config{UseAutoCert: true, Servers: []string{"good.com"}}
	srv := newHTTPServer(conf, acmeManager)

	cases := []struct {
		name     string
		host     string
		wantCode int
		wantLoc  string
	}{
		{
			name:     "白名单域名正常重定向",
			host:     "good.com",
			wantCode: http.StatusMovedPermanently,
			wantLoc:  "https://good.com/foo",
		},
		{
			name:     "非白名单域名拒绝（Host 注入）",
			host:     "evil.com",
			wantCode: http.StatusMisdirectedRequest,
		},
		{
			name:     "白名单域名带 :80 端口",
			host:     "good.com:80",
			wantCode: http.StatusMovedPermanently,
			wantLoc:  "https://good.com/foo",
		},
		{
			name:     "白名单域名带非标准端口需保留",
			host:     "good.com:8443",
			wantCode: http.StatusMovedPermanently,
			wantLoc:  "https://good.com:8443/foo",
		},
		{
			name:     "非白名单域名带端口同样拒绝",
			host:     "evil.com:8080",
			wantCode: http.StatusMisdirectedRequest,
		},
		{
			name:     "大小写不敏感匹配",
			host:     "GOOD.COM",
			wantCode: http.StatusMovedPermanently,
			wantLoc:  "https://GOOD.COM/foo",
		},
		{
			name:     "白名单子域名正常重定向",
			host:     "www.good.com",
			wantCode: http.StatusMovedPermanently,
			wantLoc:  "https://www.good.com/foo",
		},
		{
			name:     "相似前缀域名拒绝（evil-good.com）",
			host:     "evil-good.com",
			wantCode: http.StatusMisdirectedRequest,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+c.host+"/foo", nil)
			req.Host = c.host
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)

			if rec.Code != c.wantCode {
				t.Errorf("状态码 = %d, want %d (Location: %s)", rec.Code, c.wantCode, rec.Header().Get("Location"))
			}
			if c.wantLoc != "" {
				if got := rec.Header().Get("Location"); got != c.wantLoc {
					t.Errorf("Location = %q, want %q", got, c.wantLoc)
				}
			}
		})
	}
}

// CDN 模式（UseAutoCert=false）不做 Host 白名单校验，行为保持不变。
// 显式关闭 cdnOnly（新默认下 CDN 模式启用，非 CF 来源会 403），
// 以隔离本测试关注的 Host 校验逻辑
func TestHTTPServerCDNModeNoHostCheck(t *testing.T) {
	acmeManager := &autocert.Manager{Cache: autocert.DirCache(t.TempDir())}
	conf := &Config{UseAutoCert: false, CDNOnly: boolPtr(false)}
	srv := newHTTPServer(conf, acmeManager)

	req := httptest.NewRequest(http.MethodGet, "http://anything.example/foo", nil)
	req.Host = "anything.example"
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusMovedPermanently {
		t.Errorf("CDN 模式应正常重定向, 状态码 = %d", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "https://anything.example/foo" {
		t.Errorf("Location = %q", got)
	}
}

// ============================================================
// cdnOnly：CDN 模式代码层强制仅 Cloudflare IP 段可访问
// ============================================================

// cdnOnly 配置校验：仅 CDN 模式下合法；与直连模式同开属矛盾配置，启动期 fail-fast；
// 键缺省时 CDN 模式默认启用（安全默认，防 Host 开放重定向/XFF 伪造/直连后端），
// 直连模式默认关闭；显式 false 可退出 CDN 模式的 CF-only 校验
func TestLoadConfigCDNOnly(t *testing.T) {
	const ports = `"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 8080`

	// CDN 模式 + cdnOnly=true → 合法且启用
	conf, err := loadConfig(writeConf(t, `{`+ports+`,"isServers": false,"cdnOnly": true}`))
	if err != nil {
		t.Fatalf("CDN 模式 cdnOnly=true 应加载成功: %v", err)
	}
	if !conf.cdnOnlyEnabled() {
		t.Error("CDN 模式 cdnOnly=true 应启用")
	}
	// 直连模式 + cdnOnly=true → 矛盾配置，fail-fast
	if _, err := loadConfig(writeConf(t, `{`+ports+`,"isServers": true,"servers": ["example.com"],"cdnOnly": true}`)); err == nil {
		t.Error("直连模式 cdnOnly=true 应返回错误（矛盾配置）")
	}
	// cdnOnly 缺省 + CDN 模式 → 默认启用（安全默认）
	conf, err = loadConfig(writeConf(t, minConf))
	if err != nil {
		t.Fatalf("cdnOnly 缺省应加载成功: %v", err)
	}
	if !conf.cdnOnlyEnabled() {
		t.Error("CDN 模式 cdnOnly 缺省应默认启用")
	}
	// cdnOnly 缺省 + 直连模式 → 默认关闭
	conf, err = loadConfig(writeConf(t, `{`+ports+`,"isServers": true,"servers": ["example.com"]}`))
	if err != nil {
		t.Fatalf("直连模式 cdnOnly 缺省应加载成功: %v", err)
	}
	if conf.cdnOnlyEnabled() {
		t.Error("直连模式 cdnOnly 缺省应默认关闭")
	}
	// CDN 模式 + cdnOnly=false → 合法，显式关闭（退出 CF-only 校验）
	conf, err = loadConfig(writeConf(t, `{`+ports+`,"isServers": false,"cdnOnly": false}`))
	if err != nil {
		t.Fatalf("CDN 模式 cdnOnly=false 应加载成功: %v", err)
	}
	if conf.cdnOnlyEnabled() {
		t.Error("CDN 模式 cdnOnly=false 应显式关闭")
	}
}

// cdnOnly=true（CDN 模式）：非 Cloudflare 来源一律 403（API 路由与静态路由均被
// 拦截，且请求不会到达后端），Cloudflare 来源正常转发
func TestBuildRouterCDNOnlyRejectsNonCF(t *testing.T) {
	port, pathCh := startPathRecordingBackend(t)
	conf := &Config{
		V2rayPort:   10001,
		GetApiPort:  port,
		PostApiPort: 10003,
		GrpcApiPort: 10004,
		SearxPort:   8080,
		WsPath:      defaultWsPath,
		CDNOnly:     boolPtr(true),
	}
	handler, err := buildRouter(conf, t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}

	// 非 CF 来源：API 路由与静态路由均 403
	for _, path := range []string{"/getapi/users", "/postapi/v1/data", "/unknown"} {
		req := httptest.NewRequest(http.MethodGet, "http://example.com"+path, nil)
		req.RemoteAddr = "9.9.9.9:1234" // 非 CF 网段
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s 非 CF 来源应返回 403, got %d", path, rec.Code)
		}
	}
	// 非 CF 来源的请求不应到达后端
	select {
	case p := <-pathCh:
		t.Errorf("非 CF 来源的请求不应到达后端, got %q", p)
	default:
	}

	// CF 来源（IPv4 段内）：正常转发
	req := httptest.NewRequest(http.MethodGet, "http://example.com/getapi/users", nil)
	req.RemoteAddr = "173.245.48.1:1234"
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got := recvBackendPath(t, pathCh); got != "/users" {
		t.Errorf("CF 来源后端收到路径 = %q, want /users", got)
	}

	// CF 来源（IPv6 段内）：同样放行
	req6 := httptest.NewRequest(http.MethodGet, "http://example.com/getapi/users", nil)
	req6.RemoteAddr = "[2400:cb00::1]:1234"
	handler.ServeHTTP(httptest.NewRecorder(), req6)
	if got := recvBackendPath(t, pathCh); got != "/users" {
		t.Errorf("CF IPv6 来源后端收到路径 = %q, want /users", got)
	}
}

// cdnOnly 缺省（CDN 模式）：默认启用（安全默认），非 CF 来源 403；
// 显式 false：行为与旧版一致，非 CF 来源不被拦截
func TestBuildRouterCDNOnlyDefaultEnabledInCDNMode(t *testing.T) {
	port, pathCh := startPathRecordingBackend(t)
	baseConf := func(cdnOnly *bool) *Config {
		return &Config{
			V2rayPort:   10001,
			GetApiPort:  port,
			PostApiPort: 10003,
			GrpcApiPort: 10004,
			SearxPort:   8080,
			WsPath:      defaultWsPath,
			CDNOnly:     cdnOnly,
		}
	}

	// 缺省（nil）：CDN 模式默认启用，非 CF 来源 403
	handler, err := buildRouter(baseConf(nil), t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://example.com/getapi/users", nil)
	req.RemoteAddr = "9.9.9.9:1234" // 非 CF 网段
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cdnOnly 缺省时 CDN 模式非 CF 来源应返回 403, got %d", rec.Code)
	}

	// 显式 false：非 CF 来源正常转发（行为与旧版一致）
	handler2, err := buildRouter(baseConf(boolPtr(false)), t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "http://example.com/getapi/users", nil)
	req2.RemoteAddr = "9.9.9.9:1234"
	handler2.ServeHTTP(httptest.NewRecorder(), req2)
	if got := recvBackendPath(t, pathCh); got != "/users" {
		t.Errorf("cdnOnly=false 时非 CF 来源应正常转发, 后端收到路径 = %q, want /users", got)
	}
}

// 直连模式下即使 CDNOnly=true（绕过 validate() 直接构造 Config）也不做 CF 校验：
// 源站本就面向公网开放，cdnOnlyEnabled 在直连模式恒返回 false 为防御性保留
func TestBuildRouterCDNOnlyIgnoredInDirectMode(t *testing.T) {
	port, pathCh := startPathRecordingBackend(t)
	conf := &Config{
		V2rayPort:   10001,
		GetApiPort:  port,
		PostApiPort: 10003,
		GrpcApiPort: 10004,
		SearxPort:   8080,
		WsPath:      defaultWsPath,
		UseAutoCert: true,
		CDNOnly:     boolPtr(true), // 矛盾配置，绕过 validate() 直接构造
	}
	handler, err := buildRouter(conf, t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://example.com/getapi/users", nil)
	req.RemoteAddr = "9.9.9.9:1234"
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got := recvBackendPath(t, pathCh); got != "/users" {
		t.Errorf("直连模式不应做 CF 校验, 后端收到路径 = %q, want /users", got)
	}
}

// cdnOnly=true（CDN 模式）：80 端口非 CF 来源 403（防直连伪造 Host 触发
// 301 开放重定向），CF 来源正常 301
func TestHTTPServerCDNOnly(t *testing.T) {
	acmeManager := &autocert.Manager{Cache: autocert.DirCache(t.TempDir())}
	conf := &Config{UseAutoCert: false, CDNOnly: boolPtr(true)}
	srv := newHTTPServer(conf, acmeManager)

	// 非 CF 来源：即使 Host 合法也 403，不产生 301（防开放重定向）
	req := httptest.NewRequest(http.MethodGet, "http://evil.com/foo", nil)
	req.Host = "evil.com"
	req.RemoteAddr = "9.9.9.9:1234"
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("非 CF 来源应返回 403, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("非 CF 来源不应产生重定向, Location=%q", loc)
	}

	// CF 来源：正常 301 重定向
	req2 := httptest.NewRequest(http.MethodGet, "http://good.com/foo", nil)
	req2.Host = "good.com"
	req2.RemoteAddr = "104.16.0.1:1234" // CF IPv4 段内
	rec2 := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusMovedPermanently {
		t.Errorf("CF 来源应正常重定向, got %d", rec2.Code)
	}
	if got := rec2.Header().Get("Location"); got != "https://good.com/foo" {
		t.Errorf("Location = %q, want https://good.com/foo", got)
	}
}

// ============================================================
// Cloudflare IP 段自动更新：解析 / 存储 / 缓存 / 远程拉取
// ============================================================

// parseCFIPCIDRs 合法网段应解析成功，含非法行应返回错误
func TestParseCFIPCIDRs(t *testing.T) {
	ranges, err := parseCFIPCIDRs([]string{"10.0.0.0/8", "192.168.0.0/16"})
	if err != nil {
		t.Fatalf("parseCFIPCIDRs 失败: %v", err)
	}
	if len(ranges) != 2 {
		t.Errorf("len=%d, want 2", len(ranges))
	}
	if _, err := parseCFIPCIDRs([]string{"not-a-cidr"}); err == nil {
		t.Error("含非法网段应返回错误")
	}
}

// cfRangeStore 的 contains/update 应线程安全地整体替换网段
func TestCFRangeStore(t *testing.T) {
	store := &cfRangeStore{ranges: mustParseCFIPCIDRs([]string{"10.0.0.0/8"})}
	if !store.contains(net.ParseIP("10.1.2.3")) {
		t.Error("10.1.2.3 应命中 10.0.0.0/8")
	}
	if store.contains(net.ParseIP("192.168.1.1")) {
		t.Error("192.168.1.1 不应命中 10.0.0.0/8")
	}
	// 整体替换后旧网段失效、新网段生效
	store.update(mustParseCFIPCIDRs([]string{"172.16.0.0/12"}), "remote", time.Now())
	if store.contains(net.ParseIP("10.1.2.3")) {
		t.Error("更新后 10.1.2.3 不应再命中")
	}
	if !store.contains(net.ParseIP("172.16.0.1")) {
		t.Error("更新后 172.16.0.1 应命中 172.16.0.0/12")
	}
}

// 缓存文件 save → load 应完整往返（时间戳 + IPv4/IPv6 列表）
func TestCFIPCacheRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), cfIPCacheFileName)
	cache := &cfIPCache{
		FetchedAt: time.Now().Truncate(time.Second),
		IPv4:      []string{"1.1.1.0/24"},
		IPv6:      []string{"2400:cb00::/32"},
	}
	if err := saveCFIPCache(path, cache); err != nil {
		t.Fatalf("saveCFIPCache 失败: %v", err)
	}
	loaded, err := loadCFIPCache(path)
	if err != nil {
		t.Fatalf("loadCFIPCache 失败: %v", err)
	}
	if !loaded.FetchedAt.Equal(cache.FetchedAt) {
		t.Errorf("FetchedAt=%v, want %v", loaded.FetchedAt, cache.FetchedAt)
	}
	if len(loaded.IPv4) != 1 || loaded.IPv4[0] != "1.1.1.0/24" {
		t.Errorf("IPv4=%v", loaded.IPv4)
	}
	if len(loaded.IPv6) != 1 || loaded.IPv6[0] != "2400:cb00::/32" {
		t.Errorf("IPv6=%v", loaded.IPv6)
	}
	// 不存在的文件应返回错误（触发回退）
	if _, err := loadCFIPCache(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("读取不存在的缓存文件应返回错误")
	}
}

// fetchCFIPList 应正确解析纯文本 CIDR 列表；非法行/空响应/非 200 均报错
func TestFetchCFIPList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ips-v4":
			w.Write([]byte("1.1.1.0/24\n2.2.2.0/24\n# 注释行应被忽略\n"))
		case "/bad":
			w.Write([]byte("not-a-cidr\n"))
		case "/empty":
			w.Write([]byte("\n\n"))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client := &http.Client{Timeout: 5 * time.Second}

	cidrs, err := fetchCFIPList(client, srv.URL+"/ips-v4")
	if err != nil {
		t.Fatalf("fetchCFIPList 失败: %v", err)
	}
	if len(cidrs) != 2 || cidrs[0] != "1.1.1.0/24" || cidrs[1] != "2.2.2.0/24" {
		t.Errorf("cidrs=%v", cidrs)
	}
	if _, err := fetchCFIPList(client, srv.URL+"/bad"); err == nil {
		t.Error("含非法网段的响应应返回错误")
	}
	if _, err := fetchCFIPList(client, srv.URL+"/empty"); err == nil {
		t.Error("空响应应返回错误")
	}
	if _, err := fetchCFIPList(client, srv.URL+"/404"); err == nil {
		t.Error("非 200 响应应返回错误")
	}
}

// 响应体超过 cfIPMaxResponseSize 时必须失败（LimitReader 截断后内容
// 无法通过 CIDR 校验），防止异常/被入侵上游用超大响应撑爆内存
func TestFetchCFIPListRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 64<<10) // 64 KiB × 32 = 2 MiB，超过 1 MiB 上限
		for i := 0; i < 32; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	if _, err := fetchCFIPList(client, srv.URL); err == nil {
		t.Error("超过大小上限的响应应返回错误")
	}
}

// 内置硬编码兜底网段必须非空且可解析（保证离线场景下限流仍可用）
func TestHardcodedCFIPRanges(t *testing.T) {
	if len(hardcodedCFIPRanges) == 0 {
		t.Fatal("内置硬编码 Cloudflare 网段不应为空")
	}
	// 抽查几个已知网段确保兜底列表有效
	if !cfRanges.contains(net.ParseIP("173.245.48.1")) {
		t.Error("兜底网段应包含 173.245.48.0/20")
	}
	if !cfRanges.contains(net.ParseIP("2400:cb00::1")) {
		t.Error("兜底网段应包含 2400:cb00::/32")
	}
}

// ============================================================
// WebSocket 路径（isWs）透传转发：后端必须收到完整原始路径。
// webServer 对 isWs 路径不做前缀裁剪（V2Ray 按完整路径匹配），
// 自定义 isWs 时若代理裁剪/改写路径，后端不识别 → 连接静默失败
// ============================================================

// startPathRecordingBackend 启动一个记录请求路径的测试后端，
// 收到的路径经 channel 回传（避免跨 goroutine 数据竞争）；
// 返回后端端口号（供 Config 使用）与路径接收 channel
func startPathRecordingBackend(t *testing.T) (Port, <-chan string) {
	t.Helper()
	pathCh := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathCh <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return Port(port), pathCh
}

// recvBackendPath 等待后端收到请求路径，超时即失败（防止转发断链时死锁）
func recvBackendPath(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("后端未在超时时间内收到请求")
		return ""
	}
}

func TestBuildRouterWsPathPassthrough(t *testing.T) {
	cases := []struct {
		name    string
		wsPath  string
		reqPath string
		want    string
	}{
		{"默认路径透传", defaultWsPath, "/ws", "/ws"},
		{"自定义路径透传（不得裁剪/改写）", "/myws", "/myws", "/myws"},
		{"自定义多级路径透传", "/v2ray/ws", "/v2ray/ws", "/v2ray/ws"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			port, pathCh := startPathRecordingBackend(t)
			conf := &Config{
				V2rayPort:   port,
				GetApiPort:  10002,
				PostApiPort: 10003,
				GrpcApiPort: 10004,
				SearxPort:   8080,
				WsPath:      c.wsPath,
				CDNOnly:     boolPtr(false), // 隔离本测试关注的透传行为（CDN 模式默认启用 cf-only）
			}
			handler, err := buildRouter(conf, t.TempDir())
			if err != nil {
				t.Fatalf("buildRouter 失败: %v", err)
			}

			req := httptest.NewRequest(http.MethodGet, "http://example.com"+c.reqPath, nil)
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Connection", "Upgrade")
			handler.ServeHTTP(httptest.NewRecorder(), req)

			if got := recvBackendPath(t, pathCh); got != c.want {
				t.Errorf("后端收到路径 = %q, want %q（isWs 路径必须原样透传）", got, c.want)
			}
		})
	}
}

// API 前缀路由仍须裁剪前缀后转发（/getapi/users → /users），
// 确保 trimPrefix 参数化不影响既有 API 转发行为
func TestBuildRouterAPIPrefixStillTrimmed(t *testing.T) {
	port, pathCh := startPathRecordingBackend(t)
	conf := &Config{
		V2rayPort:   10001,
		GetApiPort:  port,
		PostApiPort: 10003,
		GrpcApiPort: 10004,
		SearxPort:   8080,
		WsPath:      defaultWsPath,
		CDNOnly:     boolPtr(false), // 隔离本测试关注的前缀裁剪行为（CDN 模式默认启用 cf-only）
	}
	handler, err := buildRouter(conf, t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://example.com/getapi/users", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if got := recvBackendPath(t, pathCh); got != "/users" {
		t.Errorf("后端收到路径 = %q, want /users（API 前缀应被裁剪）", got)
	}
}

// buildRouter 全路由分发：/postapi、/sxng 裁剪前缀后转发；
// /grpcapi 分发到 h2c 代理（测试后端为 HTTP/1.1，HTTP/2 前导握手失败返回 502，
// 以此证明请求进入了 gRPC 代理而非静态处理器）；
// WsPath 路径无 Upgrade 头、或仅有 Upgrade 头缺 Connection 头时，
// 均不进 WebSocket 代理而落入静态处理；
// 未匹配路径落入静态处理器（html 目录不存在时 404）
func TestBuildRouterDispatchesAllRoutes(t *testing.T) {
	postPort, postCh := startPathRecordingBackend(t)
	searxPort, searxCh := startPathRecordingBackend(t)
	grpcPort, _ := startPathRecordingBackend(t)

	conf := &Config{
		V2rayPort:   10001,
		GetApiPort:  10002,
		PostApiPort: postPort,
		GrpcApiPort: grpcPort,
		SearxPort:   searxPort,
		WsPath:      "/myws",
		CDNOnly:     boolPtr(false), // 隔离本测试关注的全路由分发行为（CDN 模式默认启用 cf-only）
	}
	handler, err := buildRouter(conf, t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}

	// /postapi：裁剪前缀后转发（显式空 body，避免 nil body 经过 MaxBytesReader）
	handler.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "http://example.com/postapi/v1/data", strings.NewReader("")))
	if got := recvBackendPath(t, postCh); got != "/v1/data" {
		t.Errorf("/postapi 后端收到路径 = %q, want /v1/data（前缀应被裁剪）", got)
	}

	// /sxng：裁剪前缀后转发
	handler.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "http://example.com/sxng/search?q=x", nil))
	if got := recvBackendPath(t, searxCh); got != "/search" {
		t.Errorf("/sxng 后端收到路径 = %q, want /search（前缀应被裁剪）", got)
	}

	// /grpcapi：分发到 gRPC 代理。后端是普通 HTTP/1.1 测试服务器，
	// h2c 的 HTTP/2 前导握手必然失败 → 502（而非静态 404），证明路由命中 gRPC 代理
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec,
		httptest.NewRequest(http.MethodPost, "http://example.com/grpcapi/svc/Method", strings.NewReader("")))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("/grpcapi 应分发到 gRPC 代理（h2c 握手失败返回 502），got %d", rec.Code)
	}

	// WsPath 路径但无 Upgrade 头：不进 WebSocket 代理，落入静态处理（404）
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/myws", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /myws 无 Upgrade 头应落入静态处理返回 404，got %d", rec.Code)
	}

	// 仅有 Upgrade 头、缺 Connection 头：不满足 RFC 6455 升级校验，
	// 同样不进 WebSocket 代理，落入静态处理（404）
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://example.com/myws", nil)
	req.Header.Set("Upgrade", "websocket")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /myws 仅 Upgrade 头无 Connection 头应落入静态处理返回 404，got %d", rec.Code)
	}

	// 未匹配路径落入静态处理（html 目录不存在时 404）
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/unknown", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("未知路径应返回 404，got %d", rec.Code)
	}
}

// ============================================================
// 评审修复项回归测试
// ============================================================

// isWebSocketUpgrade 校验 RFC 6455 升级请求：Upgrade: websocket 与
// Connection 头中的 upgrade token 必须同时存在（Connection 为逗号分隔
// token 列表，大小写不敏感）；缺任一即非升级请求
func TestIsWebSocketUpgrade(t *testing.T) {
	cases := []struct {
		name       string
		upgrade    string
		connection string
		want       bool
	}{
		{"标准升级请求", "websocket", "Upgrade", true},
		{"Connection 为多 token 列表", "websocket", "keep-alive, Upgrade", true},
		{"大小写不敏感", "WebSocket", "upgrade", true},
		{"缺 Connection 头", "websocket", "", false},
		{"Connection 不含 upgrade", "websocket", "keep-alive", false},
		{"缺 Upgrade 头", "", "Upgrade", false},
		{"Upgrade 值非 websocket", "h2c", "Upgrade", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.com/ws", nil)
			if c.upgrade != "" {
				req.Header.Set("Upgrade", c.upgrade)
			}
			if c.connection != "" {
				req.Header.Set("Connection", c.connection)
			}
			if got := isWebSocketUpgrade(req); got != c.want {
				t.Errorf("isWebSocketUpgrade() = %v, want %v", got, c.want)
			}
		})
	}
}

// XFF 最右条目为垃圾值（非合法 IP）时，clientIP 必须回退到对端地址，
// 避免在限流桶中创建垃圾键
func TestClientIFallsBackOnInvalidXFF(t *testing.T) {
	// RemoteAddr 在 Cloudflare 段内（trustXFF 生效），但 XFF 最右条目非法
	r := &http.Request{Header: make(http.Header), RemoteAddr: "173.245.48.1:1234"}
	r.Header.Set("X-Forwarded-For", "1.1.1.1, garbage-value")
	if got := clientIP(r, true); got != "173.245.48.1" {
		t.Errorf("clientIP=%q, want 173.245.48.1（垃圾 XFF 应回退对端地址）", got)
	}
	// XFF 最右条目为空串同样回退
	r2 := &http.Request{Header: make(http.Header), RemoteAddr: "104.16.0.1:1234"}
	r2.Header.Set("X-Forwarded-For", "1.1.1.1,")
	if got := clientIP(r2, true); got != "104.16.0.1" {
		t.Errorf("clientIP=%q, want 104.16.0.1（空 XFF 条目应回退对端地址）", got)
	}
}

// 429 响应必须携带 Retry-After 头
func TestRateLimitedSetsRetryAfter(t *testing.T) {
	l := newIPRateLimiter(1, 1) // 1 req/s，突发 1：第二个请求必被拒
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := rateLimited(l, false, next)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/getapi/x", nil)
	req.RemoteAddr = "9.9.9.9:1234"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("首个请求应放行，got %d", rec.Code)
	}
	handler.ServeHTTP(httptest.NewRecorder(), req)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("超出配额应返回 429，got %d", rec.Code)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Error("429 响应必须携带 Retry-After 头")
	}
}

// 回归：apiRateBurst 处于 (0,1) 区间（如 0.5）时令牌桶初始 tokens < 1，
// 不钳制则首个请求即被拒绝（API 全量 429）。validate() 已在启动期拦截该区间，
// 本测试验证 buildRouter 的防御性钳制：绕过校验直接构造 Config，
// 首个请求应正常放行（200 而非 429）
func TestBuildRouterClampsSubOneBurst(t *testing.T) {
	port, pathCh := startPathRecordingBackend(t)
	conf := &Config{
		V2rayPort:    10001,
		GetApiPort:   port,
		PostApiPort:  10003,
		GrpcApiPort:  10004,
		SearxPort:    8080,
		WsPath:       defaultWsPath,
		ApiRateBurst: 0.5,            // 非法区间，绕过 validate() 直接构造
		CDNOnly:      boolPtr(false), // 隔离本测试关注的钳制行为（CDN 模式默认启用 cf-only）
	}
	handler, err := buildRouter(conf, t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/getapi/users", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("apiRateBurst=0.5 时首个请求应被钳制后放行，got %d（期望 200 而非 429）", rec.Code)
	}
	if got := recvBackendPath(t, pathCh); got != "/users" {
		t.Errorf("后端收到路径 = %q, want /users", got)
	}
}

// 静态目录凭据文件黑名单：已知凭据文件名一律 404，普通文件正常服务
// 且携带基础安全响应头
func TestStaticHandlerBlocksCredentialFiles(t *testing.T) {
	baseDir := t.TempDir()
	htmlDir := filepath.Join(baseDir, "html")
	if err := os.Mkdir(htmlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 放置凭据文件与普通文件（用 about.html 而非 index.html：
	// FileServer 对 index.html 会 301 重定向到 /，不利于直接断言 200）
	for _, name := range []string{"config.json", "v5_conf.json", "server_conf.json", "acme_dns_auth", "about.html"} {
		if err := os.WriteFile(filepath.Join(htmlDir, name), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	conf := &Config{
		V2rayPort:   10001,
		GetApiPort:  10002,
		PostApiPort: 10003,
		GrpcApiPort: 10004,
		SearxPort:   8080,
		CDNOnly:     boolPtr(false), // 隔离本测试关注的凭据文件拦截行为（CDN 模式默认启用 cf-only）
	}
	handler, err := buildRouter(conf, baseDir)
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}

	// 凭据文件（含大小写变体）一律 404
	for _, path := range []string{"/config.json", "/v5_conf.json", "/server_conf.json", "/acme_dns_auth", "/CONFIG.JSON", "/sub/v5_conf.json"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com"+path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s 应返回 404，got %d", path, rec.Code)
		}
	}

	// 普通文件正常服务，且携带安全响应头
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/about.html", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("about.html 应正常服务，got %d", rec.Code)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
}

// CDN 模式热重载保护：证书扫描结果为空时 LoadCerts 保留现有证书
func TestLoadCertsKeepsExistingOnEmptyScan(t *testing.T) {
	certDir := t.TempDir()
	generateSelfSignedCert(t, certDir, "example.com")
	cm := &CertManager{certDir: certDir}
	if err := cm.LoadCerts(); err != nil {
		t.Fatalf("初始加载失败: %v", err)
	}
	cm.mu.RLock()
	before := len(cm.certs)
	cm.mu.RUnlock()
	if before == 0 {
		t.Fatal("初始应加载到 1 张证书")
	}

	// 模拟证书目录被清空后的重载：必须保留现有证书
	emptyDir := t.TempDir()
	cm.certDir = emptyDir
	if err := cm.LoadCerts(); err != nil {
		t.Fatalf("重载失败: %v", err)
	}
	cm.mu.RLock()
	after := len(cm.certs)
	cm.mu.RUnlock()
	if after != before {
		t.Errorf("扫描结果为空时证书数 = %d, want %d（应保留现有证书）", after, before)
	}
}

// ============================================================
// 限流器清扫逻辑
// ============================================================

// sweep 删除超过 10 分钟不活跃的桶，防止内存随历史 IP 数量无限增长；
// 活跃桶不受影响。清扫由后台协程按周期调用，不在请求路径上
func TestRateLimiterSweepStaleBuckets(t *testing.T) {
	l := newIPRateLimiter(1, 2)
	if ok, _ := l.allow("1.1.1.1"); !ok {
		t.Fatal("首个请求应放行")
	}
	if ok, _ := l.allow("2.2.2.2"); !ok {
		t.Fatal("首个请求应放行")
	}

	// 模拟：1.1.1.1 的桶已 10 分钟以上不活跃，2.2.2.2 的桶刚刚活跃过
	now := time.Now()
	s1 := l.shardFor("1.1.1.1")
	s1.mu.Lock()
	s1.buckets["1.1.1.1"].last = now.Add(-11 * time.Minute)
	s1.mu.Unlock()

	l.sweep()

	s1.mu.Lock()
	_, staleGone := s1.buckets["1.1.1.1"]
	s1.mu.Unlock()
	if staleGone {
		t.Error("超过 10 分钟不活跃的过期桶应被清扫")
	}
	s2 := l.shardFor("2.2.2.2")
	s2.mu.Lock()
	_, activeKept := s2.buckets["2.2.2.2"]
	s2.mu.Unlock()
	if !activeKept {
		t.Error("活跃桶应保留")
	}
}

// 桶容量上限：分片满时新 IP 驱逐最久不活跃的桶，桶数不随不同 IP 数量
// 无限增长（内存有界），且新桶正常创建、请求正常放行
func TestRateLimiterShardCapEvictsOldest(t *testing.T) {
	l := newIPRateLimiter(1, 2)
	target := l.shardFor("10.0.0.1")

	// 将目标分片填满至上限，活跃时间依次递增（"10.0.0.1" 最久不活跃）
	target.mu.Lock()
	for i := 0; i < rateLimiterMaxPerShard; i++ {
		target.buckets[fmt.Sprintf("10.%d.%d.1", i/256, i%256)] = &rateBucket{
			tokens: l.burst,
			last:   time.Now().Add(time.Duration(i) * time.Millisecond),
		}
	}
	target.mu.Unlock()

	// 找一个与目标分片同哈希的新 IP
	var dup string
	for i := 0; i < 1<<16; i++ {
		cand := fmt.Sprintf("198.18.%d.%d", i/256, i%256)
		if l.shardFor(cand) == target {
			dup = cand
			break
		}
	}
	if dup == "" {
		t.Fatal("未找到同分片 IP（测试数据问题）")
	}

	if ok, _ := l.allow(dup); !ok {
		t.Fatal("满容量分片中的新 IP 应放行")
	}

	target.mu.Lock()
	defer target.mu.Unlock()
	if len(target.buckets) != rateLimiterMaxPerShard {
		t.Errorf("插入后桶数 = %d, want %d（满时应驱逐而非增长）", len(target.buckets), rateLimiterMaxPerShard)
	}
	if _, ok := target.buckets["10.0.0.1"]; ok {
		t.Error("最久不活跃的桶应被驱逐")
	}
	if _, ok := target.buckets[dup]; !ok {
		t.Error("新桶应已创建")
	}
}

// ============================================================
// 评审修复项：日志清洗 / 请求体上限 / 端口解析 / IPv6 / 优雅停机
// ============================================================

// sanitizeLogField 是安全关键函数：剔除换行/回车/ESC/DEL 等控制字符，
// 防止 %0a/%0d 解码后伪造日志行（日志注入）；正常文本（含中文）原样返回
func TestSanitizeLogField(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"正常路径原样返回", "/getapi/users?id=1", "/getapi/users?id=1"},
		{"空字符串", "", ""},
		{"换行注入剔除", "/fake\ninjected-log-line", "/fakeinjected-log-line"},
		{"回车换行组合剔除", "/path\r\nX-Injected: 1", "/pathX-Injected: 1"},
		{"TAB 剔除", "/pa\tth", "/path"},
		{"ESC 转义序列剔除", "\x1b[31mred\x1b[0m", "[31mred[0m"},
		{"DEL 字符剔除", "/path\x7f", "/path"},
		{"中文与常规符号保留", "/路径/文件.html?a=1&b=2", "/路径/文件.html?a=1&b=2"},
		{"全控制字符剔除", "\n\r\t\x00\x1f\x7f", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sanitizeLogField(c.in); got != c.want {
				t.Errorf("sanitizeLogField(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// withBodyLimit：限额内请求体正常读取放行；超过 10 MiB 上限时读取报错
// （http.MaxBytesReader），防止超大上传滥用带宽/内存
func TestWithBodyLimit(t *testing.T) {
	// 限额内：正常读取并放行
	rec := httptest.NewRecorder()
	handler := withBodyLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Errorf("限额内请求体应可正常读取: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://example.com/getapi/x",
		strings.NewReader(strings.Repeat("a", 1024))))
	if rec.Code != http.StatusOK {
		t.Errorf("限额内请求应放行, got %d", rec.Code)
	}

	// 超限：读取返回错误（ReverseProxy 场景下走 ErrorHandler 返回 502）
	var readErr error
	rec2 := httptest.NewRecorder()
	handler2 := withBodyLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, readErr = io.ReadAll(r.Body)
	}))
	oversize := strings.NewReader(strings.Repeat("a", maxAPIBodySize+1))
	handler2.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "http://example.com/getapi/x", oversize))
	if readErr == nil {
		t.Error("超过 maxAPIBodySize 的请求体应导致读取错误")
	}
}

// Port.UnmarshalJSON 兼容数字/字符串两种写法；null/空串保持零值（由 validate
// 统一报错）；非整数与含空白的字符串报错
func TestPortUnmarshalJSON(t *testing.T) {
	cases := []struct {
		name    string
		data    string
		want    Port
		wantErr bool
	}{
		{"数字写法", `10001`, 10001, false},
		{"字符串写法（历史兼容）", `"10002"`, 10002, false},
		{"null 保持零值", `null`, 0, false},
		{"空字符串保持零值", `""`, 0, false},
		{"非整数报错", `"abc"`, 0, true},
		{"前导空白的字符串报错", `" 10001"`, 0, true},
		{"尾随空白的字符串报错", `"10001 "`, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var p Port
			err := json.Unmarshal([]byte(c.data), &p)
			if (err != nil) != c.wantErr {
				t.Fatalf("Unmarshal err=%v, wantErr=%v", err, c.wantErr)
			}
			if !c.wantErr && p != c.want {
				t.Errorf("p=%d, want %d", p, c.want)
			}
		})
	}
}

// clientIP 的 IPv6 RemoteAddr 处理：CF IPv6 段 + trustXFF 取 XFF 最右条目；
// 非 CF IPv6 忽略 XFF 用对端地址；RemoteAddr 无端口（SplitHostPort 失败）原样返回
func TestClientIPIPv6(t *testing.T) {
	// CF IPv6 段内：取 XFF 最右条目（IPv6 地址）
	r := &http.Request{Header: make(http.Header), RemoteAddr: "[2400:cb00::1]:443"}
	r.Header.Set("X-Forwarded-For", "1.1.1.1, 2001:db8::42")
	if got := clientIP(r, true); got != "2001:db8::42" {
		t.Errorf("clientIP=%q, want 2001:db8::42", got)
	}
	// 非 CF IPv6：忽略 XFF，用对端地址
	r2 := &http.Request{Header: make(http.Header), RemoteAddr: "[2001:db8::1]:443"}
	r2.Header.Set("X-Forwarded-For", "1.1.1.1")
	if got := clientIP(r2, true); got != "2001:db8::1" {
		t.Errorf("clientIP=%q, want 2001:db8::1", got)
	}
	// RemoteAddr 无端口：SplitHostPort 失败，原样返回
	r3 := &http.Request{Header: make(http.Header), RemoteAddr: "2001:db8::1"}
	if got := clientIP(r3, false); got != "2001:db8::1" {
		t.Errorf("clientIP=%q, want 2001:db8::1（原样返回）", got)
	}
}

// gracefulShutdown：停止接受新连接，并主动关闭 tracker 跟踪的 hijacked
// （WebSocket）连接——http.Server.Shutdown 不跟踪这些连接
func TestGracefulShutdown(t *testing.T) {
	startServer := func(t *testing.T) (*http.Server, string) {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})}
		go srv.Serve(l)
		return srv, "http://" + l.Addr().String() + "/"
	}
	srv1, url1 := startServer(t)
	srv2, _ := startServer(t)

	// 停机前应正常服务
	resp, err := http.Get(url1)
	if err != nil {
		t.Fatalf("停机前应可服务: %v", err)
	}
	resp.Body.Close()

	// 模拟被跟踪的 hijacked 连接（net.Pipe 双端，closeAll 后读取应报错）
	c1, c2 := net.Pipe()
	tracker := newConnTracker()
	tracker.track(c1)
	tracker.track(c2)

	gracefulShutdown(srv1, srv2, tracker)

	// 停机后不再接受新连接
	if _, err := http.Get(url1); err == nil {
		t.Error("停机后不应能建立新连接")
	}
	// hijacked 连接已被主动关闭
	buf := make([]byte, 1)
	if _, err := c1.Read(buf); err == nil {
		t.Error("被跟踪的 hijacked 连接应被 closeAll 关闭")
	}
	c2.Close()
	// tracker 已清空，重复 closeAll 返回 0
	if n := tracker.closeAll(); n != 0 {
		t.Errorf("清空后 closeAll 应返回 0, got %d", n)
	}
}

// withHijackTracking：ResponseWriter.Hijack 成功后返回的连接被记入 tracker；
// hijacked 连接 Close 后自动从跟踪集合移除；closeAll 能主动关闭仍存活的连接
func TestHijackTracking(t *testing.T) {
	tracker := newConnTracker()
	hijacked := make(chan net.Conn, 1)
	handler := withHijackTracking(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("包装后的 ResponseWriter 应实现 http.Hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("Hijack 失败: %v", err)
			return
		}
		hijacked <- conn
	}), tracker)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(l)
	defer srv.Close()

	client, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	// 发送最简 HTTP 请求触发 handler 中的 Hijack
	if _, err := client.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")); err != nil {
		t.Fatal(err)
	}

	var hijackedConn net.Conn
	select {
	case hijackedConn = <-hijacked:
	case <-time.After(5 * time.Second):
		t.Fatal("等待 hijack 超时")
	}

	// hijack 成功后连接应被记入 tracker（包装为 trackedHijackedConn）
	tracker.mu.Lock()
	n := len(tracker.conns)
	var tracked *trackedHijackedConn
	for c := range tracker.conns {
		tracked, _ = c.(*trackedHijackedConn)
	}
	tracker.mu.Unlock()
	if n != 1 || tracked == nil {
		t.Fatalf("hijack 后 tracker 应记录 1 个 trackedHijackedConn, got %d (tracked=%v)", n, tracked)
	}
	// Hijack 返回的连接即 tracker 中记录的包装连接
	if wrapper, ok := hijackedConn.(*trackedHijackedConn); !ok || wrapper != tracked {
		t.Error("Hijack 返回的连接应是 tracker 中记录的 trackedHijackedConn")
	}

	// Close 后应自动从跟踪集合移除（untrack）
	if err := hijackedConn.Close(); err != nil {
		t.Fatalf("关闭 hijacked 连接失败: %v", err)
	}
	tracker.mu.Lock()
	n = len(tracker.conns)
	tracker.mu.Unlock()
	if n != 0 {
		t.Errorf("hijacked 连接 Close 后应从 tracker 移除, got %d", n)
	}

	// 仍存活的 hijacked 连接应能被 closeAll 主动关闭
	client2, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client2.Close()
	if _, err := client2.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case hijackedConn = <-hijacked:
	case <-time.After(5 * time.Second):
		t.Fatal("等待第二次 hijack 超时")
	}
	if n := tracker.closeAll(); n != 1 {
		t.Fatalf("closeAll 应关闭 1 个连接, got %d", n)
	}
	// closeAll 后客户端侧读取应报错（连接已被服务端主动关闭）
	buf := make([]byte, 1)
	if _, err := client2.Read(buf); err == nil {
		t.Error("closeAll 后 hijacked 连接应被关闭")
	}
}

// gracefulShutdown 等待在途请求处理完毕后才返回（优雅排空），
// 不会 abrupt 断开正在处理中的请求
func TestGracefulShutdownWaitsInFlight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan int, 1)

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release // 模拟慢请求：handler 阻塞直到测试放行
		w.WriteHeader(http.StatusOK)
	})}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)

	go func() {
		resp, err := http.Get("http://" + l.Addr().String() + "/")
		if err != nil {
			done <- -1
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()

	<-started // handler 已阻塞在 release，请求处于在途状态

	go gracefulShutdown(srv, &http.Server{}, newConnTracker())

	// Shutdown 正在等待在途请求：release 之前请求不应完成
	select {
	case code := <-done:
		t.Fatalf("在途请求不应在 release 前完成, got %d", code)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("在途请求应在 release 后正常完成, got %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gracefulShutdown 未等待在途请求完成（超时）")
	}
}

// ============================================================
// 评审修复项：静态目录列表禁用 / validate 补充校验
// ============================================================

// 静态目录列表禁用（noDirListFS）：目录请求一律 404（无 301 尾斜杠重定向、
// 不自动服务 index.html），普通文件正常服务
func TestStaticHandlerDisablesDirListing(t *testing.T) {
	baseDir := t.TempDir()
	htmlDir := filepath.Join(baseDir, "html")
	if err := os.MkdirAll(filepath.Join(htmlDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 子目录内放 index.html：目录列表禁用后不应被自动服务
	if err := os.WriteFile(filepath.Join(htmlDir, "sub", "index.html"), []byte("listing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(htmlDir, "about.html"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	conf := &Config{
		V2rayPort:   10001,
		GetApiPort:  10002,
		PostApiPort: 10003,
		GrpcApiPort: 10004,
		SearxPort:   8080,
		CDNOnly:     boolPtr(false), // 隔离本测试关注的目录列表禁用行为（CDN 模式默认启用 cf-only）
	}
	handler, err := buildRouter(conf, baseDir)
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}

	// 目录请求（根路径、无尾斜杠、带尾斜杠）一律 404，且不产生重定向
	for _, path := range []string{"/", "/sub", "/sub/"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com"+path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s 目录请求应返回 404, got %d", path, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("%s 目录请求不应产生重定向, Location=%q", path, loc)
		}
	}

	// 普通文件正常服务
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/about.html", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("普通文件应正常服务, got %d", rec.Code)
	}
}

// servers 白名单域名格式校验：非法域名（空格/协议头/通配符/连字符位置/
// 缺点/空项等）启动期 fail-fast；合法域名（含大写、多级子域名）放行
func TestLoadConfigServerDomainFormat(t *testing.T) {
	const ports = `"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 8080`

	failCases := []struct {
		name string
		conf string
	}{
		{"域名含空格", `{` + ports + `,"isServers": true,"servers": ["exa mple.com"]}`},
		{"域名含协议头", `{` + ports + `,"isServers": true,"servers": ["https://example.com"]}`},
		{"通配符域名", `{` + ports + `,"isServers": true,"servers": ["*.example.com"]}`},
		{"标签以连字符开头", `{` + ports + `,"isServers": true,"servers": ["-bad.com"]}`},
		{"标签以连字符结尾", `{` + ports + `,"isServers": true,"servers": ["bad-.com"]}`},
		{"空标签（连续点）", `{` + ports + `,"isServers": true,"servers": ["a..com"]}`},
		{"无点（非 FQDN）", `{` + ports + `,"isServers": true,"servers": ["localhost"]}`},
		{"空字符串条目", `{` + ports + `,"isServers": true,"servers": [""]}`},
		{"域名含引号", `{` + ports + `,"isServers": true,"servers": ["exa\"ple.com"]}`},
	}
	for _, c := range failCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err == nil {
				t.Errorf("非法域名配置应返回错误: %s", c.conf)
			}
		})
	}

	okCases := []struct {
		name string
		conf string
	}{
		{"常规域名", `{` + ports + `,"isServers": true,"servers": ["example.com"],"isWs": "/ws"}`},
		{"多级子域名", `{` + ports + `,"isServers": true,"servers": ["www.example.com"],"isWs": "/ws"}`},
		{"连字符标签", `{` + ports + `,"isServers": true,"servers": ["a-b.example.co.uk"],"isWs": "/ws"}`},
		{"大写域名（大小写不敏感比较）", `{` + ports + `,"isServers": true,"servers": ["EXAMPLE.COM"],"isWs": "/ws"}`},
	}
	for _, c := range okCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err != nil {
				t.Errorf("合法域名配置不应返回错误: %v", err)
			}
		})
	}
}

// isWs 与 API 路由前缀冲突：WebSocket 匹配先于 API 路由（精确匹配），
// isWs 配成 API 前缀或其子路径会遮蔽该 API 路由，启动期 fail-fast；
// 相似前缀（/getapifoo）不命中 matchPrefix 规则，不算冲突
func TestLoadConfigWsPathAPIConflict(t *testing.T) {
	const ports = `"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 8080`

	failCases := []struct {
		name string
		conf string
	}{
		{"isWs=/getapi 遮蔽 GetAPI 路由", `{` + ports + `,"isWs": "/getapi"}`},
		{"isWs=/postapi 遮蔽 PostAPI 路由", `{` + ports + `,"isWs": "/postapi"}`},
		{"isWs=/grpcapi 遮蔽 gRPC 路由", `{` + ports + `,"isWs": "/grpcapi"}`},
		{"isWs=/sxng 遮蔽 SearXNG 路由", `{` + ports + `,"isWs": "/sxng"}`},
		{"isWs=/getapi/x 遮蔽 GetAPI 子路径", `{` + ports + `,"isWs": "/getapi/x"}`},
	}
	for _, c := range failCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err == nil {
				t.Errorf("isWs 与 API 前缀冲突应返回错误: %s", c.conf)
			}
		})
	}

	okCases := []struct {
		name string
		conf string
	}{
		{"默认路径不冲突", `{` + ports + `,"isWs": "/ws"}`},
		{"相似前缀不冲突（/getapifoo）", `{` + ports + `,"isWs": "/getapifoo"}`},
		{"自定义路径不冲突", `{` + ports + `,"isWs": "/myws"}`},
		{"空路径不启用不冲突", `{` + ports + `,"isWs": ""}`},
	}
	for _, c := range okCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err != nil {
				t.Errorf("合法配置不应返回错误: %v", err)
			}
		})
	}
}

// AcmeEmail 可选项：留空合法；非空时做基础格式校验
// （恰好一个 @、两侧非空、不含空白），非法格式启动期 fail-fast
func TestLoadConfigAcmeEmail(t *testing.T) {
	const ports = `"v2rayPort": 10001, "getApiPort": 10002, "postApiPort": 10003, "grpcApiPort": 10004, "searxPort": 8080`

	failCases := []struct {
		name string
		conf string
	}{
		{"无 @ 符号", `{` + ports + `,"acmeEmail": "not-an-email"}`},
		{"多个 @ 符号", `{` + ports + `,"acmeEmail": "a@b@c.com"}`},
		{"@ 开头", `{` + ports + `,"acmeEmail": "@example.com"}`},
		{"@ 结尾", `{` + ports + `,"acmeEmail": "admin@"}`},
		{"含空格", `{` + ports + `,"acmeEmail": "ad min@example.com"}`},
	}
	for _, c := range failCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err == nil {
				t.Errorf("非法 acmeEmail 应返回错误: %s", c.conf)
			}
		})
	}

	okCases := []struct {
		name string
		conf string
	}{
		{"留空（缺省）", `{` + ports + `}`},
		{"显式空串", `{` + ports + `,"acmeEmail": ""}`},
		{"常规邮箱", `{` + ports + `,"acmeEmail": "admin@example.com"}`},
	}
	for _, c := range okCases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadConfig(writeConf(t, c.conf)); err != nil {
				t.Errorf("合法配置不应返回错误: %v", err)
			}
		})
	}
}

// HSTS 响应头：直连模式（UseAutoCert=true）追加 max-age + includeSubDomains
// （子域名均走 TLS 已经确认）；CDN 模式不设置（由 Cloudflare 兜底，不重复）
func TestHSTSHeader(t *testing.T) {
	port, _ := startPathRecordingBackend(t)
	baseConf := func(useAutoCert bool) *Config {
		return &Config{
			V2rayPort:   port,
			GetApiPort:  10002,
			PostApiPort: 10003,
			GrpcApiPort: 10004,
			SearxPort:   8080,
			UseAutoCert: useAutoCert,
			CDNOnly:     boolPtr(false), // 隔离本测试关注的 HSTS 行为（CDN 模式默认启用 cf-only）
		}
	}

	// 直连模式：任意响应（含静态 404）均携带完整 HSTS 头
	handler, err := buildRouter(baseConf(true), t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/unknown", nil))
	if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=31536000; includeSubDomains" {
		t.Errorf("直连模式 HSTS = %q, want \"max-age=31536000; includeSubDomains\"", got)
	}

	// CDN 模式：不设置 HSTS（Cloudflare 兜底）
	handler2, err := buildRouter(baseConf(false), t.TempDir())
	if err != nil {
		t.Fatalf("buildRouter 失败: %v", err)
	}
	rec2 := httptest.NewRecorder()
	handler2.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "http://example.com/unknown", nil))
	if got := rec2.Header().Get("Strict-Transport-Security"); got != "" {
		t.Errorf("CDN 模式不应设置 HSTS, got %q", got)
	}
}
