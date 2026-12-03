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
		handler, ok := kindHandlerFor(job.Kind)
		if !ok {
			return badResult()
		}
		if result.Error != "" {
			if !isErrorOnlyResult(result) {
				return badResult()
			}
		} else if err := handler.validate(s, job, result); err != nil {
			return err
		}
		now := time.Now()
		applied, err := handler.apply(s, tx, job, proxyID, now, result)
		if err != nil {
			return err
		}
		inserted += applied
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
