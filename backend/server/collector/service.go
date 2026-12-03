package collector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/metrics"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
)

var identityPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

// Service 仅调度任务并接收数据，不建立任何源站 HTTP 连接。
// 同一数据库只运行一个调度实例，多个代理通过任务租约并行工作。
type Service struct {
	mu             sync.Mutex
	db             *gorm.DB
	cfg            *config.Config
	imageDir       string
	credentials    map[string][32]byte
	nodes          map[string]*node
	waiters        map[string]chan protocol.Result
	wake           chan struct{}
	stopped        chan struct{}
	taskTimeout    time.Duration
	previewTimeout time.Duration
	// translateTimeout 是单批翻译等待代理回报的上限，比采集任务短。
	translateTimeout time.Duration
	leaseIdle        time.Duration
	afterIngest      func()
}

type node struct {
	id       string
	capacity int
	// kinds 是代理声明的可执行任务类型；nil 表示尚未声明（按全部类型兼容）。
	kinds    map[string]bool
	lastSeen time.Time
	session  *session
}

// supports 判断代理是否声明支持某任务类型；未声明能力时按支持处理，
// 兼容测试与尚未升级的调用方。
func (n *node) supports(kind string) bool {
	if n.kinds == nil {
		return true
	}
	return n.kinds[kind]
}

func New(db *gorm.DB, cfg *config.Config, imageDir string) (*Service, error) {
	s := &Service{db: db, cfg: cfg, imageDir: imageDir, credentials: map[string][32]byte{}, nodes: map[string]*node{}, waiters: map[string]chan protocol.Result{}, wake: make(chan struct{}, 1), stopped: make(chan struct{}), taskTimeout: 5 * time.Minute, previewTimeout: 25 * time.Second, translateTimeout: 30 * time.Second, leaseIdle: 90 * time.Second}
	for _, p := range cfg.OpenAPI.Proxies {
		if !identityPattern.MatchString(p.ID) {
			return nil, fmt.Errorf("代理 id 非法")
		}
		token := p.Token
		if strings.TrimSpace(token) == "" {
			return nil, fmt.Errorf("代理 %s 的 token 未设置或为空", p.ID)
		}
		if _, exists := s.credentials[p.ID]; exists {
			return nil, fmt.Errorf("代理 id 重复: %s", p.ID)
		}
		digest := sha256.Sum256([]byte(token))
		for _, old := range s.credentials {
			if old == digest {
				return nil, fmt.Errorf("不同代理不能共用密钥")
			}
		}
		s.credentials[p.ID] = digest
		s.nodes[p.ID] = &node{id: p.ID}
	}
	if err := os.MkdirAll(filepath.Join(imageDir, ".incoming"), 0755); err != nil {
		return nil, err
	}
	return s, nil
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

// SetAfterIngest 注册新条目提交后的通知，回调应立即返回。
func (s *Service) SetAfterIngest(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterIngest = fn
}

func (s *Service) Notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) Run(ctx context.Context) {
	defer close(s.stopped)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	maintenance := time.NewTicker(time.Hour)
	defer maintenance.Stop()
	s.maintain()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, n := range s.nodes {
			if n.session != nil {
				n.session.conn.Close()
			}
		}
	}()
	for {
		if err := s.step(); err != nil {
			log.Printf("[collector] 调度失败: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wake:
		case <-maintenance.C:
			s.maintain()
		}
	}
}

func (s *Service) step() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var active []models.FetchJob
	if err := s.db.Where("state IN ?", []string{"pending", "running"}).Find(&active).Error; err != nil {
		return err
	}
	busy := map[uint]bool{}
	for _, job := range active {
		invalid := false
		if job.FeedID != 0 {
			var feed models.Feed
			err := s.db.First(&feed, job.FeedID).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			invalid = errors.Is(err, gorm.ErrRecordNotFound) || !feed.Enabled || feed.Version != job.FeedVersion || feed.URL != job.URL
		}
		expired := job.Deadline != nil && now.After(*job.Deadline)
		idle := job.State == "running" && job.HeartbeatAt != nil && now.Sub(*job.HeartbeatAt) > s.leaseIdle
		if invalid || expired || idle {
			if err := s.db.Model(&job).Updates(map[string]any{"state": "cancelled", "completed_at": now}).Error; err != nil {
				return err
			}
			s.cancelMessage(job)
			if expired && !invalid && job.Kind == "fetch" {
				// 硬超时是整条采集链路失败，记录原因并退避；失联租约则可立即换节点。
				next := now.Add(min(30*time.Second, s.interval()))
				if err := s.db.Model(&models.Feed{}).Where("id = ? AND version = ? AND enabled = ?", job.FeedID, job.FeedVersion, true).Updates(map[string]any{"last_error": "代理采集任务超过执行期限", "last_error_at": now, "last_proxy_id": job.ProxyID, "next_fetch_at": next}).Error; err != nil {
					return err
				}
				metrics.RSSFetchError.Add(1)
			}
			// 预览等待者自行按同一截止时间返回 504，不把任务超时报成源格式错误。
			continue
		}
		if job.FeedID != 0 {
			busy[job.FeedID] = true
		}
	}
	var feeds []models.Feed
	if err := s.db.Where("enabled = ?", true).Order("id").Find(&feeds).Error; err != nil {
		return err
	}
	for _, feed := range feeds {
		if busy[feed.ID] {
			continue
		}
		if feed.NextFetchAt == nil || !feed.NextFetchAt.After(now) {
			if err := s.createJob("fetch", feed, nil); err != nil {
				return err
			}
			continue
		}
		// 历史远程图片也只能由代理下载，单独限频以免失败时形成忙循环。
		var count int64
		if err := s.db.Model(&models.FetchJob{}).Where("feed_id = ? AND kind = ? AND created_at > ?", feed.ID, "backfill", now.Add(-s.interval())).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			continue
		}
		var old []models.Item
		if err := s.db.Select("id", "image_path").Where("feed_id = ? AND (image_path LIKE 'http://%' OR image_path LIKE 'https://%')", feed.ID).Limit(protocol.MaxItems).Find(&old).Error; err != nil {
			return err
		}
		if len(old) > 0 {
			images := make([]protocol.ImageRequest, 0, len(old))
			for _, i := range old {
				images = append(images, protocol.ImageRequest{ItemID: i.ID, URL: i.ImagePath})
			}
			if err := s.createJob("backfill", feed, images); err != nil {
				return err
			}
		}
	}
	var pending []models.FetchJob
	if err := s.db.Where("state = ?", "pending").Order("CASE WHEN kind = 'preview' THEN 0 ELSE 1 END, created_at").Limit(256).Find(&pending).Error; err != nil {
		return err
	}
	for _, job := range pending {
		n, err := s.availableNode(job.Kind)
		if err != nil {
			return err
		}
		if n == nil {
			break
		}
		var task protocol.Task
		if err := json.Unmarshal([]byte(job.Payload), &task); err != nil {
			return err
		}
		task.Lease = newID()
		// 任务自带的截止时间优先（预览、翻译等短任务），否则用统一采集上限。
		deadline := now.Add(s.taskTimeout)
		if job.Deadline != nil {
			deadline = *job.Deadline
		}
		task.Deadline = deadline
		payload, _ := json.Marshal(task)
		update := s.db.Model(&models.FetchJob{}).Where("id = ? AND state = ?", job.ID, "pending").Updates(map[string]any{"state": "running", "proxy_id": n.id, "lease": task.Lease, "deadline": deadline, "heartbeat_at": now, "payload": string(payload)})
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected == 0 {
			continue
		}
		if job.Kind == "fetch" {
			metrics.RSSFetchTotal.Add(1)
		}
		n.session.send(protocol.Message{Type: "task", Task: &task})
	}
	return nil
}

func (s *Service) interval() time.Duration {
	if s.cfg.RSS.FetchIntervalMinutes <= 0 {
		return 15 * time.Minute
	}
	return time.Duration(s.cfg.RSS.FetchIntervalMinutes) * time.Minute
}

func (s *Service) createJob(kind string, feed models.Feed, images []protocol.ImageRequest) error {
	id := newID()
	task := protocol.Task{ID: id, Kind: kind, FeedID: feed.ID, FeedVersion: feed.Version, URL: feed.URL, ImageWidth: s.cfg.RSS.ImageWidth, ImageHeight: s.cfg.RSS.ImageHeight, ImageResizeFilter: s.cfg.RSS.ImageResizeFilter, MaxAgeHours: int(s.cfg.RSS.MaxAgeDuration().Hours()), ETag: feed.ETag, LastModified: feed.LastModified, Backfill: images}
	if kind == "fetch" {
		if err := s.db.Model(&models.Item{}).Where("feed_id = ?", feed.ID).Order("id DESC").Limit(2000).Pluck("url", &task.KnownURLs).Error; err != nil {
			return err
		}
	}
	payload, err := json.Marshal(task)
	if err != nil {
		return err
	}
	// 已知 URL 只是带宽优化，不能因历史长 URL 撑爆任务消息。
	for len(payload) > protocol.MaxMessageBytes/2 && len(task.KnownURLs) > 0 {
		task.KnownURLs = task.KnownURLs[:len(task.KnownURLs)/2]
		payload, err = json.Marshal(task)
		if err != nil {
			return err
		}
	}
	return s.db.Create(&models.FetchJob{ID: id, Kind: kind, FeedID: feed.ID, FeedVersion: feed.Version, URL: feed.URL, State: "pending", Payload: string(payload)}).Error
}

func (s *Service) availableNode(kind string) (*node, error) {
	var best *node
	bestRunning := 0
	for _, n := range s.nodes {
		if n.session == nil || time.Since(n.lastSeen) > s.leaseIdle {
			continue
		}
		if !n.supports(kind) {
			continue
		}
		var running int64
		if err := s.db.Model(&models.FetchJob{}).Where("state = ? AND proxy_id = ?", "running", n.id).Count(&running).Error; err != nil {
			return nil, err
		}
		if int(running) >= n.capacity {
			continue
		}
		if best == nil || int(running)*best.capacity < bestRunning*n.capacity {
			best = n
			bestRunning = int(running)
		}
	}
	return best, nil
}

func (s *Service) cancelMessage(job models.FetchJob) {
	if n := s.nodes[job.ProxyID]; n != nil && n.session != nil {
		n.session.send(protocol.Message{Type: "cancel", TaskID: job.ID, Lease: job.Lease})
	}
}

func (s *Service) Preview(ctx context.Context, rawURL string) (*protocol.Preview, error) {
	if !validURL(rawURL) {
		return nil, protocol.NewError(400, "url 只支持合法 http/https 地址")
	}
	s.mu.Lock()
	online := false
	for _, n := range s.nodes {
		if n.session != nil && time.Since(n.lastSeen) < s.leaseIdle && n.supports(protocol.KindPreview) {
			online = true
			break
		}
	}
	if !online {
		s.mu.Unlock()
		return nil, protocol.NewError(503, "没有在线代理，无法校验订阅源")
	}
	if len(s.waiters) >= 64 {
		s.mu.Unlock()
		return nil, protocol.NewError(503, "预览队列已满，请稍后重试")
	}
	id := newID()
	deadline := time.Now().Add(s.previewTimeout)
	task := protocol.Task{ID: id, Kind: "preview", URL: rawURL, Deadline: deadline}
	payload, _ := json.Marshal(task)
	job := models.FetchJob{ID: id, Kind: "preview", URL: rawURL, State: "pending", Payload: string(payload), Deadline: &deadline}
	if err := s.db.Create(&job).Error; err != nil {
		s.mu.Unlock()
		return nil, err
	}
	ch := make(chan protocol.Result, 1)
	s.waiters[id] = ch
	s.mu.Unlock()
	s.Notify()
	defer func() { s.mu.Lock(); delete(s.waiters, id); s.mu.Unlock() }()
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	select {
	case result := <-ch:
		if result.Error != "" {
			return nil, protocol.NewError(422, "无法解析为有效的订阅源: %s", result.Error)
		}
		if result.Preview == nil {
			return nil, protocol.NewError(502, "代理未返回预览结果")
		}
		return result.Preview, nil
	case <-s.stopped:
		return nil, protocol.NewError(503, "采集服务已停止")
	case <-waitCtx.Done():
		s.mu.Lock()
		var current models.FetchJob
		if s.db.First(&current, "id = ?", id).Error == nil && (current.State == "pending" || current.State == "running") {
			now := time.Now()
			s.db.Model(&current).Updates(map[string]any{"state": "cancelled", "completed_at": now})
			s.cancelMessage(current)
		}
		s.mu.Unlock()
		return nil, protocol.NewError(504, "代理校验超时，请稍后重试")
	}
}

// Translate 把一个批次的标题交给在线代理翻译，返回逐条结果。
// 与 Preview 一样是同步请求-结果：创建 translate 任务并等待代理回报，
// 结果由 acceptResult 投递；超时则取消任务并返回 504，条目留待下轮重试。
func (s *Service) Translate(ctx context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) > protocol.MaxTranslateItems {
		items = items[:protocol.MaxTranslateItems]
	}
	s.mu.Lock()
	online := false
	for _, n := range s.nodes {
		if n.session != nil && time.Since(n.lastSeen) < s.leaseIdle && n.supports(protocol.KindTranslate) {
			online = true
			break
		}
	}
	if !online {
		s.mu.Unlock()
		return nil, protocol.NewError(503, "没有在线代理，无法翻译")
	}
	if len(s.waiters) >= 64 {
		s.mu.Unlock()
		return nil, protocol.NewError(503, "翻译队列已满，请稍后重试")
	}
	id := newID()
	deadline := time.Now().Add(s.translateTimeout)
	task := protocol.Task{ID: id, Kind: protocol.KindTranslate, Deadline: deadline}
	if err := task.SetPayload(protocol.TranslateRequest{Items: items}); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	payload, _ := json.Marshal(task)
	job := models.FetchJob{ID: id, Kind: protocol.KindTranslate, State: "pending", Payload: string(payload), Deadline: &deadline}
	if err := s.db.Create(&job).Error; err != nil {
		s.mu.Unlock()
		return nil, err
	}
	ch := make(chan protocol.Result, 1)
	s.waiters[id] = ch
	s.mu.Unlock()
	s.Notify()
	defer func() { s.mu.Lock(); delete(s.waiters, id); s.mu.Unlock() }()
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	select {
	case result := <-ch:
		if result.Error != "" {
			return nil, protocol.NewError(422, "代理翻译失败: %s", result.Error)
		}
		var resp protocol.TranslateResponse
		if err := result.PayloadInto(&resp); err != nil {
			return nil, protocol.NewError(502, "代理未返回翻译结果")
		}
		return resp.Items, nil
	case <-s.stopped:
		return nil, protocol.NewError(503, "采集服务已停止")
	case <-waitCtx.Done():
		s.mu.Lock()
		var current models.FetchJob
		if s.db.First(&current, "id = ?", id).Error == nil && (current.State == "pending" || current.State == "running") {
			now := time.Now()
			s.db.Model(&current).Updates(map[string]any{"state": "cancelled", "completed_at": now})
			s.cancelMessage(current)
		}
		s.mu.Unlock()
		return nil, protocol.NewError(504, "翻译超时，请稍后重试")
	}
}

func (s *Service) Refresh(ctx context.Context, feedID uint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var feed models.Feed
	if err := s.db.WithContext(ctx).First(&feed, feedID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return protocol.NewError(404, "订阅源不存在")
		}
		return err
	}
	if !feed.Enabled {
		return protocol.NewError(409, "订阅源已停用")
	}
	// 手动刷新与正在执行的刷新合并，不创建重复任务。
	var active int64
	if err := s.db.Model(&models.FetchJob{}).Where("feed_id = ? AND state IN ?", feedID, []string{"pending", "running"}).Count(&active).Error; err != nil {
		return err
	}
	if active == 0 {
		if err := s.db.Model(&feed).Update("next_fetch_at", nil).Error; err != nil {
			return err
		}
	}
	s.Notify()
	return nil
}

func (s *Service) Snapshot() protocol.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := protocol.Status{Proxies: []protocol.ProxyStatus{}, Feeds: []protocol.FeedTaskStatus{}}
	for _, p := range s.cfg.OpenAPI.Proxies {
		n := s.nodes[p.ID]
		var running int64
		s.db.Model(&models.FetchJob{}).Where("proxy_id = ? AND state = ?", n.id, "running").Count(&running)
		out.Proxies = append(out.Proxies, protocol.ProxyStatus{ID: n.id, Online: n.session != nil && time.Since(n.lastSeen) < s.leaseIdle, Capacity: n.capacity, Running: int(running), LastSeen: n.lastSeen})
	}
	var feeds []models.Feed
	if err := s.db.Order("id").Find(&feeds).Error; err != nil {
		return out
	}
	var active []models.FetchJob
	s.db.Where("state IN ? AND feed_id <> 0", []string{"pending", "running"}).Find(&active)
	jobs := map[uint]models.FetchJob{}
	for _, j := range active {
		jobs[j.FeedID] = j
	}
	online := false
	for _, n := range out.Proxies {
		online = online || n.Online
	}
	for _, f := range feeds {
		state := "completed"
		proxyID := f.LastProxyID
		if f.LastError != "" {
			state = "failed"
		}
		if f.LastSuccessAt == nil {
			state = "queued"
		}
		if !f.Enabled {
			state = "disabled"
		} else if j, ok := jobs[f.ID]; ok {
			state = "queued"
			if j.State == "running" {
				state = "running"
				proxyID = j.ProxyID
			} else if !online {
				state = "waiting_proxy"
			}
		} else if !online && (f.NextFetchAt == nil || !f.NextFetchAt.After(time.Now())) {
			state = "waiting_proxy"
		}
		out.Feeds = append(out.Feeds, protocol.FeedTaskStatus{FeedID: f.ID, State: state, ProxyID: proxyID, NextFetchAt: f.NextFetchAt, ImageFailures: f.ImageFailures})
	}
	return out
}

func (s *Service) maintain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, _, err := database.Cleanup(s.cfg.RSS.MaxAgeDuration(), s.imageDir); err != nil {
		log.Printf("[cleanup] 失败: %v", err)
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	var old []models.FetchJob
	if err := s.db.Where("completed_at < ?", cutoff).Find(&old).Error; err != nil {
		log.Printf("[collector] 清理任务失败: %v", err)
		return
	}
	for _, j := range old {
		if err := os.RemoveAll(filepath.Join(s.imageDir, ".incoming", j.ID)); err != nil {
			log.Printf("[collector] 清理暂存失败: %v", err)
		}
	}
	if err := s.db.Where("completed_at < ?", time.Now().Add(-7*24*time.Hour)).Delete(&models.FetchJob{}).Error; err != nil {
		log.Printf("[collector] 清理历史失败: %v", err)
	}
}
