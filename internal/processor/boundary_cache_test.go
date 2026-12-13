package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/references"
	"github.com/stretchr/testify/require"
)

func TestBoundaryHistoryAcrossRefreshAndRestart(t *testing.T) {
	var hits atomic.Int32
	var invalidated atomic.Bool
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/7/season/1":
			season := weeklySeason(1, "2024-01-01", "12", "2025-01-01", "12")
			if invalidated.Load() {
				season["episodes"].([]map[string]any)[12]["id"] = 999
			}
			_ = json.NewEncoder(w).Encode(season)
		case "/v0/search/subjects":
			if hits.Add(1) > 1 {
				w.WriteHeader(503)
				fmt.Fprint(w, `{}`)
				return
			}
			fmt.Fprint(w, `{"total":1,"data":[{"id":3,"type":2,"name":"test 第2期","platform":"TV","date":"2025-01-01","eps":12}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":12}]}}`)
	config.AppSettings.ReferencePriority = []string{"bangumi"}
	config.AppSettings.BangumiAPIURL = config.AppSettings.TmdbAPIURL
	build := func(want ...int) {
		t.Helper()
		// 重建全部客户端和缓存，仅保留磁盘数据。
		s := &SeasonSplitter{upstreamTMDB: ss.upstreamTMDB, cureTMDb: references.NewCureTMDb(), bangumiAPI: references.NewBangumiAPIClient()}
		logic, err := s.GetLogicSeries(context.Background(), 7, showWithOverflow(24), nil)
		require.Nil(t, err)
		assertSeasonCounts(t, logic, want...)
	}
	build(12, 12)
	build(12, 12)
	require.EqualValues(t, 1, hits.Load())
	path := boundaryPath(7)
	buf, err := os.ReadFile(path)
	require.NoError(t, err)
	var record boundaryHistory
	require.NoError(t, json.Unmarshal(buf, &record))
	record.Expires = time.Now().Add(time.Hour)
	require.NoError(t, writeBoundaries(path, record))
	build(12, 12)
	require.EqualValues(t, 2, hits.Load())
	buf, err = os.ReadFile(path)
	require.NoError(t, err)
	var afterFailure boundaryHistory
	require.NoError(t, json.Unmarshal(buf, &afterFailure))
	require.True(t, record.Expires.Equal(afterFailure.Expires))
	invalidated.Store(true)
	build(24)
	invalidated.Store(false)
	record.Expires = time.Now().Add(-time.Minute)
	require.NoError(t, writeBoundaries(path, record))
	build(24)
	record.Expires = time.Now().Add(boundaryTTL)
	require.NoError(t, writeBoundaries(path, record))
	require.NoError(t, os.WriteFile(filepath.Join(config.AppSettings.DataDir, "curetmdb.json"), []byte(`{"7":{"seasons":[{"season_number":1,"episode_count":10},{"season_number":2,"episode_count":10}]}}`), 0600))
	build(10, 14)
}
