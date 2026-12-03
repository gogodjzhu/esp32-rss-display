package collector

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// kindHandler 描述一种任务类型在服务器端的校验与落库行为。新增任务类型
// 只需在 protocol 中定义请求/结果负载、在代理侧注册执行器，并在这里注册
// 一个 kindHandler —— 调度、租约、确认、等待者与清理链路都会自动复用。
//
// validate 只负责校验「成功结果」的字段；整任务失败的 result.Error 由
// acceptResult 统一处理。apply 在数据库事务内执行落库，返回新增条目数
// （供指标与唤醒判断），无副作用的任务返回 0。
type kindHandler struct {
	validate func(s *Service, job models.FetchJob, result protocol.Result) error
	apply    func(s *Service, tx *gorm.DB, job models.FetchJob, proxyID string, now time.Time, result protocol.Result) (int64, error)
}

var kindHandlers = map[string]kindHandler{
	protocol.KindFetch:     {validate: validateFetch, apply: applyFetch},
	protocol.KindPreview:   {validate: validatePreview, apply: applyNoop},
	protocol.KindBackfill:  {validate: validateBackfill, apply: applyBackfill},
	protocol.KindTranslate: {validate: validateTranslate, apply: applyNoop},
}

// kindHandlerFor 返回任务类型的处理器；未知类型返回 nil。
func kindHandlerFor(kind string) (kindHandler, bool) {
	h, ok := kindHandlers[kind]
	return h, ok
}

// badResult 是结果与任务不符时统一返回的错误。
func badResult() error {
	return protocol.NewError(409, "结果内容与任务不符或包含非法字段")
}

// isErrorOnlyResult 判断整任务失败的结果只携带错误、不含任何结果数据。
func isErrorOnlyResult(r protocol.Result) bool {
	return r.Error != "" && len(r.Items) == 0 && len(r.Images) == 0 && r.Preview == nil && !r.NotModified
}

func validateFetch(_ *Service, _ models.FetchJob, r protocol.Result) error {
	if r.Preview != nil || len(r.Images) > 0 || (r.NotModified && len(r.Items) > 0) {
		return badResult()
	}
	for _, i := range r.Items {
		if !validURL(i.URL) || len(i.Title) > 8192 || !validAsset(i.Asset) {
			return badResult()
		}
	}
	return nil
}

func validatePreview(_ *Service, job models.FetchJob, r protocol.Result) error {
	p := r.Preview
	if p == nil || p.URL != job.URL || len(p.Items) > 10 || len(p.Title) > 4096 || len(p.Description) > 8192 || p.ItemCount < 0 || len(r.Items) > 0 || len(r.Images) > 0 || r.NotModified {
		return badResult()
	}
	for _, i := range p.Items {
		if len(i.Title) > 4096 || len(i.URL) > 8192 {
			return badResult()
		}
	}
	return nil
}

func validateBackfill(_ *Service, _ models.FetchJob, r protocol.Result) error {
	if r.Preview != nil || len(r.Items) > 0 || r.NotModified {
		return badResult()
	}
	for _, i := range r.Images {
		if i.ItemID == 0 || i.Asset == "" || !validAsset(i.Asset) {
			return badResult()
		}
	}
	return nil
}

func validateTranslate(_ *Service, _ models.FetchJob, r protocol.Result) error {
	if r.Preview != nil || len(r.Items) > 0 || len(r.Images) > 0 || r.NotModified {
		return badResult()
	}
	var resp protocol.TranslateResponse
	if err := r.PayloadInto(&resp); err != nil {
		return badResult()
	}
	if len(resp.Items) == 0 || len(resp.Items) > protocol.MaxTranslateItems {
		return badResult()
	}
	for _, item := range resp.Items {
		if item.ItemID == 0 || len(item.Text) > 4096 {
			return badResult()
		}
	}
	return nil
}

// applyNoop 用于没有额外落库动作的任务（预览、翻译由等待者消费结果）。
func applyNoop(_ *Service, _ *gorm.DB, _ models.FetchJob, _ string, _ time.Time, _ protocol.Result) (int64, error) {
	return 0, nil
}

// applyFetch 落库新条目并刷新订阅源的调度与健康状态。
func applyFetch(s *Service, tx *gorm.DB, job models.FetchJob, proxyID string, now time.Time, result protocol.Result) (int64, error) {
	if job.FeedID == 0 {
		return 0, nil
	}
	inserted := int64(0)
	if result.Error == "" {
		for _, item := range result.Items {
			// 锚点不参与条目标识，去重和保存统一使用清洗后的 URL。
			item.URL, _, _ = strings.Cut(item.URL, "#")
			published := item.PublishedAt
			if published != nil && published.After(now) {
				t := now
				published = &t
			}
			if published != nil && published.Before(now.Add(-s.cfg.RSS.MaxAgeDuration())) {
				continue
			}
			var existing models.Item
			urlSum := sha256.Sum256([]byte(item.URL))
			err := tx.Where("feed_id = ? AND url_hash = ?", job.FeedID, hex.EncodeToString(urlSum[:])).First(&existing).Error
			if err == nil {
				continue
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return inserted, err
			}
			date := now
			if published != nil {
				date = *published
			}
			path, err := s.promoteAsset(job, item.Asset, date)
			if err != nil {
				return inserted, err
			}
			row := models.Item{FeedID: job.FeedID, Title: item.Title, URL: item.URL, PublishedAt: published, ImagePath: path}
			res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
			if res.Error != nil {
				return inserted, res.Error
			}
			inserted += res.RowsAffected
		}
	}
	var feed models.Feed
	if err := tx.First(&feed, job.FeedID).Error; err != nil {
		return inserted, err
	}
	next := now.Add(s.interval() + time.Duration(now.UnixNano()%int64(30*time.Second)))
	updates := map[string]any{"last_proxy_id": proxyID, "image_failures": result.ImageFailures}
	if result.Error != "" {
		failures := min(feed.FetchFailures+1, 10)
		backoff := min(time.Duration(1<<min(failures-1, 6))*30*time.Second, s.interval())
		next = now.Add(backoff)
		updates["last_error"] = result.Error
		updates["last_error_at"] = now
		updates["fetch_failures"] = failures
	} else {
		updates["last_success_at"] = now
		updates["last_error"] = ""
		updates["fetch_failures"] = 0
		// 304 可省略条件头；完整响应缺少头则清除旧值。
		if !result.NotModified || result.ETag != "" {
			updates["etag"] = result.ETag
		}
		if !result.NotModified || result.LastModified != "" {
			updates["last_modified"] = result.LastModified
		}
	}
	updates["next_fetch_at"] = next
	if err := tx.Model(&models.Feed{}).Where("id = ? AND version = ? AND enabled = ?", job.FeedID, job.FeedVersion, true).Updates(updates).Error; err != nil {
		return inserted, err
	}
	return inserted, nil
}

// applyBackfill 把历史条目重新下载的原图落到对应条目上。
func applyBackfill(s *Service, tx *gorm.DB, job models.FetchJob, _ string, _ time.Time, result protocol.Result) (int64, error) {
	if job.FeedID == 0 || result.Error != "" {
		return 0, nil
	}
	var task protocol.Task
	if err := json.Unmarshal([]byte(job.Payload), &task); err != nil {
		return 0, err
	}
	allowed := map[uint]string{}
	for _, i := range task.Backfill {
		allowed[i.ItemID] = i.URL
	}
	for _, i := range result.Images {
		remote, ok := allowed[i.ItemID]
		if !ok {
			return 0, protocol.NewError(409, "图片不属于该任务")
		}
		var item models.Item
		err := tx.Where("id = ? AND feed_id = ? AND image_path = ?", i.ItemID, job.FeedID, remote).First(&item).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return 0, err
		}
		date := item.CreatedAt
		if item.PublishedAt != nil {
			date = *item.PublishedAt
		}
		path, err := s.promoteAsset(job, i.Asset, date)
		if err != nil {
			return 0, err
		}
		if err := tx.Model(&item).Update("image_path", path).Error; err != nil {
			return 0, err
		}
	}
	return 0, nil
}
