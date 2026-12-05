package references

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"curetmdbanime/internal/config"
)

// 任何阶段的临时失败都不能产生被视为成功的部分参照结果，
// 否则可能被缓存成修正结果或无需修正的结论。
func TestBangumiRejectsIncompleteReference(t *testing.T) {
	for _, failedPath := range []string{"/v0/subjects/1/subjects", "/v0/subjects/2", "/v0/episodes"} {
		t.Run(failedPath, func(t *testing.T) {
			var failing atomic.Bool
			failing.Store(true)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if failing.Load() && r.URL.Path == failedPath {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{"error":"temporary"}`)
					return
				}
				switch r.URL.Path {
				case "/v0/subjects/1/subjects":
					fmt.Fprint(w, `[{"id":2,"relation":"续集"}]`)
				case "/v0/subjects/2/subjects":
					fmt.Fprint(w, `[]`)
				case "/v0/subjects/1", "/v0/subjects/2":
					fmt.Fprint(w, `{"name":"sample","name_cn":"sample","eps":12,"platform":"TV"}`)
				case "/v0/episodes":
					fmt.Fprint(w, `{"data":[{"sort":13,"ep":1}]}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			saved := config.AppSettings
			defer func() { config.AppSettings = saved }()
			config.AppSettings.BangumiAPIURL = server.URL
			config.AppSettings.BangumiUseProxy = false
			b := NewBangumiAPIClient()
			entry, err := b.SeasonInfo(context.Background(), map[string]any{"id": float64(1)})
			if err == nil || entry != nil {
				t.Fatalf("incomplete reference accepted: %#v, %v", entry, err)
			}
			failing.Store(false)
			entry, err = b.SeasonInfo(context.Background(), map[string]any{"id": float64(1)})
			if err != nil || entry == nil || len(entry.Seasons) != 1 || entry.Seasons[0].EpisodeCount != 24 {
				t.Fatalf("successful retry = %#v, %v", entry, err)
			}
		})
	}
}
