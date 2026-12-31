package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ============================================================
// IP 级令牌桶限流（纯标准库实现，避免引入 golang.org/x/time 依赖）
// 用于 /getapi、/postapi、/grpcapi、/sxng 等 API 路径的粗粒度防滥用；
// 后端 API 自身的鉴权仍不可替代此层
//
// 并发与内存设计：
//   - 分片锁：桶表按 IP 哈希拆分为 rateLimiterShards 个分片，每分片独立
//     mutex + map，请求只锁所属分片，避免单一全局锁在高并发下成为竞争点；
//   - 清扫移出请求路径：由后台协程按 rateSweepInterval 定期清扫过期桶，
//     请求路径只做分片加锁 + 令牌桶计算，不再在锁内遍历全量桶表；
//   - 桶容量上限：每分片桶数封顶 rateLimiterMaxPerShard，满时驱逐最久不活跃
//     的桶，防止大量不同源 IP（含伪造 XFF 场景）使内存无限增长
// ============================================================

const (
	rateLimiterShards      = 32               // 分片数：高并发下将单锁竞争摊薄到 1/32
	rateLimiterMaxPerShard = 4096             // 每分片桶数上限：总桶数封顶 ≈ 32×4096，内存有界
	rateSweepInterval      = 5 * time.Minute  // 后台清扫周期
	rateBucketStale        = 10 * time.Minute // 桶不活跃超过该时长视为过期，可被清扫
)

type rateBucket struct {
	tokens float64
	last   time.Time
}

// rateShard 是桶表的一个分片：独立锁 + map。请求按 IP 哈希路由到分片，
// 不同分片的请求互不阻塞
type rateShard struct {
	mu      sync.Mutex
	buckets map[string]*rateBucket
}

type ipRateLimiter struct {
	shards [rateLimiterShards]rateShard
	rps    float64 // 每秒补充令牌数
	burst  float64 // 桶容量（突发上限）
}

func newIPRateLimiter(rps, burst float64) *ipRateLimiter {
	l := &ipRateLimiter{rps: rps, burst: burst}
	for i := range l.shards {
		l.shards[i].buckets = make(map[string]*rateBucket)
	}
	// 后台清扫协程：定期清扫过期桶，不在请求路径上。与 startCFIPAutoUpdate
	// 一致，协程随进程生命周期存活，无需单独停止（进程退出时一并回收）
	go func() {
		ticker := time.NewTicker(rateSweepInterval)
		defer ticker.Stop()
		for range ticker.C {
			l.sweep()
		}
	}()
	return l
}

// shardFor 按 FNV-1a 哈希将 IP 路由到所属分片。内联实现避免引入
// hash/fnv 包及每次调用的分配
func (l *ipRateLimiter) shardFor(ip string) *rateShard {
	var h uint32 = 2166136261
	for i := 0; i < len(ip); i++ {
		h ^= uint32(ip[i])
		h *= 16777619
	}
	return &l.shards[h%rateLimiterShards]
}

// sweep 删除不活跃超过 rateBucketStale 的桶，由后台协程定期调用。
// 逐分片独立加锁遍历：单个分片的清扫不阻塞其他分片的请求，
// 也不会像旧实现那样在请求路径上持全局锁遍历全量桶表
func (l *ipRateLimiter) sweep() {
	cutoff := time.Now().Add(-rateBucketStale)
	for i := range l.shards {
		s := &l.shards[i]
		s.mu.Lock()
		for k, b := range s.buckets {
			if b.last.Before(cutoff) {
				delete(s.buckets, k)
			}
		}
		s.mu.Unlock()
	}
}

// evictOldest 驱逐分片内 last 最久远的桶（分片满时由 allow 调用）。
// 分片大小受 rateLimiterMaxPerShard 封顶，扫描代价有界；驱逐最久不活跃桶
// 意味着大量不同 IP 攻击时优先淘汰的是攻击者早已沉默的桶，活跃用户基本不受影响
func evictOldest(s *rateShard) {
	var oldestKey string
	var oldest time.Time
	first := true
	for k, b := range s.buckets {
		if first || b.last.Before(oldest) {
			oldestKey, oldest, first = k, b.last, false
		}
	}
	if !first {
		delete(s.buckets, oldestKey)
	}
}

// ============================================================
// Cloudflare IP 段管理：内置硬编码兜底 + 本地缓存 + 每月远程自动拉取
// 权威来源：https://www.cloudflare.com/ips/（IPv4: /ips-v4，IPv6: /ips-v6）
// 回退链：远程拉取成功 → 使用远程结果并落盘缓存；
//         远程失败 → 启动时已加载的本地缓存；
//         缓存也无效 → 内置硬编码兜底网段
// ============================================================

const (
	cfIPV4URL           = "https://www.cloudflare.com/ips-v4"
	cfIPV6URL           = "https://www.cloudflare.com/ips-v6"
	cfIPCacheFileName   = "cloudflare_ips.json"
	cfIPRefreshInterval = 30 * 24 * time.Hour // 每 1 个月自动拉取更新一次
	// cfIPMaxResponseSize 为单次拉取的响应体大小上限（1 MiB）：
	// 官方 ips-v4/ips-v6 页面仅数百字节，此上限防止上游被入侵/异常时
	// 返回超大响应撑爆内存（io.ReadAll 本身无大小限制）
	cfIPMaxResponseSize = 1 << 20
)

// hardcodedCFIPRanges 是内置兜底网段（cloudflare.com/ips 的快照）。
// 仅当远程拉取与本地缓存均不可用时使用，保证离线/受限网络下仍能正确限流。
// 注意：Cloudflare 会不定期调整网段，此列表仅作兜底，实际以远程拉取为准
var hardcodedCFIPRanges = mustParseCFIPCIDRs([]string{
	// IPv4
	"173.245.48.0/20",
	"103.21.244.0/22",
	"103.22.200.0/22",
	"103.31.4.0/22",
	"141.101.64.0/18",
	"108.162.192.0/18",
	"190.93.240.0/20",
	"188.114.96.0/20",
	"197.234.240.0/22",
	"198.41.128.0/17",
	"162.158.0.0/15",
	"104.16.0.0/13",
	"104.24.0.0/14",
	"172.64.0.0/13",
	"131.0.72.0/22",
	// IPv6
	"2400:cb00::/32",
	"2606:4700::/32",
	"2803:f800::/32",
	"2405:b500::/32",
	"2405:8100::/32",
	"2a06:98c0::/29",
	"2c0f:f248::/32",
})

// cfRangeStore 线程安全地持有当前生效的 Cloudflare IP 网段。
// 请求处理（isCloudflareIP/clientIP）并发读取，后台拉取协程并发写入，
// 故用 RWMutex 保护；更新时整体替换切片，读侧无锁竞争
type cfRangeStore struct {
	mu        sync.RWMutex
	ranges    []*net.IPNet
	source    string    // 当前网段来源：hardcoded / cache / remote
	fetchedAt time.Time // 当前网段的抓取时间（hardcoded 为零值）
}

// cfRanges 全局生效的 Cloudflare IP 网段存储，初始为内置硬编码兜底
var cfRanges = &cfRangeStore{ranges: hardcodedCFIPRanges, source: "hardcoded"}

// contains 判断 IP 是否命中当前生效的任一 Cloudflare 网段
func (s *cfRangeStore) contains(ip net.IP) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, network := range s.ranges {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// update 整体替换当前网段（由后台拉取协程调用）
func (s *cfRangeStore) update(ranges []*net.IPNet, source string, fetchedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ranges = ranges
	s.source = source
	s.fetchedAt = fetchedAt
}

// mustParseCFIPCIDRs 解析静态内置网段列表；内置列表非法属于开发期错误，直接 panic
func mustParseCFIPCIDRs(cidrs []string) []*net.IPNet {
	ranges := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(fmt.Sprintf("内置 Cloudflare IP 网段非法: %s", cidr))
		}
		ranges = append(ranges, network)
	}
	return ranges
}

// parseCFIPCIDRs 解析远程/缓存网段列表；任一非法即返回错误（调用方沿用旧网段）
func parseCFIPCIDRs(cidrs []string) ([]*net.IPNet, error) {
	ranges := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, fmt.Errorf("非法网段 %q", cidr)
		}
		ranges = append(ranges, network)
	}
	return ranges, nil
}

// cfIPCache 是本地缓存文件的结构：记录抓取时间与 IPv4/IPv6 网段列表
type cfIPCache struct {
	FetchedAt time.Time `json:"fetchedAt"`
	IPv4      []string  `json:"ipv4"`
	IPv6      []string  `json:"ipv6"`
}

// loadCFIPCache 读取并解析本地缓存文件；文件不存在或内容无效返回错误
func loadCFIPCache(path string) (*cfIPCache, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cache cfIPCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, err
	}
	if cache.FetchedAt.IsZero() || (len(cache.IPv4) == 0 && len(cache.IPv6) == 0) {
		return nil, fmt.Errorf("缓存内容无效")
	}
	return &cache, nil
}

// saveCFIPCache 将网段列表写入本地缓存文件
func saveCFIPCache(path string, cache *cfIPCache) error {
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// fetchCFIPList 从指定 URL 拉取网段列表（每行一个 CIDR），逐行校验合法性；
// 空响应或含非法行均视为失败，调用方沿用旧网段
func fetchCFIPList(client *http.Client, url string) ([]string, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// LimitReader 兜底响应体大小：上游可信也不能排除被入侵/异常时
	// 返回超大响应，io.ReadAll 无上限会撑爆内存
	body, err := io.ReadAll(io.LimitReader(resp.Body, cfIPMaxResponseSize))
	if err != nil {
		return nil, err
	}
	var cidrs []string
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if _, _, err := net.ParseCIDR(line); err != nil {
			return nil, fmt.Errorf("响应含非法网段 %q", line)
		}
		cidrs = append(cidrs, line)
	}
	if len(cidrs) == 0 {
		return nil, fmt.Errorf("响应为空")
	}
	return cidrs, nil
}

// refreshCFIPs 执行一次远程拉取：成功则整体替换生效网段并落盘缓存，
// 失败则记录告警并沿用当前网段（硬编码/缓存/上一次成功结果）
func refreshCFIPs(client *http.Client, cachePath string) {
	ipv4, err4 := fetchCFIPList(client, cfIPV4URL)
	ipv6, err6 := fetchCFIPList(client, cfIPV6URL)
	if err4 != nil || err6 != nil {
		appLog.WriteWarnLog(fmt.Sprintf("远程拉取 Cloudflare IP 段失败，沿用当前网段: ipv4=%v ipv6=%v", err4, err6))
		return
	}
	ranges, err := parseCFIPCIDRs(append(ipv4, ipv6...))
	if err != nil {
		appLog.WriteWarnLog(fmt.Sprintf("解析远程 Cloudflare IP 段失败，沿用当前网段: %v", err))
		return
	}
	now := time.Now()
	cfRanges.update(ranges, "remote", now)
	if err := saveCFIPCache(cachePath, &cfIPCache{FetchedAt: now, IPv4: ipv4, IPv6: ipv6}); err != nil {
		appLog.WriteWarnLog(fmt.Sprintf("写入 Cloudflare IP 段缓存失败: %v", err))
	}
	appLog.WriteInfoLog(fmt.Sprintf("已远程更新 Cloudflare IP 段: 共 %d 条（ipv4=%d ipv6=%d）", len(ranges), len(ipv4), len(ipv6)))
}

// startCFIPAutoUpdate 启动 Cloudflare IP 段自动更新（后台协程，不阻塞启动）：
// 1) 启动时加载本地缓存，有则立即生效；2) 缓存缺失或过期（>30 天）时立即拉取一次，
// 此后每 30 天定期拉取。任何一步失败都自动回退，保证限流始终可用
func startCFIPAutoUpdate(baseDir string) {
	cachePath := filepath.Join(baseDir, cfIPCacheFileName)
	client := &http.Client{Timeout: 15 * time.Second}

	// 启动时加载本地缓存：避免启动后短暂使用过旧的硬编码兜底网段
	if cache, err := loadCFIPCache(cachePath); err == nil {
		if ranges, perr := parseCFIPCIDRs(append(cache.IPv4, cache.IPv6...)); perr == nil {
			cfRanges.update(ranges, "cache", cache.FetchedAt)
			appLog.WriteInfoLog(fmt.Sprintf("已加载 Cloudflare IP 段本地缓存: %d 条（抓取于 %s）", len(ranges), cache.FetchedAt.Format(time.RFC3339)))
		}
	} else if !os.IsNotExist(err) {
		appLog.WriteWarnLog(fmt.Sprintf("读取 Cloudflare IP 段缓存失败，暂用内置网段: %v", err))
	}

	go func() {
		// 缓存缺失或过期（>30 天）则启动后立即拉取一次；否则等待下一个周期
		needFetch := true
		if cache, err := loadCFIPCache(cachePath); err == nil {
			if time.Since(cache.FetchedAt) < cfIPRefreshInterval {
				needFetch = false
			}
		}
		if needFetch {
			refreshCFIPs(client, cachePath)
		}
		ticker := time.NewTicker(cfIPRefreshInterval)
		defer ticker.Stop()
		for range ticker.C {
			refreshCFIPs(client, cachePath)
		}
	}()
}

// isCloudflareIP 判断 RemoteAddr 是否属于当前生效的 Cloudflare IP 段。
// 用于区分"流量确实经过 Cloudflare 代理"与"源站被直连"：
// 只有前者才应信任 X-Forwarded-For 头
func isCloudflareIP(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return cfRanges.contains(ip)
}

// clientIP 提取客户端 IP：
// trustXFF=true（CDN 模式）且 RemoteAddr 属于 Cloudflare 官方 IP 段时，
// 取 X-Forwarded-For 最右条目——Cloudflare 会把其看到的真实客户端 IP 追加到
// XFF 末尾，最右条目即真实客户端；而攻击者伪造的 XFF 值会被挤到左侧，不影响取值。
// 其余情况（trustXFF=false，或 RemoteAddr 非 Cloudflare 即源站被直连）一律只用
// 对端地址，防止伪造 XFF 绕过每 IP 限流
func clientIP(r *http.Request, trustXFF bool) string {
	if trustXFF && isCloudflareIP(r.RemoteAddr) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			// 校验最右条目为合法 IP 才采用：Cloudflare 追加的条目必为 IP，
			// 垃圾值（空串/非 IP 文本）回退到对端地址，避免在限流桶中创建垃圾键
			if candidate := strings.TrimSpace(parts[len(parts)-1]); candidate != "" && net.ParseIP(candidate) != nil {
				return candidate
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// allow 判断该 IP 是否还有剩余配额（令牌桶：按时间补充令牌，取走一个）。
// 第二个返回值为被拒绝时建议的 Retry-After 时长（距下一个令牌可用的时间，
// 下限 1 秒，上限 60 秒防止异常值）；允许时该值无意义。
// 只锁 IP 所属的单个分片；过期桶清扫由后台协程负责，不占用请求路径
func (l *ipRateLimiter) allow(ip string) (bool, time.Duration) {
	now := time.Now()
	s := l.shardFor(ip)
	s.mu.Lock()
	defer s.mu.Unlock()

	b, ok := s.buckets[ip]
	if !ok {
		// 桶容量上限：分片满时先驱逐最久不活跃的桶，内存有界
		if len(s.buckets) >= rateLimiterMaxPerShard {
			evictOldest(s)
		}
		b = &rateBucket{tokens: l.burst, last: now}
		s.buckets[ip] = b
	}
	// 仅在时间正向流逝时补充令牌：NTP 回拨时 now.Sub(b.last) 为负，
	// 直接累加会扣减令牌，导致正常客户端被误拒（429）
	if d := now.Sub(b.last); d > 0 {
		b.tokens += d.Seconds() * l.rps
	}
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	if b.tokens < 1 {
		// 距下一个令牌可用的时间 = 缺口 / 补充速率；
		// 夹到 [1s, 60s] 区间，避免 rps 极小或时钟异常产生离谱的 Retry-After
		retry := time.Duration((1 - b.tokens) / l.rps * float64(time.Second))
		if retry < time.Second {
			retry = time.Second
		}
		if retry > 60*time.Second {
			retry = 60 * time.Second
		}
		return false, retry
	}
	b.tokens--
	return true, 0
}

// rateLimited 包装 handler：超出每 IP 配额时记录审计日志并返回 429，
// 附带 Retry-After 头告知客户端建议的重试等待时间
func rateLimited(l *ipRateLimiter, trustXFF bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r, trustXFF)
		if ok, retry := l.allow(ip); !ok {
			// ip 可能来自伪造的 XFF、path 为解码后值，落盘前均清洗控制字符防日志注入
			appLog.WriteWarnLog(fmt.Sprintf("触发限流，拒绝请求: ip=%s path=%s", sanitizeLogField(ip), sanitizeLogField(r.URL.Path)))
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
			http.Error(w, "429 Too Many Requests", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}
