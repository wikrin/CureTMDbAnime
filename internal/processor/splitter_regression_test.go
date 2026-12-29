package processor

import (
	"context"
	"curetmdbanime/internal/references"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/model"
	"github.com/stretchr/testify/require"
)

func splitterTestServer(t *testing.T, handler http.HandlerFunc) *SeasonSplitter {
	t.Helper()
	old := config.AppSettings
	server := httptest.NewServer(handler)
	config.AppSettings.TmdbAPIURL = server.URL
	config.AppSettings.Proxy = ""
	t.Cleanup(func() { config.AppSettings = old; server.Close() })
	return &SeasonSplitter{upstreamTMDB: &UpstreamTMDB{httpClient: server.Client()}}
}

func rawTestSeason(number, count int) map[string]any {
	episodes := make([]map[string]any, 0, count)
	for i := 1; i <= count; i++ {
		episodes = append(episodes, map[string]any{"season_number": number, "episode_number": i, "air_date": fmt.Sprintf("2024-01-%02d", i), "name": fmt.Sprintf("episode %d", i)})
	}
	return map[string]any{"season_number": number, "episodes": episodes}
}

func TestBuildLogicSeriesReferenceBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		raw                   int
		numbers, counts, want []int
	}{
		{"single overflow", 10, []int{1}, []int{8}, []int{10}},
		{"exact", 24, []int{1, 2}, []int{12, 12}, []int{12, 12}},
		{"final overflow", 36, []int{1, 2}, []int{12, 12}, []int{12, 24}},
		{"gapped references", 36, []int{1, 3}, []int{12, 12}, []int{12, 24}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/3/tv/7/season/1", r.URL.Path)
				_ = json.NewEncoder(w).Encode(rawTestSeason(1, tc.raw))
			})
			entry := &model.SeriesEntry{}
			for i, n := range tc.numbers {
				entry.Seasons = append(entry.Seasons, &model.SeasonEntry{SeasonNumber: n, EpisodeCount: tc.counts[i]})
			}
			vote := 8.0
			result, err := ss.buildLogicSeries(context.Background(), 7, model.TVShow{VoteAverage: &vote, NumberOfSeasons: 1}, &seriesReference{entry, "curetmdb"}, url.Values{})
			require.NoError(t, err)
			logic := result.logic
			require.Len(t, logic.Seasons, len(tc.want))
			for i, n := range tc.numbers {
				require.Equal(t, n, logic.Seasons[i].SeasonNumber)
				require.Len(t, logic.Seasons[i].EpisodesMap, tc.want[i])
			}
		})
	}
}

func TestBuildLogicSeriesPreservesExplicitIncludes(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/7/season/0":
			season := rawTestSeason(0, 1)
			delete(season["episodes"].([]map[string]any)[0], "season_number")
			season["episodes"].([]map[string]any)[0]["still_path"] = "/special.jpg"
			_ = json.NewEncoder(w).Encode(season)
		case "/3/tv/7/season/1":
			season := rawTestSeason(1, 2)
			season["episodes"].([]map[string]any)[0]["still_path"] = "/local.jpg"
			_ = json.NewEncoder(w).Encode(season)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	zero, one, other := 0, 1, 99
	entry := &model.SeriesEntry{Seasons: []*model.SeasonEntry{
		{SeasonNumber: 1, EpisodeCount: 1, Include: []*model.IncludeEntry{{Order: 1, EpisodeNumber: &one, SeasonNumber: &zero, Count: 1, Type: "tv"}}},
		{SeasonNumber: 2, EpisodeCount: 1, Include: []*model.IncludeEntry{{Order: 1, EpisodeNumber: &one, SeasonNumber: &one, TMDBID: &other, Count: 1, Type: "tv"}}},
		{SeasonNumber: 4, EpisodeCount: 1},
	}}
	poster := "/show.jpg"
	result, err := ss.buildLogicSeries(context.Background(), 7, model.TVShow{PosterPath: &poster, NumberOfSeasons: 1}, &seriesReference{entry, "curetmdb"}, url.Values{})
	require.NoError(t, err)
	logic := result.logic
	require.Len(t, logic.Seasons, 3)
	require.Equal(t, 0, logic.Seasons[0].EpisodesMap[1].SeasonNum())
	require.Equal(t, "/special.jpg", *logic.Seasons[0].PosterPath)
	require.Equal(t, 99, *logic.Seasons[1].EpisodesMap[1].TMDBID)
	require.Equal(t, poster, *logic.Seasons[1].PosterPath)
	require.Empty(t, *logic.Seasons[1].AirDate)
	require.Equal(t, "/local.jpg", *logic.Seasons[2].PosterPath)
	require.Equal(t, "2024-01-01", *logic.Seasons[2].AirDate)
	require.Len(t, logic.Seasons[2].EpisodesMap, 2)
	require.Equal(t, 2, logic.Seasons[2].EpisodesMap[2].EpisodeNum())
}

func configureSplitterReference(t *testing.T, ss *SeasonSplitter, data string) {
	t.Helper()
	config.AppSettings.CureSource = ""
	config.AppSettings.DataDir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(config.AppSettings.DataDir, "curetmdb.json"), []byte(data), 0600))
	ss.cureTMDb = references.NewCureTMDb()
}

func originalTestShow() map[string]any {
	return map[string]any{"id": 7, "name": "test", "original_name": "test", "first_air_date": "2024-01-01", "vote_average": 8.0, "number_of_seasons": 1, "seasons": []any{map[string]any{"season_number": 1, "episode_count": 10, "air_date": "2024-01-01"}}}
}

type incompleteReferenceFixture struct {
	ss       *SeasonSplitter
	original map[string]any
	mode     atomic.Int32 // 0 为明确无匹配，1 为资料不足，2 为真实请求失败。
	searches atomic.Int32
}

func newIncompleteReferenceFixture(t *testing.T) *incompleteReferenceFixture {
	t.Helper()
	f := &incompleteReferenceFixture{original: originalTestShow()}
	f.ss = splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/search/subjects":
			f.searches.Add(1)
			switch f.mode.Load() {
			case 0:
				fmt.Fprint(w, `{"data":[]}`)
			case 1:
				fmt.Fprint(w, `{"data":[{"id":1}]}`)
			default:
				w.WriteHeader(503)
				fmt.Fprint(w, `{"error":"temporary"}`)
			}
		case "/v0/subjects/1/subjects":
			fmt.Fprint(w, `[{"id":2,"relation":"续集"}]`)
		case "/v0/subjects/2/subjects":
			fmt.Fprint(w, `[]`)
		case "/v0/subjects/1":
			fmt.Fprint(w, `{"name":"test","eps":12}`)
		case "/v0/subjects/2":
			fmt.Fprint(w, `{"name":"test Final Season","eps":0}`)
		case "/v0/episodes":
			fmt.Fprint(w, `{"data":[]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(404)
		}
	})
	configureSplitterReference(t, f.ss, `{}`)
	config.AppSettings.ReferencePriority = []string{"bangumi"}
	config.AppSettings.BangumiAPIURL = config.AppSettings.TmdbAPIURL
	f.ss.bangumiAPI = references.NewBangumiAPIClient()
	f.original["origin_country"] = []string{"JP"}
	f.original["genres"] = []any{map[string]any{"id": float64(16)}}
	return f
}

func TestIncompleteBuildUsesOnlyUnexpiredCompleteResults(t *testing.T) {
	for _, previous := range []string{"none", "original", "virtual"} {
		t.Run(previous, func(t *testing.T) {
			f := newIncompleteReferenceFixture(t)
			ss := f.ss
			key := "logic_series_7"
			var want *model.LogicSeries
			ss.GetLogicCache()
			if previous == "original" {
				logic, err := ss.GetLogicSeries(t.Context(), 7, f.original, nil)
				require.Nil(t, err)
				require.Nil(t, logic)
				ss.logicCache.Delete(key)
			} else if previous == "virtual" {
				want = &model.LogicSeries{Seasons: []*model.LogicSeason{{SeasonNumber: 3, EpisodesMap: map[int]*model.EpisodeMap{1: {Type: "tv"}}}}}
				ss.lastGoodCache.SetDefault(key, want)
			}
			_, deadline, _ := ss.lastGoodCache.GetWithExpiration(key)
			f.mode.Store(1)
			before := f.searches.Load()
			for range 3 {
				logic, err := ss.GetLogicSeries(t.Context(), 7, f.original, nil)
				require.Same(t, want, logic)
				if previous == "original" {
					require.Nil(t, err, "只有有效的完整原始结果才允许回退")
				} else {
					require.NotNil(t, err)
					require.Equal(t, http.StatusServiceUnavailable, err.Code)
					require.True(t, references.IsIncompleteReference(err))
				}
				_, found := ss.CachedLogicSeries(7)
				require.False(t, found, "临时回退不能缓存成无需修正")
				require.Same(t, want, ss.MappingSnapshot(7))
			}
			require.Equal(t, before+1, f.searches.Load(), "等待重试期间不应重新查询参照")
			_, after, _ := ss.lastGoodCache.GetWithExpiration(key)
			require.Equal(t, deadline, after, "回退不得延长完整结果的有效期")

			if previous != "none" {
				old, _ := ss.lastGoodCache.Get(key)
				ss.lastGoodCache.Set(key, old, time.Nanosecond)
				require.Eventually(t, func() bool { _, ok := ss.lastGoodCache.Get(key); return !ok }, time.Second, time.Millisecond)
				logic, err := ss.GetLogicSeries(t.Context(), 7, f.original, nil)
				require.Nil(t, logic, "等待重试期间也不能使用已到期的快照")
				require.NotNil(t, err)
				require.Equal(t, 503, err.Code)
				require.Equal(t, before+1, f.searches.Load())
			}

			// 重试间隔结束后，明确无匹配的完整检查可以恢复正常缓存。
			cached, _, _ := ss.incompleteCache.GetWithExpiration(key)
			ss.incompleteCache.Set(key, cached, time.Nanosecond)
			require.Eventually(t, func() bool { _, ok := ss.incompleteCache.Get(key); return !ok }, time.Second, time.Millisecond)
			f.mode.Store(0)
			logic, err := ss.GetLogicSeries(t.Context(), 7, f.original, nil)
			require.Nil(t, err)
			require.Nil(t, logic)
			_, found := ss.CachedLogicSeries(7)
			require.True(t, found)
			require.Equal(t, before+2, f.searches.Load())
		})
	}
}

func TestIncompleteBuildCooldownSharesConcurrentRequests(t *testing.T) {
	f := newIncompleteReferenceFixture(t)
	f.mode.Store(1)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logic, err := f.ss.GetLogicSeries(t.Context(), 7, f.original, nil)
			if logic != nil || err == nil || err.Code != 503 {
				t.Errorf("unexpected incomplete result: %v, %v", logic, err)
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, f.searches.Load())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.ss.GetLogicSeries(ctx, 7, f.original, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCompleteOriginalDoesNotHideRealSourceFailure(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprint("mixed=", mixed), func(t *testing.T) {
			f := newIncompleteReferenceFixture(t)
			_, err := f.ss.GetLogicSeries(t.Context(), 7, f.original, nil)
			require.Nil(t, err)
			f.ss.logicCache.Delete("logic_series_7")
			if mixed {
				f.mode.Store(1)
				require.NoError(t, os.WriteFile(filepath.Join(config.AppSettings.DataDir, "curetmdb.json"), []byte(`{"7":{"seasons":false}}`), 0600))
				f.ss.cureTMDb = references.NewCureTMDb()
			} else {
				f.mode.Store(2)
			}
			for range 2 {
				logic, err := f.ss.GetLogicSeries(t.Context(), 7, f.original, nil)
				require.Nil(t, logic)
				require.NotNil(t, err)
				require.False(t, references.IsIncompleteReference(err))
				require.Equal(t, 500, err.Code)
			}
			require.EqualValues(t, 3, f.searches.Load(), "真实请求失败不进入资料不足的等待缓存")
		})
	}
}

func TestGetLogicSeriesSingleflightCancellation(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(rawTestSeason(1, 10))
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":8}]}}`)
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan *model.ServiceError, 1)
	go func() { _, err := ss.GetLogicSeries(firstCtx, 7, originalTestShow(), url.Values{}); firstDone <- err }()
	<-started
	var wg sync.WaitGroup
	results := make(chan *model.LogicSeries, 24)
	errs := make(chan *model.ServiceError, 24)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logic, err := ss.GetLogicSeries(context.Background(), 7, originalTestShow(), url.Values{})
			results <- logic
			errs <- err
		}()
	}
	cancelFirst()
	select {
	case err := <-firstDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("first caller did not cancel independently")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ss.GetLogicSeries(cancelled, 7, originalTestShow(), nil)
	require.ErrorIs(t, err, context.Canceled)
	close(release)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		require.Nil(t, err)
	}
	var first *model.LogicSeries
	for logic := range results {
		require.NotNil(t, logic)
		if first == nil {
			first = logic
		}
		require.Same(t, first, logic)
	}
	require.EqualValues(t, 1, calls.Load())
}

type deadlineTransport struct {
	base     http.RoundTripper
	deadline chan time.Duration
}

func (d deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	deadline, ok := r.Context().Deadline()
	if !ok {
		return nil, errors.New("build has no deadline")
	}
	d.deadline <- time.Until(deadline)
	return d.base.RoundTrip(r)
}

func TestGetLogicSeriesDetachedBoundedContext(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(rawTestSeason(1, 10)) })
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":8}]}}`)
	durations := make(chan time.Duration, 1)
	ss.upstreamTMDB.httpClient.Transport = deadlineTransport{base: ss.upstreamTMDB.httpClient.Transport, deadline: durations}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	logic, err := ss.GetLogicSeries(ctx, 7, originalTestShow(), url.Values{})
	require.Nil(t, err)
	require.NotNil(t, logic)
	duration := <-durations
	require.Greater(t, duration, 29*time.Second)
	require.LessOrEqual(t, duration, 30*time.Second)
}

func TestGetLogicSeriesDirectConstructionConcurrentInit(t *testing.T) {
	ss := &SeasonSplitter{}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ss.GetLogicSeries(context.Background(), 7, nil, nil)
			if err != nil {
				t.Error(err)
			}
			if ss.GetLogicCache() == nil {
				t.Error("cache was not initialized")
			}
		}()
	}
	wg.Wait()
}

func TestGetLogicSeriesCachesCheckedUnmodifiedOnly(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected upstream request: %s", r.URL.Path) })
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":10}]}}`)
	logic, err := ss.GetLogicSeries(context.Background(), 7, nil, nil)
	require.Nil(t, err)
	require.Nil(t, logic)
	_, found := ss.CachedLogicSeries(7)
	require.False(t, found, "unchecked must stay distinct from unmodified")
	logic, err = ss.GetLogicSeries(context.Background(), 7, originalTestShow(), url.Values{})
	require.Nil(t, err)
	require.Nil(t, logic)
	logic, found = ss.CachedLogicSeries(7)
	require.True(t, found)
	require.Nil(t, logic)
	// 缓存过期前，即使新输入格式错误，也不能触发重复的参照检查。
	_, err = ss.GetLogicSeries(context.Background(), 7, map[string]any{"id": "invalid"}, nil)
	require.Nil(t, err)
}

func TestGetLogicSeriesReferenceFailureNotNegativeCached(t *testing.T) {
	var calls atomic.Int32
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporary"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	configureSplitterReference(t, ss, `{}`)
	config.AppSettings.ReferencePriority = []string{"bangumi"}
	config.AppSettings.BangumiAPIURL = config.AppSettings.TmdbAPIURL + "/"
	ss.bangumiAPI = references.NewBangumiAPIClient()
	original := originalTestShow()
	original["origin_country"] = []string{"JP"}
	original["genres"] = []any{map[string]any{"id": float64(16)}}
	_, err := ss.GetLogicSeries(context.Background(), 7, original, nil)
	require.NotNil(t, err)
	_, found := ss.CachedLogicSeries(7)
	require.False(t, found)
	logic, err := ss.GetLogicSeries(context.Background(), 7, original, nil)
	require.Nil(t, err)
	require.Nil(t, logic)
	_, found = ss.CachedLogicSeries(7)
	require.True(t, found)
	require.EqualValues(t, 2, calls.Load())
}

func TestGetLogicSeriesKeepsSnapshotOnInvalidOfflineRules(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(rawTestSeason(1, 10))
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":8}]}}`)
	good, err := ss.GetLogicSeries(t.Context(), 7, originalTestShow(), nil)
	require.Nil(t, err)
	require.NotNil(t, good)

	// 模拟规则和分季缓存过期后重新读取损坏的本地文件。
	ss.GetLogicCache().Delete("logic_series_7")
	path := filepath.Join(config.AppSettings.DataDir, "curetmdb.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"7":{"seasons":false}}`), 0600))
	ss.cureTMDb = references.NewCureTMDb()
	logic, err := ss.GetLogicSeries(t.Context(), 7, originalTestShow(), nil)
	require.NotNil(t, err)
	require.Same(t, good, logic)
	require.Same(t, good, ss.MappingSnapshot(7))
	_, found := ss.CachedLogicSeries(7)
	require.False(t, found)

	// 合法空规则允许在下次请求时重新确认无需修正。
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0600))
	logic, err = ss.GetLogicSeries(t.Context(), 7, originalTestShow(), nil)
	require.Nil(t, err)
	require.Nil(t, logic)
	_, found = ss.CachedLogicSeries(7)
	require.True(t, found)
}

func TestGetLogicSeriesRejectsPartialBuildAndRetainsGoodSnapshot(t *testing.T) {
	var fail atomic.Bool
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3/tv/7/season/2" {
			if fail.Load() {
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"status_message":"temporary"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(rawTestSeason(2, 0))
			return
		}
		_ = json.NewEncoder(w).Encode(rawTestSeason(1, 10))
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":8}]}}`)
	original := originalTestShow()
	original["number_of_seasons"] = 2
	fail.Store(true)
	logic, err := ss.GetLogicSeries(context.Background(), 7, original, nil)
	require.NotNil(t, err)
	require.Nil(t, logic)
	_, found := ss.CachedLogicSeries(7)
	require.False(t, found, "partial build must not be cached")
	fail.Store(false)
	good, err := ss.GetLogicSeries(context.Background(), 7, original, nil)
	require.Nil(t, err)
	require.NotNil(t, good)
	ss.GetLogicCache().Delete("logic_series_7")
	fail.Store(true)
	logic, err = ss.GetLogicSeries(context.Background(), 7, original, nil)
	require.NotNil(t, err)
	require.Same(t, good, logic, "failed refresh should retain last complete mapping")
	_, found = ss.CachedLogicSeries(7)
	require.False(t, found, "failed refresh must remain retryable")
	require.Same(t, good, ss.MappingSnapshot(7), "mapping endpoint must expose the snapshot used by metadata responses")
	// 当前缓存过期或被删除，不能使已返回的快照失效。
	require.Len(t, good.Seasons[0].EpisodesMap, 10)
	ss.lastGoodCache.Delete("logic_series_7")
	logic, err = ss.GetLogicSeries(context.Background(), 7, original, nil)
	require.NotNil(t, err)
	require.Nil(t, logic, "stale fallback is bounded")
	require.Nil(t, ss.MappingSnapshot(7), "mapping endpoint must respect the same stale lifetime")
}

func TestCrossShowSpecialSkipsLocalSeasonZero(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/3/tv/7/season/1" {
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(rawTestSeason(1, 1))
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":2,
		"include":[{"order":1,"tmdbid":99,"season_number":0,"episode_number":1}]}]}}`)
	logic, err := ss.GetLogicSeries(t.Context(), 7, originalTestShow(), nil)
	require.Nil(t, err)
	season := logic.SeasonInfo(1)
	require.Len(t, season.EpisodesMap, 2)
	require.Equal(t, 99, *season.EpisodesMap[1].TMDBID)
	require.Equal(t, 0, season.EpisodesMap[1].SeasonNum())
	require.Equal(t, 1, season.EpisodesMap[2].SeasonNum())
}

func TestBuildLogicSeriesRejectsRequiredSpecialFailure(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3/tv/7/season/0" {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_ = json.NewEncoder(w).Encode(rawTestSeason(1, 10))
	})
	zero, one := 0, 1
	vote := 8.0
	entry := &model.SeriesEntry{Seasons: []*model.SeasonEntry{{SeasonNumber: 1, EpisodeCount: 8, Include: []*model.IncludeEntry{{Order: 1, Count: 1, SeasonNumber: &zero, EpisodeNumber: &one, Type: "tv"}}}}}
	result, err := ss.buildLogicSeries(context.Background(), 7, model.TVShow{NumberOfSeasons: 1, VoteAverage: &vote}, &seriesReference{entry, "curetmdb"}, nil)
	require.Error(t, err)
	require.Nil(t, result)
	require.Empty(t, ss.upstreamTMDB.seasons.items, "特别篇失败时应丢弃已下载的正片")
}

func TestGetLogicSeriesHonorsIncludesWithMatchingCounts(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(rawTestSeason(1, 1)) })
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":10,"include":[{"order":1,"season_number":1,"episode_number":1,"count":1}]}]}}`)
	logic, err := ss.GetLogicSeries(context.Background(), 7, originalTestShow(), nil)
	require.Nil(t, err)
	require.NotNil(t, logic)
	require.Equal(t, 1, logic.Seasons[0].EpisodesMap[1].EpisodeNum())
	require.Len(t, logic.Seasons[0].EpisodesMap, 1, "included local episode must not be consumed again")
}
