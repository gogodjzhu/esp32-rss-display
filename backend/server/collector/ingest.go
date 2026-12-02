package collector

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/metrics"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func validURL(raw string) bool {
	if len(raw) > 8192 {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

func (s *Service) checkJob(db *gorm.DB, job models.FetchJob, proxyID, lease string) error {
	if job.State != "running" || job.ProxyID != proxyID || job.Lease == "" || job.Lease != lease {
		return protocol.NewError(409, "任务不属于当前执行轮次")
	}
	if job.Deadline == nil || !job.Deadline.After(time.Now()) || (job.HeartbeatAt != nil && time.Since(*job.HeartbeatAt) > s.leaseIdle) {
		return protocol.NewError(409, "任务已过期")
	}
	if job.FeedID != 0 {
		var feed models.Feed
		err := db.Clauses(clause.Locking{Strength: "UPDATE"}).First(&feed, job.FeedID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return protocol.NewError(409, "订阅源已删除")
		}
		if err != nil {
			return err
		}
		if !feed.Enabled || feed.Version != job.FeedVersion || feed.URL != job.URL {
			return protocol.NewError(409, "订阅源采集配置已变更")
		}
	}
	return nil
}

func (s *Service) acceptResult(proxyID string, result protocol.Result) protocol.Ack {
	ack := protocol.Ack{ResultID: result.ID, TaskID: result.TaskID}
	if !identityPattern.MatchString(result.ID) || !identityPattern.MatchString(result.TaskID) || len(result.Items) > protocol.MaxItems || len(result.Images) > protocol.MaxItems || len(result.Error) > 8192 || len(result.ETag) > 2048 || len(result.LastModified) > 2048 || result.ImageFailures < 0 || result.ImageFailures > protocol.MaxItems*2 {
		ack.Terminal = true
		ack.Error = "结果字段非法或超过限制"
		return ack
	}
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) > protocol.MaxMessageBytes {
		ack.Terminal = true
		ack.Error = "结果超过消息限制"
		return ack
	}
	sum := sha256.Sum256(encoded)
	hash := hex.EncodeToString(sum[:])
	s.mu.Lock()
	notify := false
	defer func() {
		fn := s.afterIngest
		s.mu.Unlock()
		// 入库事务已提交并释放调度锁后才通知，重放确认和失败不重复唤醒。
		if notify && fn != nil {
			fn()
		}
	}()
	var job models.FetchJob
	inserted := int64(0)
	completed := false
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&job, "id = ?", result.TaskID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return protocol.NewError(409, "任务已过期或不存在")
			}
			return err
		}
		if job.ResultID != "" {
			if job.ProxyID == proxyID && job.Lease == result.Lease && job.ResultID == result.ID && job.ResultHash == hash {
				return nil
			}
			return protocol.NewError(409, "任务已经由其他结果完成")
		}
		if err := s.checkJob(tx, job, proxyID, result.Lease); err != nil {
			return err
		}
		if err := validateResult(job, result); err != nil {
			return err
		}
		now := time.Now()
		if job.FeedID != 0 {
			if job.Kind == "fetch" {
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
							return err
						}
						date := now
						if published != nil {
							date = *published
						}
						path, err := s.promoteAsset(job, item.Asset, date)
						if err != nil {
							return err
						}
						row := models.Item{FeedID: job.FeedID, Title: item.Title, URL: item.URL, PublishedAt: published, ImagePath: path}
						res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
						if res.Error != nil {
							return res.Error
						}
						inserted += res.RowsAffected
					}
				}
				var feed models.Feed
				if err := tx.First(&feed, job.FeedID).Error; err != nil {
					return err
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
					return err
				}
			} else if job.Kind == "backfill" && result.Error == "" {
				var task protocol.Task
				if err := json.Unmarshal([]byte(job.Payload), &task); err != nil {
					return err
				}
				allowed := map[uint]string{}
				for _, i := range task.Backfill {
					allowed[i.ItemID] = i.URL
				}
				for _, i := range result.Images {
					remote, ok := allowed[i.ItemID]
					if !ok {
						return protocol.NewError(409, "图片不属于该任务")
					}
					var item models.Item
					err := tx.Where("id = ? AND feed_id = ? AND image_path = ?", i.ItemID, job.FeedID, remote).First(&item).Error
					if errors.Is(err, gorm.ErrRecordNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					date := item.CreatedAt
					if item.PublishedAt != nil {
						date = *item.PublishedAt
					}
					path, err := s.promoteAsset(job, i.Asset, date)
					if err != nil {
						return err
					}
					if err := tx.Model(&item).Update("image_path", path).Error; err != nil {
						return err
					}
				}
			}
		}
		state := "succeeded"
		if result.Error != "" {
			state = "failed"
		}
		completed = true
		return tx.Model(&job).Updates(map[string]any{"state": state, "completed_at": now, "result_id": result.ID, "result_hash": hash, "result": string(encoded)}).Error
	})
	if err != nil {
		var invalid *protocol.Error
		if errors.As(err, &invalid) {
			ack.Terminal = true
			ack.Error = invalid.Message
		} else {
			log.Printf("[collector] 结果入库失败 task=%s: %v", result.TaskID, err)
			ack.Error = "结果尚未持久化，请重试"
		}
		return ack
	}
	ack.Accepted = true
	ack.Terminal = true
	if inserted > 0 {
		notify = true
		metrics.RSSItemsParsedTotal.Add(float64(inserted))
	}
	if completed && job.Kind == "fetch" && result.Error != "" {
		metrics.RSSFetchError.Add(1)
	}
	if ch := s.waiters[job.ID]; ch != nil {
		select {
		case ch <- result:
		default:
		}
	}
	return ack
}

func validateResult(job models.FetchJob, r protocol.Result) error {
	bad := func() error { return protocol.NewError(409, "结果内容与任务不符或包含非法字段") }
	if r.Error != "" {
		if len(r.Items) != 0 || len(r.Images) != 0 || r.Preview != nil || r.NotModified {
			return bad()
		}
		return nil
	}
	switch job.Kind {
	case "preview":
		p := r.Preview
		if p == nil || p.URL != job.URL || len(p.Items) > 10 || len(p.Title) > 4096 || len(p.Description) > 8192 || p.ItemCount < 0 || len(r.Items) > 0 || len(r.Images) > 0 || r.NotModified {
			return bad()
		}
		for _, i := range p.Items {
			if len(i.Title) > 4096 || len(i.URL) > 8192 {
				return bad()
			}
		}
	case "fetch":
		if r.Preview != nil || len(r.Images) > 0 || (r.NotModified && len(r.Items) > 0) {
			return bad()
		}
		for _, i := range r.Items {
			if !validURL(i.URL) || len(i.Title) > 8192 || !validAsset(i.Asset) {
				return bad()
			}
		}
	case "backfill":
		if r.Preview != nil || len(r.Items) > 0 || r.NotModified {
			return bad()
		}
		for _, i := range r.Images {
			if i.ItemID == 0 || i.Asset == "" || !validAsset(i.Asset) {
				return bad()
			}
		}
	default:
		return bad()
	}
	return nil
}

func validAsset(asset string) bool {
	if asset == "" {
		return true
	}
	if len(asset) != 64 || strings.ToLower(asset) != asset {
		return false
	}
	_, err := hex.DecodeString(asset)
	return err == nil
}

func (s *Service) promoteAsset(job models.FetchJob, asset string, date time.Time) (string, error) {
	if asset == "" {
		return "", nil
	}
	if !validAsset(asset) {
		return "", protocol.NewError(409, "图片引用非法")
	}
	src := filepath.Join(s.assetDir(job), asset+".jpg")
	data, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return "", protocol.NewError(409, "图片未通过本次任务上传")
	}
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != asset {
		return "", fmt.Errorf("暂存图片校验失败")
	}
	rel := filepath.Join(date.UTC().Format("20060102"), asset+".jpg")
	dst := filepath.Join(s.imageDir, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return "", err
	}
	if _, err := os.Stat(dst); err == nil {
		return rel, nil
	}
	f, err := os.CreateTemp(filepath.Dir(dst), "image-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	defer os.Remove(name)
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err := os.Rename(name, dst); err != nil {
		return "", err
	}
	return rel, nil
}
