package protocol

import (
	"fmt"
	"time"
)

const (
	Version         = 1
	MaxItems        = 100
	MaxMessageBytes = 2 << 20
	MaxAssetBytes   = 2 << 20
)

// Task 是服务器签发的一次有限时采集任务，Lease 隔离不同执行轮次。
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
	Version  int     `json:"version"`
	Type     string  `json:"type"`
	ProxyID  string  `json:"proxy_id,omitempty"`
	Capacity int     `json:"capacity,omitempty"`
	Task     *Task   `json:"task,omitempty"`
	Result   *Result `json:"result,omitempty"`
	Ack      *Ack    `json:"ack,omitempty"`
	TaskID   string  `json:"task_id,omitempty"`
	Lease    string  `json:"lease,omitempty"`
	Error    string  `json:"error,omitempty"`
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
