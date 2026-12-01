// 任务执行编排：领取任务 → fetcher 执行 → 持久化 → 上传资产 → 回报
// 结果 → 等待 ack。包含连接持有器、任务取消表、进度上报与重连补报。
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/esp32-rss-display/backend/internal/fetcher"
	"github.com/esp32-rss-display/backend/internal/protocol"
)

// connHolder 串行化当前连接的写操作。gorilla 要求单写者，
// 任务回报、进度、心跳、握手都必须经由它发送。
type connHolder struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (h *connHolder) set(conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conn = conn
}

// send 以 JSON 写入一条消息；未连接或写入失败返回错误，
// 调用方依赖持久缓存兜底，不会因发送失败丢结果。
func (h *connHolder) send(msg *protocol.Message) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn == nil {
		return errors.New("代理尚未建立连接")
	}
	h.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return h.conn.WriteJSON(msg)
}

// taskTable 记录在途任务的取消函数，支持服务器下发 cancel。
type taskTable struct {
	mu    sync.Mutex
	wg    sync.WaitGroup
	tasks map[string]context.CancelFunc
}

func newTaskTable() *taskTable {
	return &taskTable{tasks: map[string]context.CancelFunc{}}
}

func (t *taskTable) add(taskID string, cancel context.CancelFunc) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.wg.Add(1)
	t.tasks[taskID] = cancel
}

func (t *taskTable) remove(taskID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.tasks, taskID)
	t.wg.Done()
}

func (t *taskTable) cancel(taskID string) {
	t.mu.Lock()
	cancel, ok := t.tasks[taskID]
	t.mu.Unlock()
	if ok {
		log.Printf("[proxy] 收到服务器取消指令，终止任务 %s", taskID)
		cancel()
	}
}

// dispatchTask 异步执行一个任务：并发受信号量约束（服务器按全部分配
// 任务数限制容量，正常情况下信号量不会阻塞过久），执行上下文绑定
// 全局 ctx 与任务 Deadline，与连接生命周期解耦。
func dispatchTask(ctx context.Context, task *protocol.Task, holder *connHolder,
	sem chan struct{}, running *taskTable, cache *Cache, client *http.Client, token, baseURL string) {

	if task == nil || task.ID == "" {
		log.Printf("[proxy] 收到缺少 ID 的任务，忽略")
		return
	}

	taskCtx, cancel := context.WithCancel(ctx)
	if !task.Deadline.IsZero() {
		cancel()
		taskCtx, cancel = context.WithDeadline(ctx, task.Deadline)
	}
	running.add(task.ID, cancel)
	go func() {
		defer running.remove(task.ID)
		defer cancel()
		executeTask(taskCtx, task, holder, sem, cache, client, token, baseURL)
	}()
}

// executeTask 执行单个任务的完整链路。
func executeTask(taskCtx context.Context, task *protocol.Task, holder *connHolder,
	sem chan struct{}, cache *Cache, client *http.Client, token, baseURL string) {

	// 同一任务已有待上报结果（如断线重发）：跳过重复抓取，直接补报。
	if rec := cache.GetByTask(task.ID); rec != nil {
		log.Printf("[proxy] 任务 %s 已有待上报结果，跳过重复抓取", task.ID)
		resendRecord(taskCtx, holder, cache, client, token, baseURL, rec.Result.ID)
		return
	}

	acquired := false
	select {
	case sem <- struct{}{}:
		acquired = true
		defer func() { <-sem }()
	case <-taskCtx.Done():
		// 拿不到并发额度就超时：仍回报错误结果，让服务器收尾该任务
	}

	// 进度上报：每 20 秒一次；服务器固定 5 分钟硬截止，90 秒无进度判过期。
	done := make(chan struct{})
	defer close(done)
	if acquired {
		_ = holder.send(&protocol.Message{Version: protocol.Version, Type: "progress", TaskID: task.ID, Lease: task.Lease})
		go progressLoop(taskCtx, done, holder, task.ID, task.Lease, progressInterval)
	}

	result, images, err := fetcher.Fetch(taskCtx, task)
	if err != nil {
		result = &protocol.Result{
			TaskID: task.ID,
			Lease:  task.Lease,
			Error:  err.Error(),
		}
	}
	if result.ID == "" {
		result.ID = newResultID(task.ID)
	}

	// 先持久化（含本地 JPEG），再上传资产、替换标识、回报结果。
	// 任何一步失败都留下缓存，重连或补报流程会继续推进。
	ensureResultFits(result)
	used := map[string]bool{}
	for _, i := range result.Items {
		if i.Asset != "" {
			used[i.Asset] = true
		}
	}
	for _, i := range result.Images {
		used[i.Asset] = true
	}
	for hash := range images {
		if !used[hash] {
			delete(images, hash)
		}
	}
	rec, err := cache.Add(result, images)
	if err != nil && len(images) > 0 {
		// 图片超出持久缓存预算时保留新闻文本，交由服务器封面兜底。
		for i := range result.Items {
			if result.Items[i].Asset != "" {
				result.Items[i].Asset = ""
				result.ImageFailures++
			}
		}
		result.ImageFailures += len(result.Images)
		result.Images = nil
		rec, err = cache.Add(result, nil)
	}
	if err != nil {
		log.Printf("[proxy] 结果 %s 持久化失败: %v", result.ID, err)
		failure := &protocol.Result{ID: result.ID, TaskID: task.ID, Lease: task.Lease, Error: "代理结果持久化失败，请检查缓存目录与容量"}
		_ = holder.send(&protocol.Message{Version: protocol.Version, Type: "result", Result: failure})
		return
	}

	if err := uploadRecord(taskCtx, cache, client, token, baseURL, task, rec); err != nil {
		var uerr *uploadError
		if errors.As(err, &uerr) && uerr.Terminal {
			// 服务器已终止任务（409/410）：清理缓存，不再回报
			log.Printf("[proxy] 任务 %s 已被服务器终止，丢弃缓存: %v", task.ID, err)
			cache.Remove(rec.Result.ID)
			return
		}
		// 认证失败或网络问题：结果保留在缓存，等重连后补报
		log.Printf("[proxy] 任务 %s 资产上传未完成，结果保留待补报: %v", task.ID, err)
		return
	}

	cache.ReplaceAssets(rec.Result.ID)
	if err := cache.Publish(rec.Result.ID); err != nil {
		log.Printf("[proxy] 结果 %s 落盘失败（仅影响重发一致性）: %v", rec.Result.ID, err)
	}
	sendResult(taskCtx, holder, cache, client, token, baseURL, rec.Result.ID)
}

// resultEnvelopeHeadroom 是结果消息留给信封与元数据的安全余量。
const resultEnvelopeHeadroom = 1024

// truncRunes 按字符截断字符串，供结果瘦身使用。
func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// ensureResultFits 保证结果消息（含信封）不超过 WebSocket 读限。
// 先截断超长标题，仍超限时丢弃预览、再按半数丢弃条目并清空条件请求
// 头（丢条目等同截断，服务器会重新补抓）。
func ensureResultFits(res *protocol.Result) *protocol.Result {
	res.Error = truncRunes(res.Error, 2000)
	if len(res.ETag) > 2048 || len(res.LastModified) > 2048 {
		res.ETag, res.LastModified = "", ""
	}
	limit := protocol.MaxMessageBytes - resultEnvelopeHeadroom
	fits := func() bool {
		raw, err := json.Marshal(res)
		return err == nil && len(raw) <= limit
	}
	for attempt := 0; attempt < 5 && !fits(); attempt++ {
		switch attempt {
		case 0:
			for i := range res.Items {
				res.Items[i].Title = truncRunes(res.Items[i].Title, 256)
			}
		case 1:
			res.Preview = nil
		case 2:
			for i := range res.Items {
				res.Items[i].Title = truncRunes(res.Items[i].Title, 64)
			}
		case 3:
			if len(res.Items) > 1 {
				res.Items = res.Items[:len(res.Items)/2+1]
				// 条目被丢弃等同截断，条件请求头必须清空以免漏项
				res.ETag, res.LastModified = "", ""
			}
		default:
			res.Items = nil
			res.ETag, res.LastModified = "", ""
		}
	}
	return res
}

// sendResult 通过当前连接发送结果快照；WS 发送失败时尝试 HTTP 兜底。
func sendResult(ctx context.Context, holder *connHolder, cache *Cache,
	client *http.Client, token, baseURL string, resultID string) {

	snap := cache.SnapshotResult(resultID)
	if snap == nil {
		return
	}
	ensureResultFits(snap)
	err := holder.send(&protocol.Message{Version: protocol.Version, Type: "result", Result: snap})
	if err == nil {
		return
	}
	// 发送失败不丢结果：先试 HTTP 兜底，不行则保留缓存待重连补报
	log.Printf("[proxy] 结果 %s WS 发送失败，尝试 HTTP 兜底: %v", resultID, err)
	ack, ferr := postResultFallback(ctx, client, baseURL, token, snap)
	if ferr != nil {
		var uerr *uploadError
		if errors.As(ferr, &uerr) && uerr.Terminal {
			log.Printf("[proxy] 结果 %s 兜底上报被终止，清理缓存: %v", resultID, ferr)
			cache.Remove(resultID)
			return
		}
		log.Printf("[proxy] 结果 %s 兜底上报失败，保留缓存待重连补报: %v", resultID, ferr)
		return
	}
	if ack.Accepted || ack.Terminal {
		cache.Remove(resultID)
	}
}

// uploadRecord 把记录中所有未上传的本地资产上传为远端资产并记录映射。
func uploadRecord(ctx context.Context, cache *Cache, client *http.Client,
	token, baseURL string, task *protocol.Task, rec *Record) error {

	for _, hash := range cache.PendingUploads(rec.Result.ID) {
		data, err := os.ReadFile(cache.AssetPath(hash))
		if err != nil {
			return fmt.Errorf("读取资产 %s 失败: %w", hash, err)
		}
		remote, err := uploadAsset(ctx, client, baseURL, token, task.ID, task.Lease, data)
		if err != nil {
			return err
		}
		if err := cache.MarkUploaded(rec.Result.ID, hash, remote); err != nil {
			return err
		}
	}
	return nil
}

// progressLoop 每 progressInterval 发送一次进度，任务结束即停止。
func progressLoop(ctx context.Context, done <-chan struct{}, holder *connHolder, taskID, lease string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			msg := &protocol.Message{
				Version: protocol.Version,
				Type:    "progress",
				TaskID:  taskID,
				Lease:   lease,
			}
			if err := holder.send(msg); err != nil {
				// 任务独立于连接存活，重连后继续按原执行凭证续租。
				continue
			}
		}
	}
}

// flushPending 重连后的补报流程：按创建顺序逐条完成上传并重发结果。
// 这是“优先重发待确认结果”的实现，同时覆盖进程重启后的恢复。
func flushPending(ctx context.Context, holder *connHolder, cache *Cache, client *http.Client, token, baseURL string) {
	for _, rec := range cache.All() {
		if ctx.Err() != nil {
			return
		}
		resendRecord(ctx, holder, cache, client, token, baseURL, rec.Result.ID)
	}
}

// resendRecord 完成单条记录的上传与发送；终止态清缓存，其余失败留待
// 下次重连再试。
func resendRecord(ctx context.Context, holder *connHolder, cache *Cache,
	client *http.Client, token, baseURL string, resultID string) {

	rec := cache.SnapshotRecord(resultID)
	if rec == nil {
		return
	}
	task := &protocol.Task{
		ID:    rec.Result.TaskID,
		Lease: rec.Result.Lease,
	}
	_ = holder.send(&protocol.Message{Version: protocol.Version, Type: "progress", TaskID: task.ID, Lease: task.Lease})
	done := make(chan struct{})
	defer close(done)
	go progressLoop(ctx, done, holder, task.ID, task.Lease, progressInterval)
	if err := uploadRecord(ctx, cache, client, token, baseURL, task, rec); err != nil {
		var uerr *uploadError
		if errors.As(err, &uerr) && uerr.Terminal {
			log.Printf("[proxy] 补报时发现任务 %s 已被终止，丢弃结果 %s: %v",
				rec.Result.TaskID, rec.Result.ID, err)
			cache.Remove(resultID)
			return
		}
		log.Printf("[proxy] 结果 %s 补报未完成，保留缓存: %v", resultID, err)
		return
	}
	cache.ReplaceAssets(resultID)
	_ = cache.Publish(resultID)
	sendResult(ctx, holder, cache, client, token, baseURL, resultID)
}
