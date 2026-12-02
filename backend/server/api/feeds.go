package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/esp32-rss-display/backend/server/cover"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
)

// 订阅源 CRUD：config.yaml 只做首次种子，日常增删改走接口。
// 抓取循环每轮都从库里读 feeds，改动下一轮即生效。

type feedRequest struct {
	Name                  *string `json:"name"`
	URL                   *string `json:"url"`
	Enabled               *bool   `json:"enabled"`
	InterestFilterEnabled *bool   `json:"interest_filter_enabled"`
}

// 自定义封面单文件上限；内容会重新编码为 320×240 JPEG，不需要保留原图。
const maxCoverUpload = 8 << 20

func decodeFeedRequest(r *http.Request) (*feedRequest, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		return nil, err
	}
	var req feedRequest
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, err
	}
	return &req, nil
}

func validateFeedURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("url 不是合法的链接")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("url 只支持 http/https")
	}
	if u.Host == "" {
		return errors.New("url 缺少主机名")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func ListFeeds(w http.ResponseWriter, r *http.Request) {
	var feeds []models.Feed
	if err := database.GetDB().Order("id ASC").Find(&feeds).Error; err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, feeds)
}

func CreateFeed(w http.ResponseWriter, r *http.Request) {
	req, err := decodeFeedRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	if req.Name == nil || strings.TrimSpace(*req.Name) == "" {
		writeError(w, http.StatusBadRequest, "name 必填")
		return
	}
	if req.URL == nil || strings.TrimSpace(*req.URL) == "" {
		writeError(w, http.StatusBadRequest, "url 必填")
		return
	}
	if err := validateFeedURL(*req.URL); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 新源从版本 1 开始；采集任务凭该版本失效，后续 URL/启用状态变化时自增。
	feed := models.Feed{Name: strings.TrimSpace(*req.Name), URL: strings.TrimSpace(*req.URL), Enabled: true, Version: 1}
	if req.Enabled != nil {
		feed.Enabled = *req.Enabled
	}
	if req.InterestFilterEnabled != nil {
		feed.InterestFilterEnabled = *req.InterestFilterEnabled
	}

	db := database.GetDB()
	var existing models.Feed
	if err := db.Where("url = ?", feed.URL).First(&existing).Error; err == nil {
		writeError(w, http.StatusConflict, "该 url 的订阅源已存在")
		return
	}

	// 先经采集代理预览一次再入库：坏源根本进不了库，不用等排期才暴露。
	// 显式创建为停用状态的源跳过校验，保留“先登记、稍后修”的用法。
	if feed.Enabled {
		if err := validateFeedSource(r.Context(), feed.URL); err != nil {
			writeCollectorError(w, err)
			return
		}
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		if feed.InterestFilterEnabled {
			if err := validateInterestEnable(tx); err != nil {
				return err
			}
		}
		return tx.Create(&feed).Error
	}); err != nil {
		writeInterestMutationError(w, err)
		return
	}
	// 新源入库后通知调度器立即纳入排期。
	notifyCollector()
	notifyInterest()
	writeJSON(w, http.StatusCreated, feed)
}

func UpdateFeed(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法的 feed id")
		return
	}
	req, err := decodeFeedRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}

	db := database.GetDB()
	var feed models.Feed
	if err := db.First(&feed, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeError(w, http.StatusNotFound, "订阅源不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	updates := map[string]any{}
	// resetTask 标记 URL 或启用状态是否真实变化：只有真实变化才自增版本，
	// 让仍在执行旧 URL 的任务失效；仅改名不打断采集。
	resetTask := false
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeError(w, http.StatusBadRequest, "name 不能为空")
			return
		}
		updates["name"] = name
	}
	if req.URL != nil {
		raw := strings.TrimSpace(*req.URL)
		if err := validateFeedURL(raw); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var clash models.Feed
		if err := db.Where("url = ? AND id <> ?", raw, id).First(&clash).Error; err == nil {
			writeError(w, http.StatusConflict, "该 url 的订阅源已存在")
			return
		}
		if raw != feed.URL {
			updates["url"] = raw
			resetTask = true
		}
	}
	if req.Enabled != nil && *req.Enabled != feed.Enabled {
		updates["enabled"] = *req.Enabled
		resetTask = true
	}
	if req.InterestFilterEnabled != nil {
		updates["interest_filter_enabled"] = *req.InterestFilterEnabled
	}
	if len(updates) == 0 {
		writeError(w, http.StatusBadRequest, "没有需要更新的字段")
		return
	}
	if resetTask {
		// 单条 SQL 内完成版本自增与条件缓存/错误状态清理，
		// next_fetch_at 置空后会由调度器重新排期。
		updates["version"] = gorm.Expr("version + 1")
		updates["next_fetch_at"] = nil
		updates["etag"] = ""
		updates["last_modified"] = ""
		updates["last_error"] = ""
		updates["last_error_at"] = nil
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		if req.InterestFilterEnabled != nil && *req.InterestFilterEnabled {
			if err := validateInterestEnable(tx); err != nil {
				return err
			}
		}
		return tx.Model(&feed).Updates(updates).Error
	}); err != nil {
		writeInterestMutationError(w, err)
		return
	}
	// 用新变量重新读取：被置空的 *time.Time 字段不会回写旧指针。
	var updated models.Feed
	if err := db.First(&updated, id).Error; err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 启用、禁用或换 URL 后都通知调度器重新计算任务。
	notifyCollector()
	notifyInterest()
	writeJSON(w, http.StatusOK, updated)
}

// UploadFeedCover 接收 multipart 表单中的 image 字段，归一化为目标尺寸后
// 保存为订阅源自定义封面。条目自身没有图片时优先使用这张图。
func UploadFeedCover(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法的 feed id")
		return
	}

	db := database.GetDB()
	var feed models.Feed
	if err := db.First(&feed, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeError(w, http.StatusNotFound, "订阅源不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxCoverUpload)
	if err := r.ParseMultipartForm(maxCoverUpload); err != nil {
		writeError(w, http.StatusBadRequest, "封面上传失败：文件过大或表单格式错误")
		return
	}
	file, _, err := r.FormFile("image")
	if err != nil {
		writeError(w, http.StatusBadRequest, "缺少 image 文件字段")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxCoverUpload+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取封面失败: "+err.Error())
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "封面文件为空")
		return
	}
	if len(data) > maxCoverUpload {
		writeError(w, http.StatusRequestEntityTooLarge, "封面文件不能超过 8 MB")
		return
	}

	rel, err := cover.SaveUpload(ImageDir(), data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := db.Model(&feed).Update("cover_image_path", rel).Error; err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := db.First(&feed, id).Error; err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, feed)
}

// DeleteFeedCover 清除自定义封面，回到按订阅源名称生成的默认封面。
func DeleteFeedCover(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法的 feed id")
		return
	}

	db := database.GetDB()
	var feed models.Feed
	if err := db.First(&feed, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeError(w, http.StatusNotFound, "订阅源不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := db.Model(&feed).Update("cover_image_path", "").Error; err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := db.First(&feed, id).Error; err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, feed)
}

// DeleteFeed 删除订阅源及其条目；条目的评分与曝光记录一并清理，
// 避免 next 取到无主条目后返回 500。
func DeleteFeed(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法的 feed id")
		return
	}

	db := database.GetDB()
	var feed models.Feed
	if err := db.First(&feed, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeError(w, http.StatusNotFound, "订阅源不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	err = db.Transaction(func(tx *gorm.DB) error {
		var ids []uint
		if err := tx.Model(&models.Item{}).Where("feed_id = ?", id).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) > 0 {
			if err := tx.Where("item_id IN ?", ids).Delete(&models.DeviceItemView{}).Error; err != nil {
				return err
			}
			if err := tx.Where("item_id IN ?", ids).Delete(&models.ItemRating{}).Error; err != nil {
				return err
			}
			if err := tx.Where("item_id IN ?", ids).Delete(&models.ItemNfcOpen{}).Error; err != nil {
				return err
			}
			if err := tx.Where("id IN ?", ids).Delete(&models.Item{}).Error; err != nil {
				return err
			}
		}
		return tx.Delete(&models.Feed{}, id).Error
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 源删除后通知调度器撤销待执行任务。
	notifyCollector()
	w.WriteHeader(http.StatusNoContent)
}

// scanImages 统计图片目录的文件数与占用（jpg 为准）。
func scanImages(dir string) ImageStats {
	var stats ImageStats
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".jpg") {
			return nil
		}
		if info, err := d.Info(); err == nil {
			stats.Files++
			stats.Bytes += info.Size()
		}
		return nil
	})
	return stats
}

// imageDir 由 main 在启动时注入，供 /admin/status 统计占用。
var imageDir string

func SetImageDir(dir string) {
	imageDir = dir
}

func ImageDir() string {
	return imageDir
}
