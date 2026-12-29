package references

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/model"
	"github.com/stretchr/testify/require"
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

func TestIncompleteReferenceClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"wrapped", fmt.Errorf("集序查询失败: %w", ErrIncompleteReference), true},
		{"service error", model.NewServiceError(503, "稍后重试", ErrIncompleteReference), true},
		{"multiple incomplete sources", errors.Join(ErrIncompleteReference, fmt.Errorf("来源: %w", ErrIncompleteReference)), true},
		{"HTTP failure", errors.New("HTTP 503"), false},
		{"mixed failure", errors.Join(ErrIncompleteReference, errors.New("HTTP 503")), false},
		{"mixed cancellation", errors.Join(ErrIncompleteReference, context.Canceled), false},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, IsIncompleteReference(tc.err)) })
	}
}

func TestBangumiFirstEpisodeDistinguishesMissingDataFromFailure(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		status         int
		incomplete     bool
		wantError      bool
		sequential     bool
	}{
		{"empty list", `{"data":[]}`, 200, true, true, false},
		{"missing sort", `{"data":[{"ep":1}]}`, 200, true, true, false},
		{"missing ep", `{"data":[{"sort":1}]}`, 200, true, true, false},
		{"unknown ep", `{"data":[{"sort":1,"ep":null}]}`, 200, true, true, false},
		{"new season", `{"data":[{"sort":1,"ep":1}]}`, 200, false, false, true},
		{"continuation", `{"data":[{"sort":13,"ep":1}]}`, 200, false, false, false},
		{"HTTP failure", `{"error":"temporary"}`, 503, false, true, false},
		{"invalid data", `{"data":"invalid"}`, 200, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.response)
			}))
			defer server.Close()
			client := NewBangumiAPIClient()
			client.baseURL = server.URL + "/"
			sequential, err := client.IsFirstEpisodeSequential(t.Context(), 742203)
			require.Equal(t, tc.wantError, err != nil)
			require.Equal(t, tc.incomplete, IsIncompleteReference(err))
			require.Equal(t, tc.sequential, sequential)
		})
	}
}

func TestBangumiEmptyFinalSeasonDoesNotMergeAndCanRecover(t *testing.T) {
	var ready atomic.Bool
	var detailHits, episodeHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/subjects/202880/subjects":
			fmt.Fprint(w, `[{"id":567896,"relation":"续集"}]`)
		case "/v0/subjects/567896/subjects":
			fmt.Fprint(w, `[{"id":742203,"relation":"续集"}]`)
		case "/v0/subjects/742203/subjects":
			fmt.Fprint(w, `[]`)
		case "/v0/subjects/202880":
			fmt.Fprint(w, `{"name_cn":"黑色五叶草","eps":170}`)
		case "/v0/subjects/567896":
			fmt.Fprint(w, `{"name_cn":"黑色五叶草 第二季","eps":13}`)
		case "/v0/subjects/742203":
			detailHits.Add(1)
			count := 0
			if ready.Load() {
				count = 12
			}
			fmt.Fprintf(w, `{"name":"ブラッククローバー Final Season","name_cn":"黑色五叶草 最终季","date":null,"eps":%d,"total_episodes":%d}`, count, count)
		case "/v0/episodes":
			episodeHits.Add(1)
			require.Equal(t, "742203", r.URL.Query().Get("subject_id"))
			if ready.Load() {
				fmt.Fprint(w, `{"data":[{"sort":1,"ep":1}]}`)
			} else {
				fmt.Fprint(w, `{"total":0,"data":[]}`)
			}
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := NewBangumiAPIClient()
	client.baseURL = server.URL + "/"
	item := map[string]any{"id": float64(202880)}
	for range 2 {
		entry, err := client.SeasonInfo(t.Context(), item)
		require.Nil(t, entry, "资料不足时不能发布部分参照或把最终季加进第一季")
		require.True(t, IsIncompleteReference(err), "%v", err)
	}
	require.EqualValues(t, 1, detailHits.Load())
	require.EqualValues(t, 1, episodeHits.Load())

	for _, path := range []string{"v0/subjects/742203", "v0/episodes?subject_id=742203&limit=1"} {
		key := "GET:" + client.baseURL + path
		_, expires, found := client.cache.GetWithExpiration(key)
		require.True(t, found)
		require.WithinDuration(t, time.Now().Add(IncompleteReferenceRetryInterval), expires, time.Second)
		// 模拟这两条短缓存到期，其余完整详情与关系仍可复用。
		client.cache.Delete(key)
	}
	_, expires, found := client.cache.GetWithExpiration("GET:" + client.baseURL + "v0/subjects/202880")
	require.True(t, found)
	require.WithinDuration(t, time.Now().Add(BangumiCacheTTL), expires, time.Second)
	ready.Store(true)
	entry, err := client.SeasonInfo(t.Context(), item)
	require.NoError(t, err)
	require.Len(t, entry.Seasons, 3)
	for i, want := range []int{170, 13, 12} {
		require.Equal(t, i+1, entry.Seasons[i].SeasonNumber)
		require.Equal(t, want, entry.Seasons[i].EpisodeCount)
	}
	require.EqualValues(t, 2, detailHits.Load())
	require.EqualValues(t, 2, episodeHits.Load())
}
