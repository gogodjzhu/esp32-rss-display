// Package fetcher 实现代理侧的采集执行：按协议任务抓取 RSS、提取并
// 裁剪缩放图片、生成预览与补图结果。本包不依赖 server/database 与
// models，只使用 protocol 契约和任务规格，所有上游 HTTP 请求都带
// 上下文、超时、响应大小与图片像素限制。
package fetcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/mmcdole/gofeed"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

const (
	// feedMaxBody 单次 RSS 响应最大 10MB，超限直接判失败而不是无限读。
	feedMaxBody = 10 << 20
	// imageMaxBody 单张原始图片最大下载 5MB。
	imageMaxBody = 5 << 20
	// maxImagePixels 解码前的像素上限，防止畸形超大图耗尽内存。
	maxImagePixels = 12 << 20
	// maxPreviewItems 预览最多返回的样例条目数。
	maxPreviewItems = 10
	// maxPreviewDescRunes 预览描述最多保留的字符数。
	maxPreviewDescRunes = 500
	// maxItemTitleRunes 单条标题最多保留的字符数，保证 100 条结果
	// 连同消息信封也在协议 2MiB 限制之内。
	maxItemTitleRunes = 2000
	// itemTimeBudget 单条条目（含图片下载）预留的最短剩余时间；
	// 剩余时间不足时按截断处理，避免结果超出发任务的截止时间。
	itemTimeBudget = 2 * time.Second
)

// 网络请求统一带超时：一个慢响应不能卡住整个任务。
var (
	feedHTTPClient  = &http.Client{Timeout: 20 * time.Second}
	imageHTTPClient = &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("重定向次数过多")
			}
			return nil
		},
	}
	imageUserAgent = "Mozilla/5.0 (compatible; RSS-Bot/1.0; esp32-rss-display)"
)

// Executor 执行一种任务类型，返回待上报结果与本地 JPEG 数据。
// 结果中的 Item.Asset / Images[].Asset 为本地内容哈希（sha256 全 hex），
// 对应的 JPEG 字节放在返回的 map 中（键即哈希）；代理负责持久化、
// 上传并把哈希替换为远端资产标识。
type Executor func(ctx context.Context, task *protocol.Task) (*protocol.Result, map[string][]byte, error)

// executors 是任务类型到执行器的注册表。新增任务类型只需在本包注册一个
// Executor，并在 protocol 中定义其请求/结果负载，无需改动调度与上报链路。
var executors = map[string]Executor{}

func init() {
	Register(protocol.KindFetch, fetchExecutor)
	Register(protocol.KindPreview, previewExecutor)
	Register(protocol.KindBackfill, backfillExecutor)
	Register(protocol.KindTranslate, translateExecutor)
}

// Register 注册一种任务类型的执行器。重复注册属于编程错误，直接 panic。
func Register(kind string, exec Executor) {
	if kind == "" || exec == nil {
		panic("fetcher: 任务类型与执行器不能为空")
	}
	if _, dup := executors[kind]; dup {
		panic("fetcher: 重复注册任务类型: " + kind)
	}
	executors[kind] = exec
}

// Supported 判断本代理是否支持某任务类型。
func Supported(kind string) bool {
	_, ok := executors[kind]
	return ok
}

// Kinds 返回全部已注册的任务类型（字典序），供代理在 hello 中声明能力。
func Kinds() []string {
	out := make([]string, 0, len(executors))
	for kind := range executors {
		out = append(out, kind)
	}
	sort.Strings(out)
	return out
}

// Fetch 执行一次任务，返回待上报结果与本地 JPEG 数据。
// 抓取失败不返回 error，而是填入 Result.Error；只有任务本身非法
// （如空 ID、未知类型）才返回 error。任务执行上下文由全局上下文与
// 服务器固定 Deadline 共同约束，与 WebSocket 连接生命周期无关，
// 断线不会丢在途结果。
func Fetch(ctx context.Context, task *protocol.Task) (*protocol.Result, map[string][]byte, error) {
	if task == nil || task.ID == "" {
		return nil, nil, errors.New("任务缺少 ID")
	}
	exec := executors[task.Kind]
	if exec == nil {
		return nil, nil, fmt.Errorf("不支持的任务类型: %s", task.Kind)
	}

	// 采集在硬截止前预留上报窗口结束，否则慢源卡到截止才返回，
	// 结果会被服务器拒绝。
	execCtx := ctx
	if dl := effectiveFetchDeadline(task); !dl.IsZero() {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithDeadline(ctx, dl)
		defer cancel()
	}

	result, images, err := exec(execCtx, task)
	if result != nil {
		result.TaskID = task.ID
		result.Lease = task.Lease
	}
	return result, images, err
}

func fetchExecutor(ctx context.Context, task *protocol.Task) (*protocol.Result, map[string][]byte, error) {
	images := map[string][]byte{}
	result := &protocol.Result{}
	runFeed(ctx, task, result, images)
	return result, images, nil
}

func previewExecutor(ctx context.Context, task *protocol.Task) (*protocol.Result, map[string][]byte, error) {
	result := &protocol.Result{}
	runPreview(ctx, task, result)
	return result, nil, nil
}

func backfillExecutor(ctx context.Context, task *protocol.Task) (*protocol.Result, map[string][]byte, error) {
	images := map[string][]byte{}
	result := &protocol.Result{}
	runBackfill(ctx, task, result, images)
	return result, images, nil
}

// loadFeed 抓取并解析订阅源；notModified 为 true 表示命中条件请求 304。
func loadFeed(ctx context.Context, task *protocol.Task) (*gofeed.Feed, http.Header, bool, error) {
	if err := validateHTTPURL(task.URL); err != nil {
		return nil, nil, false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, task.URL, nil)
	if err != nil {
		return nil, nil, false, err
	}
	req.Header.Set("User-Agent", imageUserAgent)
	// 条件请求：服务器给出的校验器原样带回。
	if task.ETag != "" {
		req.Header.Set("If-None-Match", task.ETag)
	}
	if task.LastModified != "" {
		req.Header.Set("If-Modified-Since", task.LastModified)
	}

	resp, err := feedHTTPClient.Do(req)
	if err != nil {
		return nil, nil, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, resp.Header, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, feedMaxBody+1))
	if err != nil {
		return nil, nil, false, err
	}
	if len(body) > feedMaxBody {
		return nil, nil, false, fmt.Errorf("RSS 响应超过 %d MB 上限", feedMaxBody>>20)
	}

	parser := gofeed.NewParser()
	// gofeed v1.3.0 的 Parse 不带上下文，用可中断 reader 把截止时间
	// 注入解析过程，避免超大源解析拖过任务 Deadline。
	feed, err := parser.Parse(newInterruptibleReader(ctx, body))
	if err != nil {
		return nil, nil, false, fmt.Errorf("解析订阅源失败: %w", err)
	}
	return feed, resp.Header, false, nil
}

// interruptibleReader 在每次读取前检查上下文，解析中途越界即中止。
type interruptibleReader struct {
	ctx  context.Context
	data []byte
	pos  int
}

func newInterruptibleReader(ctx context.Context, data []byte) *interruptibleReader {
	return &interruptibleReader{ctx: ctx, data: data}
}

func (r *interruptibleReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

// runFeed 处理 fetch 任务：抓取条目、跳过已知条目、下载并加工图片。
func runFeed(ctx context.Context, task *protocol.Task, result *protocol.Result, images map[string][]byte) {
	feed, header, notModified, err := loadFeed(ctx, task)
	if err != nil {
		result.Error = err.Error()
		return
	}
	if notModified {
		// 304 不产生条目；把校验器原样回传，服务器保持既有状态。
		result.NotModified = true
		result.ETag = task.ETag
		result.LastModified = task.LastModified
		return
	}

	known := make(map[string]struct{}, len(task.KnownURLs))
	for _, u := range task.KnownURLs {
		known[u] = struct{}{}
	}
	// 已有图片任务才需要宽高，缺省视为纯条目任务。
	withImage := task.ImageWidth > 0 && task.ImageHeight > 0
	useCatmullRom := strings.ToLower(task.ImageResizeFilter) != "nearest"

	var cutoff time.Time
	if task.MaxAgeHours > 0 {
		cutoff = time.Now().Add(-time.Duration(task.MaxAgeHours) * time.Hour)
	}

	// truncated 表示未能处理完 RSS 的全部条目：此时绝不保存条件请求头，
	// 否则下次轮询会 304 导致被截断的条目永远漏掉。
	truncated := false
	for _, it := range feed.Items {
		itemURL := it.Link
		if itemURL == "" || validateHTTPURL(itemURL) != nil {
			continue
		}
		// 已存在的条目直接跳过，不重复下载图片。
		if _, dup := known[itemURL]; dup {
			continue
		}
		if !cutoff.IsZero() && it.PublishedParsed != nil && it.PublishedParsed.Before(cutoff) {
			continue
		}
		if len(result.Items) >= protocol.MaxItems {
			truncated = true
			break
		}
		if remaining := time.Until(deadlineOf(ctx)); remaining < itemTimeBudget {
			truncated = true
			break
		}

		imageURL := extractImage(ctx, it)
		asset := ""
		if withImage && imageURL != "" {
			jpegBytes, derr := downloadAndResize(ctx, imageURL, task.ImageWidth, task.ImageHeight, useCatmullRom)
			if derr != nil {
				// 单张图片失败不影响条目本身照常上报。
				result.ImageFailures++
				log.Printf("[fetcher] 图片采集失败 task=%s article=%s image=%s: %v", task.ID, itemURL, imageURL, derr)
			} else {
				hash := contentHash(jpegBytes)
				images[hash] = jpegBytes
				asset = hash
			}
		}
		if ctx.Err() != nil {
			// 中途被取消：本条未完整处理，按截断处理并放弃本条。
			truncated = true
			break
		}

		result.Items = append(result.Items, protocol.Item{
			// 标题截断，防止单条超长把整份结果消息撑过 2MiB 上限
			Title:       truncateRunes(it.Title, maxItemTitleRunes),
			URL:         itemURL,
			PublishedAt: clampPast(it.PublishedParsed),
			Asset:       asset,
		})
	}

	// 只有完整处理了全部条目才回传校验器；截断时留空。
	if !truncated && ctx.Err() == nil {
		result.ETag = header.Get("ETag")
		result.LastModified = header.Get("Last-Modified")
	}
}

// runPreview 处理 preview 任务：不抓图，只解析样例与摘要。
func runPreview(ctx context.Context, task *protocol.Task, result *protocol.Result) {
	feed, _, _, err := loadFeed(ctx, task)
	if err != nil {
		result.Error = err.Error()
		return
	}

	preview := &protocol.Preview{
		URL:         task.URL,
		Title:       truncateRunes(feed.Title, maxPreviewDescRunes),
		Description: truncateRunes(feed.Description, maxPreviewDescRunes),
		ItemCount:   len(feed.Items),
	}
	for _, it := range feed.Items {
		if len(preview.Items) >= maxPreviewItems {
			break
		}
		if len(it.Link) > 8192 {
			continue
		}
		preview.Items = append(preview.Items, protocol.PreviewItem{
			Title:       truncateRunes(it.Title, 200),
			URL:         it.Link,
			PublishedAt: it.PublishedParsed,
		})
	}
	result.Preview = preview
}

// runBackfill 处理 backfill 任务：按条目重新下载原图并加工出本地 JPEG。
func runBackfill(ctx context.Context, task *protocol.Task, result *protocol.Result, images map[string][]byte) {
	if task.ImageWidth <= 0 || task.ImageHeight <= 0 {
		result.Error = "backfill 任务缺少图片尺寸"
		return
	}
	useCatmullRom := strings.ToLower(task.ImageResizeFilter) != "nearest"
	for _, req := range task.Backfill {
		if ctx.Err() != nil {
			break
		}
		if validateHTTPURL(req.URL) != nil {
			result.ImageFailures++
			continue
		}
		jpegBytes, err := downloadAndResize(ctx, req.URL, task.ImageWidth, task.ImageHeight, useCatmullRom)
		if err != nil {
			result.ImageFailures++
			log.Printf("[fetcher] 历史图片补全失败 task=%s item=%d image=%s: %v", task.ID, req.ItemID, req.URL, err)
			continue
		}
		hash := contentHash(jpegBytes)
		images[hash] = jpegBytes
		result.Images = append(result.Images, protocol.ImageResult{ItemID: req.ItemID, Asset: hash})
	}
}

// deadlineOf 返回当前执行上下文的有效截止时间。execCtx 已由 Fetch
// 把全局上下文与任务 Deadline 收敛到更早者；没有截止时间时视为立即
// 截断，避免无界抓取。
func deadlineOf(ctx context.Context) time.Time {
	dl, ok := ctx.Deadline()
	if !ok {
		return time.Now().Add(itemTimeBudget)
	}
	return dl
}

// effectiveFetchDeadline 计算采集应停止的时间：在任务硬截止前预留
// 资产上传与结果上报窗口（总时长 20%，最多 30 秒）。返回零值表示
// 任务未设截止时间。
func effectiveFetchDeadline(task *protocol.Task) time.Time {
	if task.Deadline.IsZero() {
		return time.Time{}
	}
	reserve := time.Duration(float64(time.Until(task.Deadline)) * 0.2)
	if reserve > 30*time.Second {
		reserve = 30 * time.Second
	}
	return task.Deadline.Add(-reserve)
}

// clampPast 把未来发布时间夹到当前时间，避免永久霸占展示队首；
// 服务端会再次夹紧，这里先行保证代理侧结果自洽。
func clampPast(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	if now := time.Now(); v.After(now) {
		v = now
	}
	return &v
}

// validateHTTPURL 仅允许带 host 的 http/https 链接。
func validateHTTPURL(rawURL string) error {
	if rawURL == "" || len(rawURL) > 8192 {
		return errors.New("URL 为空")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("不支持的 URL: %s", rawURL)
	}
	return nil
}

// truncateRunes 按字符数截断，避免多字节字符被拦腰截断成乱码。
func truncateRunes(s string, n int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= n {
		return string(runes)
	}
	return string(runes[:n])
}
