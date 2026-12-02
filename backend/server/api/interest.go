package api

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/interest"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
)

var interestMu sync.RWMutex
var interestService *interest.Service
var errInterestUnconfigured = errors.New("请先为 server 配置 OpenRouter API Key")
var errInterestPreferencesEmpty = errors.New("请先在配置页保存兴趣偏好")

func SetInterestService(service *interest.Service) {
	interestMu.Lock()
	interestService = service
	interestMu.Unlock()
}

func activeInterestService() *interest.Service {
	interestMu.RLock()
	defer interestMu.RUnlock()
	return interestService
}

func notifyInterest() {
	if s := activeInterestService(); s != nil {
		s.Notify()
	}
}

func currentInterestPolicy(settings models.AppSettings) string {
	model := interest.DefaultModel
	if s := activeInterestService(); s != nil {
		model = s.Model()
	} else if config.AppConfig != nil {
		model = config.AppConfig.Interest.WithDefaults().Model
	}
	return interest.Policy(settings, model)
}

// validateInterestEnable 必须与源变更处于同一事务，避免并发清空偏好后仍开启过滤。
func validateInterestEnable(tx *gorm.DB) error {
	s := activeInterestService()
	if s == nil || !s.Configured() {
		return errInterestUnconfigured
	}
	settings, err := database.LockSettings(tx)
	if err != nil {
		return err
	}
	if settings.InterestPreferences == "" {
		return errInterestPreferencesEmpty
	}
	return nil
}

func writeInterestMutationError(w http.ResponseWriter, err error) {
	if errors.Is(err, errInterestUnconfigured) || errors.Is(err, errInterestPreferencesEmpty) {
		writeError(w, http.StatusBadRequest, err.Error())
	} else {
		writeError(w, http.StatusInternalServerError, "保存兴趣过滤设置失败")
	}
}

func interestSnapshot(ctx context.Context) (interest.Status, error) {
	if s := activeInterestService(); s != nil {
		return s.Snapshot(ctx)
	}
	return interest.Status{Model: interest.DefaultModel, LastError: "兴趣评分服务未启动"}, nil
}

func GetInterestStatus(w http.ResponseWriter, r *http.Request) {
	status, err := interestSnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取兴趣评分状态失败")
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func mutateInterest(w http.ResponseWriter, r *http.Request, rescore bool) {
	s := activeInterestService()
	if s == nil || !s.Configured() {
		writeError(w, http.StatusServiceUnavailable, errInterestUnconfigured.Error())
		return
	}
	var err error
	if rescore {
		err = s.Rescore(r.Context())
	} else {
		err = s.Retry(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "更新兴趣评分任务失败")
		return
	}
	GetInterestStatus(w, r)
}

func RetryInterest(w http.ResponseWriter, r *http.Request)   { mutateInterest(w, r, false) }
func RescoreInterest(w http.ResponseWriter, r *http.Request) { mutateInterest(w, r, true) }
