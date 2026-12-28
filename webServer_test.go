package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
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
// 限流器基础行为
// ============================================================

func TestIPRateLimiterAllow(t *testing.T) {
	l := newIPRateLimiter(1, 2) // 1 req/s，突发 2
	if !l.allow("1.2.3.4") || !l.allow("1.2.3.4") {
		t.Fatal("突发容量内的请求应放行")
	}
	if l.allow("1.2.3.4") {
		t.Error("超出突发容量应拒绝")
	}
	// 不同 IP 配额独立
	if !l.allow("5.6.7.8") {
		t.Error("其他 IP 应有独立配额")
	}
}

// 确保 clientIP 在 trustXFF=false 时忽略 XFF 头（防伪造绕过限流）
func TestClientIPIgnoresXFFWhenUntrusted(t *testing.T) {
	r := &http.Request{Header: make(http.Header), RemoteAddr: "9.9.9.9:1234"}
	r.Header.Set("X-Forwarded-For", "1.1.1.1")
	if got := clientIP(r, false); got != "9.9.9.9" {
		t.Errorf("clientIP=%q, want 9.9.9.9", got)
	}
	if got := clientIP(r, true); got != "1.1.1.1" {
		t.Errorf("clientIP(trustXFF)=%q, want 1.1.1.1", got)
	}
}
