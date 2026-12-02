package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/esp32-rss-display/backend/server/database"
)

func GetAdminConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := database.GetSettings(database.GetDB().WithContext(r.Context()))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取配置失败")
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func PutAdminConfig(notify func()) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var fields map[string]json.RawMessage
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
		if err := dec.Decode(&fields); err != nil {
			writeError(w, http.StatusBadRequest, "请求体必须是配置 JSON")
			return
		}
		if err := dec.Decode(new(any)); err != io.EOF || len(fields) == 0 {
			writeError(w, http.StatusBadRequest, "请求体必须是一个非空配置对象")
			return
		}
		var patch database.SettingsPatch
		for name, value := range fields {
			var err error
			switch name {
			case "translation_enabled":
				err = json.Unmarshal(value, &patch.TranslationEnabled)
				if patch.TranslationEnabled == nil {
					err = errors.New("空值")
				}
			case "interest_preferences":
				err = json.Unmarshal(value, &patch.InterestPreferences)
				if patch.InterestPreferences == nil {
					err = errors.New("空值")
				}
			case "interest_threshold":
				err = json.Unmarshal(value, &patch.InterestThreshold)
				if patch.InterestThreshold == nil {
					err = errors.New("空值")
				}
			default:
				err = errors.New("未知配置")
			}
			if err != nil {
				writeError(w, http.StatusBadRequest, "配置字段未知、类型错误或为空："+name)
				return
			}
		}
		cfg, err := database.UpdateSettings(database.GetDB().WithContext(r.Context()), patch)
		if err != nil {
			if errors.Is(err, database.ErrInvalidSettings) {
				writeError(w, http.StatusBadRequest, "兴趣偏好最多2000字，推送阈值必须在0～5之间")
			} else if errors.Is(err, database.ErrPreferencesRequired) {
				writeError(w, http.StatusBadRequest, err.Error())
			} else {
				writeError(w, http.StatusInternalServerError, "保存配置失败")
			}
			return
		}
		if patch.TranslationEnabled != nil && cfg.TranslationEnabled && notify != nil {
			notify()
		}
		if patch.InterestPreferences != nil {
			notifyInterest()
		}
		writeJSON(w, http.StatusOK, cfg)
	}
}
