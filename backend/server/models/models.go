package models

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"gorm.io/gorm"
)

type Device struct {
	DeviceID      string    `gorm:"primaryKey;column:device_id" json:"device_id"`
	CurrentItemID *uint     `gorm:"column:current_item_id" json:"current_item_id"`
	LastSeen      time.Time `gorm:"column:last_seen" json:"last_seen"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"created_at"`
}

func (Device) TableName() string {
	return "devices"
}

type Feed struct {
	ID                    uint      `gorm:"primaryKey" json:"id"`
	Name                  string    `gorm:"column:name" json:"name"`
	URL                   string    `gorm:"column:url" json:"url"`
	Enabled               bool      `gorm:"column:enabled" json:"enabled"`
	InterestFilterEnabled bool      `gorm:"not null;default:false" json:"interest_filter_enabled"`
	CreatedAt             time.Time `gorm:"column:created_at" json:"created_at"`
	// 采集版本隔离 URL 修改、启停与旧任务；调度信息由服务器维护。
	Version       uint64     `gorm:"not null;default:1" json:"version"`
	ETag          string     `gorm:"column:etag" json:"-"`
	LastModified  string     `json:"-"`
	NextFetchAt   *time.Time `json:"next_fetch_at"`
	LastProxyID   string     `gorm:"size:64" json:"last_proxy_id"`
	ImageFailures int        `json:"image_failures"`
	FetchFailures int        `json:"-"`
	// CoverImagePath 为管理页上传的自定义封面（相对 imageDir 的路径）。
	// 为空时后端按订阅源名称动态生成封面，作为条目无图时的兜底。
	CoverImagePath string `gorm:"column:cover_image_path" json:"cover_image_path"`
	// 抓取健康状态：成功时刷新 LastSuccessAt 并清空 LastError，
	// 失败时记录 LastError 与 LastErrorAt，供 /admin/status 展示。
	LastSuccessAt *time.Time `gorm:"column:last_success_at" json:"last_success_at"`
	LastErrorAt   *time.Time `gorm:"column:last_error_at" json:"last_error_at"`
	LastError     string     `gorm:"column:last_error" json:"last_error"`
}

func (Feed) TableName() string {
	return "feeds"
}

type Item struct {
	ID              uint   `gorm:"primaryKey" json:"id"`
	FeedID          uint   `gorm:"column:feed_id;index" json:"feed_id"`
	Title           string `gorm:"column:title" json:"title"`
	TranslatedTitle string `gorm:"column:translated_title;type:text" json:"translated_title"`
	// 单条翻译失败独立冷却，重启后仍保留重试时间与错误。
	TranslationRetryAt     *time.Time `gorm:"index" json:"-"`
	TranslationCompletedAt *time.Time `json:"-"`
	TranslationError       string     `gorm:"type:text" json:"-"`
	URL                    string     `gorm:"column:url" json:"url"`
	// URLHash 避免 MySQL 长 URL 索引长度限制，仍按完整原始 URL 精确去重。
	URLHash     string     `gorm:"column:url_hash;size:64" json:"-"`
	ImagePath   string     `gorm:"column:image_path" json:"image_path"`
	PublishedAt *time.Time `gorm:"column:published_at" json:"published_at"`
	CreatedAt   time.Time  `gorm:"column:created_at" json:"created_at"`
	// 兴趣评分与设备人工评分独立，空分数不等于零分；策略标识隔离旧偏好结果。
	InterestScore         *float64   `json:"interest_score"`
	InterestStatus        string     `gorm:"size:16;not null;default:'';index" json:"interest_status"`
	InterestPolicy        string     `gorm:"size:64;not null;default:''" json:"-"`
	InterestModel         string     `gorm:"size:128" json:"interest_model"`
	InterestConfidence    *float64   `json:"interest_confidence"`
	InterestProbabilities string     `gorm:"type:text" json:"-"`
	InterestScoredAt      *time.Time `json:"interest_scored_at"`
	InterestAttempts      int        `gorm:"not null;default:0" json:"-"`
	InterestRetryAt       *time.Time `gorm:"index" json:"-"`
	InterestLeaseUntil    *time.Time `json:"-"`
	InterestError         string     `gorm:"type:text" json:"interest_error"`
}

func (Item) TableName() string {
	return "items"
}

func (i *Item) BeforeCreate(_ *gorm.DB) error {
	sum := sha256.Sum256([]byte(i.URL))
	i.URLHash = hex.EncodeToString(sum[:])
	return nil
}

// FetchJob 保存任务及确认结果；单服务器调度，多代理并行执行。
type FetchJob struct {
	ID          string `gorm:"primaryKey;size:64"`
	Kind        string `gorm:"size:16"`
	FeedID      uint   `gorm:"index"`
	FeedVersion uint64
	URL         string
	State       string `gorm:"size:16;index"`
	ProxyID     string `gorm:"size:64"`
	Lease       string `gorm:"size:64"`
	Deadline    *time.Time
	HeartbeatAt *time.Time
	CreatedAt   time.Time
	CompletedAt *time.Time `gorm:"index"`
	Payload     string     `gorm:"type:longtext"`
	ResultID    string     `gorm:"size:64"`
	ResultHash  string     `gorm:"size:64"`
	Result      string     `gorm:"type:longtext"`
}

func (FetchJob) TableName() string { return "fetch_jobs" }

// AppSettings 只使用 ID=1 的单行记录，保存可在管理页即时修改的配置。
type AppSettings struct {
	ID                  uint    `gorm:"primaryKey" json:"-"`
	TranslationEnabled  bool    `gorm:"column:translation_enabled;not null;default:false" json:"translation_enabled"`
	InterestPreferences string  `gorm:"type:text" json:"interest_preferences"`
	InterestThreshold   float64 `gorm:"not null;default:3" json:"interest_threshold"`
	InterestRevision    uint64  `gorm:"not null;default:1" json:"-"`
}

func (AppSettings) TableName() string {
	return "app_settings"
}

type ItemRating struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	ItemID    uint      `gorm:"column:item_id;index" json:"item_id"`
	DeviceID  string    `gorm:"column:device_id;index" json:"device_id"`
	Rating    uint8     `gorm:"column:rating" json:"rating"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

func (ItemRating) TableName() string {
	return "item_ratings"
}

// DeviceItemView 记录某台设备展示过哪些条目，是 next 曝光模型的依据：
// 未看过的条目优先，全部看过之后按最久未展示轮换。
type DeviceItemView struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	DeviceID    string    `gorm:"column:device_id;uniqueIndex:uk_view_device_item,priority:1" json:"device_id"`
	ItemID      uint      `gorm:"column:item_id;uniqueIndex:uk_view_device_item,priority:2;index" json:"item_id"`
	LastShownAt time.Time `gorm:"column:last_shown_at;index" json:"last_shown_at"`
	ShowCount   int       `gorm:"column:show_count" json:"show_count"`
}

func (DeviceItemView) TableName() string {
	return "device_item_views"
}

// ItemNfcOpen 记录某台设备对某条目的 NFC 打开次数，作为标题浮层新鲜度的依据：
// 0 次绿色、1 次黄色、>=2 次红色；与条目的发布年龄取较旧一档。
type ItemNfcOpen struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	ItemID      uint      `gorm:"column:item_id;uniqueIndex:uk_nfc_open_item_device,priority:1" json:"item_id"`
	DeviceID    string    `gorm:"column:device_id;uniqueIndex:uk_nfc_open_item_device,priority:2;index" json:"device_id"`
	OpenCount   int       `gorm:"column:open_count" json:"open_count"`
	FirstOpenAt time.Time `gorm:"column:first_open_at" json:"first_open_at"`
	LastOpenAt  time.Time `gorm:"column:last_open_at;index" json:"last_open_at"`
}

func (ItemNfcOpen) TableName() string {
	return "item_nfc_opens"
}
