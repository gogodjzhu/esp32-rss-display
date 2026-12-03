package api

import (
	"net/http"

	"github.com/esp32-rss-display/backend/server/translate"
)

func GetTranslationStatus(service *translate.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, err := service.Snapshot(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取翻译任务状态失败")
			return
		}
		writeJSON(w, http.StatusOK, status)
	}
}

func RetryTranslation(service *translate.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, err := service.Snapshot(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取翻译任务状态失败")
			return
		}
		if !status.Enabled {
			writeError(w, http.StatusConflict, "请先开启标题翻译")
			return
		}
		if err := service.Retry(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "重试翻译任务失败")
			return
		}
		GetTranslationStatus(service)(w, r)
	}
}
