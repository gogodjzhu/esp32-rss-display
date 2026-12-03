package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	// Version 是本协议版本；代理与服务器不一致时拒绝会话，避免旧代理
	// 收到无法解析的新任务类型。
	Version         = 2
	MaxItems        = 100
	MaxMessageBytes = 2 << 20
	MaxAssetBytes   = 2 << 20
	// MaxTranslateItems 限制单个翻译任务的条目数，既控制单次消息大小，
	// 也让失败批次能快速重试。
	MaxTranslateItems = 32
)

// 任务类型。fetch/preview/backfill 属于订阅源采集家族，沿用扁平字段；
// 新增类型通过 Task.Payload / Result.Payload 携带各自的请求与结果，
// 不应再向 Task/Result 顶层添加类型专属字段。
const (
	KindFetch     = "fetch"
	KindPreview   = "preview"
	KindBackfill  = "backfill"
	KindTranslate = "translate"
)

// Task 是服务器签发的一次有限时任务，Lease 隔离不同执行轮次。
// Kind 决定 Payload 的解析类型（见 PayloadInto）；fetch/preview/backfill
// 为历史类型，其请求仍放在扁平字段中，其余类型一律使用 Payload。
type Task struct {
	ID                string         `json:"id"`
	Kind              string         `json:"kind"`
	FeedID            uint           `json:"feed_id,omitempty"`
	FeedVersion       uint64         `json:"feed_version,omitempty"`
	URL               string         `json:"url"`
	Lease             string         `json:"lease"`
	Deadline          time.Time      `json:"deadline"`
	ImageWidth        int            `json:"image_width"`
	ImageHeight       int            `json:"image_height"`
	ImageResizeFilter string         `json:"image_resize_filter"`
	MaxAgeHours       int            `json:"max_age_hours"`
	ETag              string         `json:"etag,omitempty"`
	LastModified      string         `json:"last_modified,omitempty"`
	KnownURLs         []string       `json:"known_urls,omitempty"`
	Backfill          []ImageRequest `json:"backfill,omitempty"`
	// Payload 是类型专属请求，仅在新增任务类型使用；解析见 PayloadInto。
	Payload json.RawMessage `json:"payload,omitempty"`
}

type ImageRequest struct {
	ItemID uint   `json:"item_id"`
	URL    string `json:"url"`
}

type Item struct {
	Title       string     `json:"title"`
	URL         string     `json:"url"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
	Asset       string     `json:"asset,omitempty"`
}

type ImageResult struct {
	ItemID uint   `json:"item_id"`
	Asset  string `json:"asset"`
}

// TranslateItem 是待翻译条目的最小信息；只需要标题，不回传正文。
type TranslateItem struct {
	ItemID uint   `json:"item_id"`
	Title  string `json:"title"`
}

// TranslateRequest 是 translate 任务（KindTranslate）的请求负载。
type TranslateRequest struct {
	Items []TranslateItem `json:"items"`
}

// TranslateItemResult 是单条翻译结果；Error 非空表示该条失败，
// 服务端保留其原文以便后续重试，不影响同批其他条目。
type TranslateItemResult struct {
	ItemID uint   `json:"item_id"`
	Text   string `json:"text,omitempty"`
	Error  string `json:"error,omitempty"`
}

// TranslateResponse 是 translate 任务的结果负载。
type TranslateResponse struct {
	Items []TranslateItemResult `json:"items"`
}

type PreviewItem struct {
	Title       string     `json:"title"`
	URL         string     `json:"url"`
	PublishedAt *time.Time `json:"published_at"`
}

type Preview struct {
	URL         string        `json:"url"`
	Title       string        `json:"title"`
	Description string        `json:"description"`
	Items       []PreviewItem `json:"items"`
	ItemCount   int           `json:"item_count"`
}

// Result 的 ID 在重试时不变；服务器提交事务后才返回 Ack。
// Error 表示整任务失败；类型专属结果放在 Payload（见 PayloadInto），
// fetch/preview/backfill 仍使用下方扁平字段。
type Result struct {
	ID            string        `json:"id"`
	TaskID        string        `json:"task_id"`
	Lease         string        `json:"lease"`
	Error         string        `json:"error,omitempty"`
	NotModified   bool          `json:"not_modified,omitempty"`
	ETag          string        `json:"etag,omitempty"`
	LastModified  string        `json:"last_modified,omitempty"`
	Items         []Item        `json:"items,omitempty"`
	Images        []ImageResult `json:"images,omitempty"`
	Preview       *Preview      `json:"preview,omitempty"`
	ImageFailures int           `json:"image_failures,omitempty"`
	// Payload 是类型专属结果，仅新增任务类型使用。
	Payload json.RawMessage `json:"payload,omitempty"`
}

type Ack struct {
	ResultID string `json:"result_id"`
	TaskID   string `json:"task_id"`
	Accepted bool   `json:"accepted"`
	Terminal bool   `json:"terminal"`
	Error    string `json:"error,omitempty"`
}

// Message 统一约束握手、任务、进度和结果的 WebSocket 消息格式。
type Message struct {
	Version int    `json:"version"`
	Type    string `json:"type"`
	ProxyID string `json:"proxy_id,omitempty"`
	// Capacity 与 Capabilities 由代理在 hello 中声明：前者是并发额度，
	// 后者是可执行的任务类型，服务器据此避免下发代理不认识的任务。
	Capacity     int      `json:"capacity,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Task         *Task    `json:"task,omitempty"`
	Result       *Result  `json:"result,omitempty"`
	Ack          *Ack     `json:"ack,omitempty"`
	TaskID       string   `json:"task_id,omitempty"`
	Lease        string   `json:"lease,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// PayloadInto 解析 Task.Payload；缺少负载时返回明确错误而不是静默成功。
func (t *Task) PayloadInto(v any) error {
	if len(t.Payload) == 0 {
		return errors.New("任务缺少 payload")
	}
	return json.Unmarshal(t.Payload, v)
}

// SetPayload 编码类型专属请求到 Task.Payload。
func (t *Task) SetPayload(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	t.Payload = raw
	return nil
}

// PayloadInto 解析 Result.Payload；缺少负载时返回明确错误而不是静默成功。
func (r *Result) PayloadInto(v any) error {
	if len(r.Payload) == 0 {
		return errors.New("结果缺少 payload")
	}
	return json.Unmarshal(r.Payload, v)
}

// SetPayload 编码类型专属结果到 Result.Payload。
func (r *Result) SetPayload(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.Payload = raw
	return nil
}

type AssetReply struct {
	Asset string `json:"asset"`
}

type ProxyStatus struct {
	ID       string    `json:"id"`
	Online   bool      `json:"online"`
	Capacity int       `json:"capacity"`
	Running  int       `json:"running"`
	LastSeen time.Time `json:"last_seen"`
}

type FeedTaskStatus struct {
	FeedID        uint       `json:"feed_id"`
	State         string     `json:"state"`
	ProxyID       string     `json:"proxy_id,omitempty"`
	NextFetchAt   *time.Time `json:"next_fetch_at,omitempty"`
	ImageFailures int        `json:"image_failures"`
}

type Status struct {
	Proxies []ProxyStatus    `json:"proxies"`
	Feeds   []FeedTaskStatus `json:"feeds"`
}

// Error 保留 HTTP 错误分类，避免把无代理或超时误报为订阅源格式错误。
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func NewError(status int, format string, args ...any) error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}
