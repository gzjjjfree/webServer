// Package main — webServer：个人服务器反向代理网关（80/443 → 本地后端服务）。
//
// 文件划分：
//   - main.go       程序入口、全局日志写入器、优雅停机、hijacked 连接跟踪、日志清洗辅助函数
//   - config.go     配置加载/校验（Port、Config、validate、loadConfig）
//   - router.go     路由匹配与反向代理构建（matchPrefix、newProxy、buildRouter）
//   - tls.go        TLS 证书管理（CertManager、ACME、80/443 Server 构建）
//   - ratelimit.go  IP 级令牌桶限流与 Cloudflare IP 段管理
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gzjjjfree/loggz"
)

// appLog 全局日志写入器：loggz v1.0.9 起 API 改为实例化（旧版包级函数
// WriteXxxLog / Setloglevel / Close 已全部移除）。目录传空串使用默认
// "logmsg"（与旧版 subDir 一致，相对进程工作目录）；默认配置与旧版默认值
// 相同（Level=Trace、MaxSize=5MB、MaxEntries=10000、MaxAge=7 天、
// MaxAgeSize=20MB），无需 SetConfig。写入为同步模型（单锁串行、每条一次
// write 系统调用），无缓冲队列，进程异常退出不会丢已写日志
var appLog = loggz.New("")

func main() {
	// 0. 命令行参数：通过 -conf 指定配置文件路径；
	// certs / autocerts / html 均相对配置文件所在目录解析，不再强依赖进程工作目录
	confPath := flag.String("conf", "server_conf.json", "JSON 配置文件路径")
	flag.Parse()

	// 退出时关闭日志文件句柄（v1.0.9 为同步写入、无缓冲队列，
	// os.Exit 路径跳过 defer 也不会丢日志，此处仅做资源清理）
	defer appLog.Close()

	// 1. 读取配置（fail-fast：失败立即以非零码退出，便于 systemd 感知并重启）
	conf, err := loadConfig(*confPath)
	if err != nil {
		appLog.WriteErrLog(fmt.Sprintf("服务器初始化失败: %v", err))
		os.Exit(1)
	}
	baseDir := filepath.Dir(*confPath)

	// 1.5 启动 Cloudflare IP 段自动更新（后台协程，不阻塞启动）：
	// 加载本地缓存 + 每月远程拉取，失败自动回退硬编码兜底网段
	startCFIPAutoUpdate(baseDir)

	// 2. 构建路由处理器（后端端口非法时 fail-fast，避免延迟到运行时才晦涩失败）
	handler, err := buildRouter(conf, baseDir)
	if err != nil {
		appLog.WriteErrLog(fmt.Sprintf("路由构建失败: %v", err))
		os.Exit(1)
	}

	// 2.5 hijacked 连接跟踪：net/http 的 ResponseWriter.Hijack() 走 server
	// 内部连接包装（HTTPS 场景还经 *tls.Conn.Hijack 返回底层裸连接），不会
	// 经过 listener 层包装 net.Conn 的 Hijack 方法，故无法在 listener 层记录
	// WebSocket 连接。此处改为在 ResponseWriter 层拦截：Hijack 成功时将返回
	// 的连接记入 tracker，连接 Close 时自动从跟踪集合移除，停机时即可主动
	// 关闭仍存活的 WS 长连接
	tracker := newConnTracker()
	handler = withHijackTracking(handler, tracker)

	// 3. 初始化 Let's Encrypt 自动证书管理器
	acmeManager := newACMEManager(conf, baseDir)

	// 4. 构建 80 / 443 两个 HTTP Server（先构建，便于后续优雅停机时调用 Shutdown）
	httpServer := newHTTPServer(conf, acmeManager)
	httpsServer, certManager, err := newHTTPSServer(conf, acmeManager, handler, baseDir)
	if err != nil {
		appLog.WriteErrLog(fmt.Sprintf("HTTPS 服务器初始化失败: %v", err))
		os.Exit(1)
	}

	// 5. 启动监听；启动错误通过 channel 回传 main，
	// 避免"只监听 80、没有 443"的半死状态（systemd 误认为服务正常而不重启）。
	// hijacked（WebSocket）连接不在 http.Server.Shutdown 的跟踪范围内，
	// 由 withHijackTracking 在 ResponseWriter 层记录，停机时主动关闭
	errCh := make(chan error, 2)
	httpL, httpErr := net.Listen("tcp", httpServer.Addr)
	httpsL, httpsErr := net.Listen("tcp", httpsServer.Addr)
	if httpErr != nil {
		errCh <- httpErr
	} else {
		go func() { errCh <- httpServer.Serve(httpL) }()
	}
	if httpsErr != nil {
		errCh <- httpsErr
	} else {
		go func() { errCh <- httpsServer.ServeTLS(httpsL, "", "") }()
	}
	// 监听 goroutine 已启动后再记录，避免"日志先于实际监听"的时序误导
	appLog.WriteInfoLog("服务器正在启动，监听 80 / 443 端口...")

	// 6. 等待退出信号（Ctrl+C / SIGTERM）或监听失败；
	// SIGHUP 单独监听：触发本地证书热重载（CertManager 内部有锁保护，
	// 与 TLS 握手的并发读取安全），不进入停机流程。
	// 直连模式下证书由 Let's Encrypt 自动续签，SIGHUP 重载仅影响 CDN 模式本地证书
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	defer signal.Stop(hupCh)

loop:
	for {
		select {
		case <-ctx.Done():
			appLog.WriteInfoLog("收到退出信号，开始优雅停机...")
			gracefulShutdown(httpServer, httpsServer, tracker)
			break loop
		case <-hupCh:
			appLog.WriteInfoLog("收到 SIGHUP，重新加载本地证书...")
			if err := certManager.LoadCerts(); err != nil {
				appLog.WriteErrLog(fmt.Sprintf("证书热重载失败（沿用现有证书）: %v", err))
			} else {
				appLog.WriteInfoLog("证书热重载完成")
			}
			continue loop
		case err := <-errCh:
			if err != nil && err != http.ErrServerClosed {
				// fail-fast：任一端口监听失败，关闭另一个 server 并以非零码退出，交由 systemd 拉起
				appLog.WriteErrLog(fmt.Sprintf("端口监听失败，进程退出: %v", err))
				gracefulShutdown(httpServer, httpsServer, tracker)
				os.Exit(1)
			}
			break loop
		}
	}

	appLog.WriteInfoLog("优雅停机完成，进程退出")
}

// gracefulShutdown 优雅停机两个 server：停止接受新连接，等待在途请求处理完毕。
// 每个 server 使用独立的 10 秒超时 context 并行执行（避免一个端口耗尽时限后，
// 另一个 server 的 Shutdown 拿到已过期 ctx 直接报错）；Shutdown 返回后主动关闭
// hijacked 连接（V2Ray WebSocket 长连接）——http.Server.Shutdown 不跟踪这些连接，
// 不主动关闭则 WS 连接会随进程退出被 abrupt 断开
func gracefulShutdown(httpServer, httpsServer *http.Server, tracker *connTracker) {
	var wg sync.WaitGroup
	shutdownServer := func(name string, srv *http.Server) {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			appLog.WriteErrLog(fmt.Sprintf("%s优雅停机异常: %v", name, err))
		}
	}
	wg.Add(2)
	go shutdownServer("80端口", httpServer)
	go shutdownServer("443端口", httpsServer)
	wg.Wait()

	if n := tracker.closeAll(); n > 0 {
		appLog.WriteInfoLog(fmt.Sprintf("已关闭 %d 个 hijacked 连接（WebSocket 长连接）", n))
	}
}

// connTracker 跟踪被 hijack 的连接（WebSocket 长连接）：http.Server.Shutdown
// 只管理其自身跟踪的连接，hijacked 连接不在其列；由 ResponseWriter.Hijack
// 拦截层（withHijackTracking）写入，优雅停机时主动 Close，避免 WS 连接随
// 进程退出被 abrupt 断开
type connTracker struct {
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func newConnTracker() *connTracker {
	return &connTracker{conns: make(map[net.Conn]struct{})}
}

func (t *connTracker) track(c net.Conn) {
	t.mu.Lock()
	t.conns[c] = struct{}{}
	t.mu.Unlock()
}

// untrack 将连接移出跟踪集合：hijacked 连接被 Close 时回调（见
// trackedHijackedConn.Close），避免 WS 连接不断建立/断开导致集合无限增长
func (t *connTracker) untrack(c net.Conn) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

// closeAll 关闭所有 hijacked 连接并清空集合，返回关闭数量。
// 注意：先在锁内快照并清空集合，再到锁外 Close——hijacked 连接包装的
// Close 会回调 untrack 加锁，锁内直接 Close 会死锁
func (t *connTracker) closeAll() int {
	t.mu.Lock()
	conns := make([]net.Conn, 0, len(t.conns))
	for c := range t.conns {
		conns = append(conns, c)
	}
	t.conns = make(map[net.Conn]struct{})
	t.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
	return len(conns)
}

// withHijackTracking 包装 handler：拦截 ResponseWriter.Hijack()，hijack
// 成功时将返回的连接记入 tracker，优雅停机时由 tracker.closeAll 主动关闭。
//
// 为什么必须在 ResponseWriter 层拦截：net/http 的 ResponseWriter.Hijack()
// 走 server 内部连接包装（HTTPS 场景还经 *tls.Conn.Hijack 直接返回底层
// 裸连接），不会调用 listener 层包装 net.Conn 上的 Hijack 方法，listener
// 层包装无法记录 WebSocket 连接
func withHijackTracking(next http.Handler, tracker *connTracker) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&hijackTrackingWriter{ResponseWriter: w, tracker: tracker}, r)
	})
}

// hijackTrackingWriter 包装 http.ResponseWriter 并实现 http.Hijacker：
// Hijack 成功时将返回的连接用 trackedHijackedConn 包装后记入 tracker。
// Unwrap 暴露底层 ResponseWriter，使 http.ResponseController（Flush/
// SetReadDeadline 等）仍能探测到底层 writer 上的可选接口——ReverseProxy
// 的流式刷新与 withReadDeadline 均依赖此机制
type hijackTrackingWriter struct {
	http.ResponseWriter
	tracker *connTracker
}

func (w *hijackTrackingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("底层 ResponseWriter 不支持 Hijack")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	tracked := &trackedHijackedConn{Conn: conn, tracker: w.tracker}
	w.tracker.track(tracked)
	return tracked, rw, nil
}

// Flush 转发到底层 Flusher（ReverseProxy FlushInterval=-1 的流式场景依赖；
// 底层未实现 Flusher 时为空操作）
func (w *hijackTrackingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 暴露底层 ResponseWriter，供 http.ResponseController 解包
func (w *hijackTrackingWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// trackedHijackedConn 包装被 hijack 的连接：Close 时先从 tracker 移除
// 自身再关闭底层连接，避免跟踪集合持有已关闭连接的引用无限增长
type trackedHijackedConn struct {
	net.Conn
	tracker *connTracker
}

func (c *trackedHijackedConn) Close() error {
	c.tracker.untrack(c)
	return c.Conn.Close()
}

// sanitizeLogField 清洗用户可控字段（URL 路径、Host、SNI、XFF 等）后再落盘日志：
// 剔除换行/回车及其他控制字符，防止 %0a/%0d 解码后伪造日志行（日志注入），
// 同时避免 ESC 等转义序列污染日志文件。无控制字符时原样返回，零分配
func sanitizeLogField(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return b.String()
}
