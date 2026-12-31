package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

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

// defaultWsPath 为默认的 WebSocket（V2Ray）转发路径。
// webServer 对 isWs 路径做透传转发（不裁剪前缀），后端 V2Ray 按完整路径匹配，
// 因此 v5-result 的 v5_conf.json 中 wsSettings.path 以及客户端 config.json 中的
// wsSettings.path 必须与该值保持一致；自定义 isWs 时三处需同步修改，
// 否则后端不识别请求路径，WebSocket 连接会静默失败（无报错日志）
const defaultWsPath = "/ws"

// Config 对应 JSON 配置文件结构。
// 注意：JSON 键名（isWs / isServers 等）为历史遗留命名，保持不变以兼容
// 已部署的 server_conf.json；Go 字段名已按真实语义重命名
type Config struct {
	V2rayPort   Port `json:"v2rayPort"`
	GetApiPort  Port `json:"getApiPort"`
	PostApiPort Port `json:"postApiPort"`
	GrpcApiPort Port `json:"grpcApiPort"`
	SearxPort   Port `json:"searxPort"`
	// WsPath 为 WebSocket（V2Ray）转发路径，默认 defaultWsPath（"/ws"）；
	// 空字符串表示不启用该路由。自定义时必须同步修改 v5_conf.json 与
	// 客户端 config.json 的 wsSettings.path（代理透传该路径，不裁剪）
	// JSON 键名 isWs 为历史遗留命名（并非布尔含义），保持不变以兼容旧配置
	WsPath string `json:"isWs"`
	// UseAutoCert 表示是否启用"直连 + Let's Encrypt 自动证书"模式：
	// true 时仅放行 servers 白名单域名并走 ACME，非白名单域名拒绝 TLS 握手；
	// false 为 CDN 模式，使用本地 certs 目录证书按 SNI 匹配。
	// JSON 键名 isServers 为历史遗留命名，保持不变以兼容旧配置
	UseAutoCert bool `json:"isServers"`
	// Servers 为域名白名单（直连模式）：精确匹配 + 子域名匹配，
	// 填 gzbao.uk 即自动覆盖 www.gzbao.uk 等子域名（与 ECH.works 的
	// ALLOWED_DOMAINS 语义一致）；evil-gzbao.uk 等相似前缀域名不会误放行
	Servers []string `json:"servers"`
	// CDNOnly 仅在 CDN 模式（isServers=false）下生效：强制 80/443 只接受
	// 来自 Cloudflare 官方 IP 段的连接（校验 r.RemoteAddr，复用 isCloudflareIP），
	// 非 CF 来源返回 403。代码层兜底 README 前置条件"防火墙仅放行 CF IP 段"：
	// 即使防火墙配置遗漏，攻击者也无法直连源站绕过 CDN（伪造 Host 触发 301
	// 开放重定向、伪造 XFF 绕过限流、直接访问后端 API）。
	// 用 *bool 区分"缺省"与"显式 false"：缺省时 CDN 模式默认启用（安全默认，
	// 见 cdnOnlyEnabled），直连模式默认关闭；直连模式下显式配置 true 属矛盾
	// 配置，validate() 启动期拒绝；显式 false 可退出 CDN 模式的 CF-only 校验
	// （行为与旧版一致，不推荐）
	CDNOnly *bool `json:"cdnOnly"`
	// AcmeEmail 为 Let's Encrypt 账户邮箱（证书到期/续签异常通知），可为空
	AcmeEmail string `json:"acmeEmail"`
	// ApiRateLimit / ApiRateBurst 为 API 路径的每 IP 令牌桶限流参数：
	// 每秒补充的令牌数（请求速率）与桶容量（突发上限）；<=0 时使用默认值 20/40。
	// apiRateBurst 处于 (0,1) 区间时由 validate() 启动期拒绝：
	// 桶初始令牌 < 1 会导致每个请求都被拒绝（API 全量 429）
	ApiRateLimit float64 `json:"apiRateLimit"`
	ApiRateBurst float64 `json:"apiRateBurst"`
}

// cdnOnlyEnabled 返回当前配置是否启用"仅 Cloudflare 可访问"校验：
//   - 直连模式（UseAutoCert=true）：恒为 false。源站本就面向公网开放
//     （Let's Encrypt HTTP-01 校验也要求 80 端口可被任意来源访问），开启会
//     拒绝所有合法客户端；validate() 已在启动期拒绝显式 true 的矛盾配置，
//     此处为防御性保留（绕过 validate() 直接构造 Config 的测试路径）
//   - CDN 模式：显式 true/false 优先；键缺省（nil）时默认 true（安全默认）：
//     CDN 模式下所有合法流量都应经 Cloudflare 接入，若关闭且源站可被绕过
//     CDN 直接访问，攻击者可伪造 Host 触发 301 开放重定向（见 newHTTPServer）、
//     伪造 XFF 绕过限流、直接访问后端 API
func (c *Config) cdnOnlyEnabled() bool {
	if c.UseAutoCert {
		return false
	}
	if c.CDNOnly != nil {
		return *c.CDNOnly
	}
	return true
}

// validDomainFormat 校验域名是否为合法 FQDN（与 deploy.sh 的 validate_domain
// 规则一致）：每个标签为 1-63 位字母数字/连字符（不能以连字符开头/结尾），
// 至少两个标签（必须含点），总长不超过 253。非法域名写入 servers 白名单后，
// 直连模式下所有 TLS 握手被拒、服务静默不可用，故启动期 fail-fast；
// 同时防止引号等特殊字符造成配置语义混乱
func validDomainFormat(domain string) bool {
	if len(domain) == 0 || len(domain) > 253 {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

// validate 校验配置合法性（启动期 fail-fast）：所有后端端口必须在 1-65535 范围内
// 且互不重复；直连模式白名单非空且域名格式合法；WsPath 格式合法且不与 API
// 路由前缀冲突；cdnOnly 仅 CDN 模式可开启；acmeEmail 非空时做基础格式校验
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
	// 端口重复检查：两个后端服务配同一端口几乎必然是配置笔误（如复制粘贴忘改），
	// 两条反向代理会指向同一后端造成路由语义混乱，启动期直接 fail-fast
	seen := make(map[Port]string, len(ports))
	for _, p := range ports {
		if name, dup := seen[p.port]; dup {
			return fmt.Errorf("配置项 %s 与 %s 端口重复: %d", p.name, name, p.port)
		}
		seen[p.port] = p.name
	}
	// 80/443 为本进程自身监听端口：后端配成 80/443 会与自身监听冲突
	// （两个进程抢同一端口，后启动者失败；即便错开也会形成
	// "代理→自身 80 端口 301 重定向→再代理"的环路），启动期直接拒绝
	for _, p := range ports {
		if p.port == 80 || p.port == 443 {
			return fmt.Errorf("配置项 %s 端口 [%d] 与 webServer 自身监听端口(80/443)冲突", p.name, p.port)
		}
	}
	// 直连模式（isServers=true）下，白名单为空会导致 GetCertificate 拒绝一切域名握手，
	// 服务能启动但完全不可用且无告警，故启动期直接 fail-fast
	if c.UseAutoCert && len(c.Servers) == 0 {
		return fmt.Errorf("直连模式(isServers=true)必须配置至少一个 servers 域名")
	}
	// cdnOnly 仅在 CDN 模式（isServers=false）下有意义：直连模式的源站本就
	// 面向公网开放（Let's Encrypt HTTP-01 校验也要求 80 端口可被任意来源访问），
	// 若同时开启 cdnOnly，所有合法客户端（非 CF 来源）都会被 403 拒绝，
	// 属矛盾配置，启动期直接 fail-fast。缺省（nil）时 CDN 模式默认启用、
	// 直连模式默认关闭（见 cdnOnlyEnabled），不触发此校验
	if c.CDNOnly != nil && *c.CDNOnly && c.UseAutoCert {
		return fmt.Errorf("配置项 cdnOnly 仅在 CDN 模式(isServers=false)下生效，不能与直连模式(isServers=true)同时开启")
	}
	// WsPath 为空表示不启用该路由；非空时必须是以 / 开头、不以 / 结尾的合法路径，
	// 否则路由匹配（path == conf.WsPath）与代理转发行为不可预期
	if c.WsPath != "" && (!strings.HasPrefix(c.WsPath, "/") || strings.HasSuffix(c.WsPath, "/")) {
		return fmt.Errorf("isWs 路径 [%s] 非法：必须以 / 开头且不以 / 结尾", c.WsPath)
	}
	// isWs 与 API 路由前缀冲突校验：路由表中 WebSocket 匹配先于 API 路由
	// （精确匹配 path == WsPath），若 isWs 配成 /getapi 或其子路径（如
	// /getapi/x），会遮蔽对应 API 路由，且 WS 升级校验失败时请求落入静态
	// 处理返回 404，API 完全不可用且难以排查，启动期直接 fail-fast
	if c.WsPath != "" {
		for _, p := range apiRoutePrefixes {
			if matchPrefix(c.WsPath, p) {
				return fmt.Errorf("isWs 路径 [%s] 与 API 路由前缀 [%s] 冲突：WebSocket 匹配优先，会遮蔽该 API 路由", c.WsPath, p)
			}
		}
	}
	// Servers 白名单域名格式校验：非法域名（含空格/引号/协议头/通配符等）
	// 在直连模式下导致所有 TLS 握手被拒、服务静默不可用，启动期 fail-fast
	for i, domain := range c.Servers {
		if !validDomainFormat(domain) {
			return fmt.Errorf("servers[%d] 域名 [%s] 格式非法：应为点分隔的字母数字/连字符标签（如 example.com），不能含空格/协议头/通配符", i, domain)
		}
	}
	// AcmeEmail 为可选项；非空时做基础格式校验（恰好一个 @、两侧非空、
	// 不含空白字符），防止手误导致 ACME 账户注册静默失败
	if c.AcmeEmail != "" {
		if strings.Count(c.AcmeEmail, "@") != 1 ||
			strings.HasPrefix(c.AcmeEmail, "@") || strings.HasSuffix(c.AcmeEmail, "@") ||
			strings.ContainsAny(c.AcmeEmail, " \t\r\n") {
			return fmt.Errorf("配置项 acmeEmail [%s] 格式非法：应为有效邮箱地址（如 admin@example.com），留空表示不设置", c.AcmeEmail)
		}
	}
	// apiRateBurst 处于 (0,1) 区间：令牌桶初始 tokens < 1，首个请求即被拒绝，
	// 四条 API 路由全量 429 且无启动期告警，排查困难，故启动期直接 fail-fast。
	// <=0 为合法值（表示使用默认值），由 buildRouter 回退处理
	if c.ApiRateBurst > 0 && c.ApiRateBurst < 1 {
		return fmt.Errorf("配置项 apiRateBurst [%g] 非法：必须 >= 1 或 <= 0（使用默认值），(0,1) 区间会导致 API 请求被全量限流", c.ApiRateBurst)
	}
	return nil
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
