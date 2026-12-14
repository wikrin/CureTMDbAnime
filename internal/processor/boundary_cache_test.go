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

func readBoundaryHistory(t *testing.T, id int) boundaryHistory {
	t.Helper()
	buf, err := os.ReadFile(boundaryPath(id))
	require.NoError(t, err)
	var h boundaryHistory
	require.NoError(t, json.Unmarshal(buf, &h))
	return h
}

func TestPruneExpiredBoundaries(t *testing.T) {
	old := config.AppSettings.DataDir
	config.AppSettings.DataDir = t.TempDir()
	t.Cleanup(func() { config.AppSettings.DataDir = old })

	PruneExpiredBoundaries()
	require.NoDirExists(t, boundaryDir())

	now := time.Now().UTC()
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	expired := boundaryHistory{Expires: past, Starts: []boundaryRecord{{SourceSeason: 2}}}
	mixed := boundaryHistory{Expires: future, Starts: []boundaryRecord{{SourceSeason: 2, Expires: past}, {SourceSeason: 3}}}
	require.NoError(t, writeBoundaries(boundaryPath(7), expired))
	require.NoError(t, writeBoundaries(boundaryPath(8), mixed))
	unrelated := filepath.Join(boundaryDir(), "backup.json")
	require.NoError(t, writeBoundaries(unrelated, expired))
	require.NoError(t, os.WriteFile(boundaryPath(1), []byte(`{"expires":`), 0600))
	require.NoError(t, os.WriteFile(boundaryPath(2), []byte(`{}`), 0600))
	require.NoError(t, os.Mkdir(boundaryPath(3), 0700))

	PruneExpiredBoundaries()
	require.NoFileExists(t, boundaryPath(7))
	require.Equal(t, mixed.Starts, readBoundaryHistory(t, 8).Starts)
	require.FileExists(t, unrelated)
	require.FileExists(t, boundaryPath(1))
	require.FileExists(t, boundaryPath(2))
	require.DirExists(t, boundaryPath(3))
}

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
	record := readBoundaryHistory(t, 7)
	record.Expires = time.Now().Add(time.Hour)
	require.NoError(t, writeBoundaries(path, record))
	build(12, 12)
	require.EqualValues(t, 2, hits.Load())
	afterFailure := readBoundaryHistory(t, 7)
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

func TestBoundaryHistoryMergesTVDBTailWithoutRenewingPrefix(t *testing.T) {
	var hits atomic.Int32
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/7/season/1":
			_ = json.NewEncoder(w).Encode(weeklySeason(1, "2021-01-01", "12", "2022-01-01", "12", "2023-01-01", "12", "2024-01-01", "12", "2025-01-01", "12"))
		case "/login":
			fmt.Fprint(w, `{"data":{"token":"test"}}`)
		case "/series/456/episodes/official/eng":
			switch hits.Add(1) {
			case 1:
				fmt.Fprint(w, `{"data":{"episodes":[
					{"seasonNumber":2,"number":1,"aired":"2022-01-01"},{"seasonNumber":2,"number":12},
					{"seasonNumber":3,"number":1,"aired":"2023-01-01"},{"seasonNumber":3,"number":12}]}}`)
			case 2:
				fmt.Fprint(w, `{"data":{"episodes":[
					{"seasonNumber":2,"number":12},{"seasonNumber":3,"number":12},
					{"seasonNumber":4,"number":1,"aired":"2024-01-01"},{"seasonNumber":4,"number":12},
					{"seasonNumber":5,"number":1,"aired":"2025-01-01"},{"seasonNumber":5,"number":12}]}}`)
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{}`)
			}
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":12}]}}`)
	config.AppSettings.ReferencePriority = []string{"tvdb"}
	config.AppSettings.TVDBAPIURL = config.AppSettings.TmdbAPIURL
	config.AppSettings.TVDBAPIKey = "test"
	build := func(want ...int) {
		t.Helper()
		s := &SeasonSplitter{upstreamTMDB: ss.upstreamTMDB, cureTMDb: ss.cureTMDb, tvdbAPI: references.NewTVDBClient()}
		logic, err := s.GetLogicSeries(context.Background(), 7, showWithOverflow(60), nil)
		require.Nil(t, err)
		assertSeasonCounts(t, logic, want...)
	}
	build(12, 12, 36)
	old := readBoundaryHistory(t, 7)
	old.Expires = time.Now().Add(time.Hour)
	require.NoError(t, writeBoundaries(boundaryPath(7), old))
	build(12, 12, 12, 12, 12)
	build(12, 12, 12, 12, 12) // 重启后补查失败，仍保留新旧两段。
	merged := readBoundaryHistory(t, 7)
	require.Len(t, merged.Starts, 4)
	require.True(t, merged.Expires.After(old.Expires))
	for i := range 2 {
		require.True(t, merged.Starts[i].Expires.Equal(old.Expires))
		merged.Starts[i].Expires = time.Now().Add(-time.Minute)
	}
	require.NoError(t, writeBoundaries(boundaryPath(7), merged))
	build(36, 12, 12)
}

func TestBoundaryHistoryReconcilesBangumiCorrections(t *testing.T) {
	const revised = `{"name":"test 第2期","platform":"TV","date":"2025-01-01","eps":12}`
	for _, tc := range []struct {
		name, hints string
		want        []int
		betaCache   bool
	}{
		{"veto last", `{"name":"test 第2期 Part 2","platform":"TV","date":"2025-01-01"}`, []int{12, 24}, false},
		{"veto first", `{"name":"test 第1期 Part 2","platform":"TV","date":"2024-01-01"}`, []int{24, 12}, false},
		{"veto all", `{"name":"test 第1期 Part 2","platform":"TV","date":"2024-01-01"},
			{"name":"test 後半","platform":"TV","date":"2025-01-01"}`, []int{36}, false},
		{"revised season start", revised, []int{24, 12}, false},
		{"revised season start after beta upgrade", revised, []int{24, 12}, true},
		{"reconfirmed longer season", `{"name":"test 第2期","platform":"TV","date":"2024-01-01","eps":24}`, []int{12, 24}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/3/tv/7/season/1":
					_ = json.NewEncoder(w).Encode(weeklySeason(1, "2023-01-01", "12", "2024-01-01", "12", "2025-01-01", "12"))
				case "/v0/search/subjects":
					switch hits.Add(1) {
					case 1:
						fmt.Fprint(w, `{"data":[
							{"name":"test 第2期","platform":"TV","date":"2024-01-01","eps":12},
							{"name":"test 第3期","platform":"TV","date":"2025-01-01","eps":12}]}`)
					case 2:
						fmt.Fprintf(w, `{"data":[%s]}`, tc.hints)
					default:
						w.WriteHeader(http.StatusServiceUnavailable)
						fmt.Fprint(w, `{}`)
					}
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(404)
				}
			})
			configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":12}]}}`)
			config.AppSettings.ReferencePriority = []string{"bangumi"}
			config.AppSettings.BangumiAPIURL = config.AppSettings.TmdbAPIURL
			build := func(s *SeasonSplitter, want ...int) {
				t.Helper()
				s.bangumiAPI = references.NewBangumiAPIClient()
				logic, err := s.GetLogicSeries(context.Background(), 7, showWithOverflow(36), nil)
				require.Nil(t, err)
				assertSeasonCounts(t, logic, want...)
			}
			build(ss, 12, 12, 12)
			h := readBoundaryHistory(t, 7)
			if tc.betaCache {
				// Beta 没有来源季号，解码后为零。即使刚写入也需要重新查询。
				for i := range h.Starts {
					h.Starts[i].SourceSeason = 0
				}
			} else {
				h.Expires = time.Now().Add(time.Hour)
			}
			require.NoError(t, writeBoundaries(boundaryPath(7), h))
			ss.GetLogicCache().Flush()
			build(ss, tc.want...)
			ss.GetLogicCache().Delete("logic_series_7")
			build(ss, tc.want...)
			build(&SeasonSplitter{upstreamTMDB: ss.upstreamTMDB, cureTMDb: ss.cureTMDb}, tc.want...)
		})
	}
}
