// Package proxy 实现采集代理：与服务器建立 WebSocket 长连接，领取
// 采集任务，调用 fetcher 执行，持久化结果并上传资产，最后回报结果并
// 等待确认。断线不丢在途结果：任务执行与连接无关，未确认结果持久化
// 在 StateDir，重连后优先重发。
package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/esp32-rss-display/backend/internal/fetcher"
	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/config"
)

// 连接与任务进度的固定节奏。
const progressInterval = 20 * time.Second

const (
	readTimeout        = 90 * time.Second // 读期限：任何消息或 pong 都会重置
	writeTimeout       = 10 * time.Second // 单次写期限
	pingInterval       = 30 * time.Second // 主动心跳间隔
	handshakeTimeout   = 10 * time.Second // WebSocket 握手超时
	reconnectBase      = 1 * time.Second  // 重连初始退避
	reconnectMax       = 60 * time.Second // 重连最大退避
	defaultConcurrency = 4                // 未配置并发时的默认任务并发数
	defaultMaxCacheMB  = 128              // 未配置时的缓存容量上限（与配置默认一致）
	pendingMaxAge      = 24 * time.Hour   // 未确认结果的保留时长
	cleanupPeriod      = 10 * time.Minute // 过期清理执行周期
)

// Run 是代理入口：校验配置、打开持久缓存，然后循环维持与服务器的
// WebSocket 会话，直到全局上下文结束。认证失败等可恢复错误按带抖动
// 的指数退避重连，不丢本地缓存。
func Run(ctx context.Context, cfg *config.ProxyConfig) error {
	if cfg == nil {
		return errors.New("代理配置为空")
	}
	if strings.TrimSpace(cfg.ID) == "" {
		return errors.New("代理 ID 不能为空")
	}
	token := cfg.Token
	if strings.TrimSpace(token) == "" {
		return errors.New("proxy.token 未设置或为空，拒绝空令牌启动")
	}

	wsURL, err := wsEndpoint(cfg.ServerURL)
	if err != nil {
		return fmt.Errorf("服务器地址无效: %w", err)
	}

	concurrency := cfg.Concurrency
	if concurrency <= 0 {
		concurrency = defaultConcurrency
	}
	maxCacheMB := cfg.MaxCacheMB
	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxCacheMB
	}

	cache, err := OpenCache(cfg.StateDir, maxCacheMB)
	if err != nil {
		return fmt.Errorf("初始化缓存失败: %w", err)
	}

	client := newControlClient()
	holder := &connHolder{}
	sem := make(chan struct{}, concurrency)
	running := newTaskTable()
	defer running.wg.Wait()
	baseURL := strings.TrimRight(cfg.ServerURL, "/")

	// 周期清理超龄未确认结果，回收容量。
	go func() {
		ticker := time.NewTicker(cleanupPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cache.CleanupExpired(pendingMaxAge)
			}
		}
	}()

	// 重连带抖动指数退避；会话健康运行过一段时间则重置退避。
	backoff := reconnectBase
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := time.Now()
		err := runSession(ctx, wsURL, token, baseURL, cfg.ID, concurrency, holder, sem, running, cache, client)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("[proxy] 会话结束: %v，%.1fs 后重连", err, backoff.Seconds())
		if time.Since(started) > pingInterval {
			// 连接曾健康运行，连续快速失败的退避序列重新从头计
			backoff = reconnectBase
		}
		if !sleepWithJitter(ctx, backoff) {
			return ctx.Err()
		}
		backoff = min(backoff*2, reconnectMax)
	}
}

// runSession 完成一次完整的连接生命周期：拨号、握手、读循环、心跳。
// 返回值总是本次会话失败原因；在途任务不受影响，其结果已或将被缓存。
func runSession(ctx context.Context, wsURL, token, baseURL, proxyID string, concurrency int,
	holder *connHolder, sem chan struct{}, running *taskTable, cache *Cache, client *http.Client) error {

	conn, resp, err := dialWithCancel(ctx, wsURL, token)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			// 认证失败：保留缓存，仅记录日志并按退避重连
			log.Printf("[proxy] 认证失败 (401)，保留本地缓存待重试")
		}
		return err
	}
	defer conn.Close()
	conn.SetReadLimit(protocol.MaxMessageBytes)

	// 控制帧处理：pong 与任何入站消息都重置读期限。
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		return nil
	})
	conn.SetPingHandler(func(payload string) error {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		return conn.WriteControl(websocket.PongMessage, []byte(payload),
			time.Now().Add(writeTimeout))
	})

	sessionCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()

	// 握手首发 hello，服务器以 welcome 应答。
	holder.set(conn)
	hello := protocol.Message{
		Version:      protocol.Version,
		Type:         "hello",
		ProxyID:      proxyID,
		Capacity:     concurrency,
		Capabilities: fetcher.Kinds(),
	}
	if err := holder.send(&hello); err != nil {
		return fmt.Errorf("发送 hello 失败: %w", err)
	}

	readErr := make(chan error, 1)
	readerDone := make(chan struct{})
	defer func() { conn.Close(); <-readerDone }()
	welcomed := make(chan struct{})
	var welcomeOnce sync.Once

	// 读循环：单 goroutine 独占读，消息串行分发。
	go func() {
		defer close(readerDone)
		for {
			conn.SetReadDeadline(time.Now().Add(readTimeout))
			_, data, err := conn.ReadMessage()
			if err != nil {
				readErr <- err
				return
			}
			var msg protocol.Message
			if len(data) > protocol.MaxMessageBytes || json.Unmarshal(data, &msg) != nil {
				log.Printf("[proxy] 忽略无效消息 (%d bytes)", len(data))
				continue
			}
			switch msg.Type {
			case "welcome":
				welcomeOnce.Do(func() { close(welcomed) })
			case "task":
				dispatchTask(ctx, msg.Task, holder, sem, running, cache, client, token, baseURL)
			case "ack":
				handleAck(msg.Ack, cache)
			case "cancel":
				running.cancel(msg.TaskID)
			case "progress":
				// 服务器到代理方向无进度语义，忽略
			default:
				log.Printf("[proxy] 忽略未知消息类型 %q", msg.Type)
			}
		}
	}()

	// 心跳：定期主动 ping，写失败即关闭连接触发重连。
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil,
					time.Now().Add(writeTimeout)); err != nil {
					conn.Close()
					return
				}
			}
		}
	}()

	select {
	case <-welcomed:
	case err := <-readErr:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}

	// 重连后优先重发待确认结果，再进入静默等待新任务。
	// 单一补报循环在连接保持期间也重试，覆盖上传失败和非终止 ACK。
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			flushPending(sessionCtx, holder, cache, client, token, baseURL)
			select {
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	defer func() { cancelSession(); conn.Close(); <-flushDone }()
	select {
	case err := <-readErr:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// dialWithCancel 拨号建立 WebSocket 连接。gorilla 的 DialContext 在
// 等待握手响应期间不响应 ctx 取消（只受 Deadline 约束），这里用独立
// goroutine 兜底：全局 ctx 结束时立即返回，残留连接由握手超时回收。
func dialWithCancel(ctx context.Context, wsURL, token string) (*websocket.Conn, *http.Response, error) {
	type dialOutcome struct {
		conn *websocket.Conn
		resp *http.Response
		err  error
	}
	dialer := websocket.Dialer{HandshakeTimeout: handshakeTimeout}
	outcomeCh := make(chan dialOutcome, 1)
	go func() {
		conn, resp, err := dialer.DialContext(ctx, wsURL,
			http.Header{"Authorization": []string{"Bearer " + token}})
		outcomeCh <- dialOutcome{conn, resp, err}
	}()
	select {
	case out := <-outcomeCh:
		return out.conn, out.resp, out.err
	case <-ctx.Done():
		go func() {
			// 握手超时（10s）后拨号必然返回，届时关闭残留连接
			out := <-outcomeCh
			if out.conn != nil {
				out.conn.Close()
			}
		}()
		return nil, nil, ctx.Err()
	}
}

// handleAck 处理服务器确认：Accepted 或 Terminal 清理缓存；
// 拒收时保留缓存并记录，等待下次重连重发。
func handleAck(ack *protocol.Ack, cache *Cache) {
	if ack == nil || ack.ResultID == "" {
		log.Printf("[proxy] 收到缺少 ResultID 的 ack，忽略")
		return
	}
	switch {
	case ack.Accepted:
		cache.Remove(ack.ResultID)
	case ack.Terminal:
		log.Printf("[proxy] 结果 %s 被服务器终止: %s", ack.ResultID, ack.Error)
		cache.Remove(ack.ResultID)
	default:
		log.Printf("[proxy] 结果 %s 被拒收: %s，保留缓存待重发", ack.ResultID, ack.Error)
	}
}

// wsEndpoint 把服务器基础地址转换为 WebSocket 端点：
// http->ws、https->wss，拼接固定路径 /openapi/v1/proxy/ws。
func wsEndpoint(serverURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("不支持的协议 %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("缺少主机名")
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/openapi/v1/proxy/ws"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// sanitizeTokenID 把任务/结果 ID 限制为文件名安全字符，缓存以
// resultID 命名落盘文件，服务器下发的 ID 不可信。
func sanitizeTokenID(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 96 {
		out = out[:96]
	}
	return out
}

// newResultID 生成稳定的结果 ID：任务 ID 加随机后缀，重试期间不变。
func newResultID(taskID string) string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		// 随机数不可得时退化为时间戳，仍保证单任务内唯一
		return fmt.Sprintf("%s-%d", sanitizeTokenID(taskID), time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s", sanitizeTokenID(taskID), hex.EncodeToString(buf))
}

// sleepWithJitter 带抖动的退避睡眠：实际等待在 [d/2, d) 内均匀分布，
// 避免断网恢复后所有代理同一瞬间集中重连。返回 false 表示上下文结束。
func sleepWithJitter(ctx context.Context, d time.Duration) bool {
	buf := make([]byte, 8)
	share := int64(d / 2)
	if _, err := rand.Read(buf); err == nil {
		share += int64(binaryToUint(buf) % uint64(d/2+1))
	}
	timer := time.NewTimer(time.Duration(share))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// binaryToUint 把 8 字节随机数转为 uint64。
func binaryToUint(b []byte) uint64 {
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v
}
