package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/esp32-rss-display/backend/internal/buildinfo"
)

func TestAdminStatusReportsRunningBinaryVersion(t *testing.T) {
	setupTestDB(t)
	rec := httptest.NewRecorder()
	AdminStatusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var status struct {
		Build buildinfo.Info `json:"build"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if want := buildinfo.Current(); status.Build != want {
		t.Fatalf("版本必须来自运行中的后端: got=%+v want=%+v", status.Build, want)
	}
	if status.Build.Version == "" || status.Build.Revision == "" {
		t.Fatal("版本和提交号不能为空")
	}
}
