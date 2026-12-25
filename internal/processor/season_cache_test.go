package processor

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSeasonCacheLimitsAndExpiry(t *testing.T) {
	var cache seasonCache
	expires := time.Now().Add(seasonTTL)
	for i := 0; i < seasonCacheEntries; i++ {
		cache.put(&seasonResponse{key: strconv.Itoa(i), size: 1, expires: expires})
	}
	first := cache.get("0")
	require.NotNil(t, first)
	cache.put(&seasonResponse{key: "extra", size: 1, expires: expires})
	require.Nil(t, cache.get("1"))
	require.Same(t, first, cache.get("0"))
	require.Equal(t, seasonCacheEntries, cache.bytes)
	first.expires = time.Now().Add(-time.Second)
	require.Nil(t, cache.get("0"))
	require.Equal(t, seasonCacheEntries-1, cache.bytes)
	cache.put(&seasonResponse{key: "large", size: seasonCacheBytes + 1, expires: expires})
	require.Nil(t, cache.get("large"))
	cache.put(&seasonResponse{key: "full", size: seasonCacheBytes, expires: expires})
	require.Len(t, cache.items, 1)
	old := cache.get("full")
	fresh := &seasonResponse{key: "full", size: 1, expires: expires.Add(time.Second)}
	cache.put(fresh)
	cache.discard(old)
	cache.put(old)
	require.Same(t, fresh, cache.get("full"))
	require.Equal(t, 1, cache.bytes)
}

func TestMappedSeasonSharesSuccessfulBuildAndIsolatesQueries(t *testing.T) {
	var calls atomic.Int32
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"season_number":1,"episodes":[{"episode_number":1,"extra":{"value":1}}]}`)
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":1}]}}`)
	params := url.Values{"language": {"ja"}, "api_key": {"first"}}
	logic, buildErr := ss.GetLogicSeries(t.Context(), 7, originalTestShow(), params)
	require.Nil(t, buildErr)
	require.NotNil(t, logic)
	u := ss.upstreamTMDB
	wanted := map[int]struct{}{1: {}}
	for _, query := range []url.Values{
		params, params,
		{"language": {"en"}, "api_key": {"first"}},
		{"language": {"ja"}, "api_key": {"second"}},
		{"language": {"ja"}, "api_key": {"first"}, "append_to_response": {"credits"}},
	} {
		episodes, err := u.GetMappedSeasonEpisodes(t.Context(), 7, 1, query, wanted)
		require.NoError(t, err)
		extra := episodes[1].Other["extra"].(map[string]any)
		require.EqualValues(t, 1, extra["value"])
		extra["value"] = 2
	}
	require.EqualValues(t, 4, calls.Load())
	_, ordinaryErr := u.GetSeasonDetail(t.Context(), 7, 1, params)
	require.Nil(t, ordinaryErr)
	ss.GetLogicCache().Delete("logic_series_7")
	_, buildErr = ss.GetLogicSeries(t.Context(), 7, originalTestShow(), params)
	require.Nil(t, buildErr)
	require.EqualValues(t, 6, calls.Load(), "普通详情和重新构建均需访问上游")
}

func TestCanceledBuildDiscardsPendingSeasons(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"season_number":1,"episodes":[{"episode_number":1}]}`)
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":1}]}}`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	u := ss.upstreamTMDB
	key := seasonURL(7, 1, nil)
	old := newSeasonResponse(key, 1, []byte(`{"episodes":[{"episode_number":2}]}`))
	u.seasons.put(old)
	result, _, err := ss.processTV(ctx, 7, originalTestShow(), nil)
	require.NoError(t, err)
	require.NotNil(t, result.pending.get(key))
	require.Same(t, old, u.seasons.get(key))
	cancel()
	require.ErrorIs(t, u.publishSeasons(ctx, result.pending), context.Canceled)
	require.Same(t, old, u.seasons.get(key))
}

func TestMappedSeasonRejectsWrongSeasonOnSharedDownload(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			fmt.Fprint(w, `{"season_number":1,"episodes":[{"episode_number":1,"id":11}]}`)
			return
		}
		fmt.Fprint(w, `{"season_number":0,"episodes":[{"episode_number":1,"id":1}]}`)
	})
	u := ss.upstreamTMDB
	ordinary := make(chan map[string]any, 1)
	go func() {
		season, err := u.GetSeasonDetail(t.Context(), 7, 0, nil)
		if err != nil {
			t.Error(err)
		}
		ordinary <- season
	}()
	<-started
	ctx := waitingContext{t.Context(), sync.OnceFunc(func() { close(release) })}
	wanted := map[int]struct{}{1: {}}
	_, err := u.GetMappedSeasonEpisodes(ctx, 7, 0, nil, wanted)
	require.ErrorContains(t, err, "unexpected season number")
	require.EqualValues(t, 1, (<-ordinary)["season_number"])
	require.Nil(t, u.seasons.get(seasonURL(7, 0, nil)))
	episodes, err := u.GetMappedSeasonEpisodes(t.Context(), 7, 0, nil, wanted)
	require.NoError(t, err)
	require.Equal(t, 1, episodes[1].ID)
	require.EqualValues(t, 2, calls.Load())
}

func TestMappedSeasonIndexesJSONNumbers(t *testing.T) {
	body := []byte(`{"season_number":1e0,"episodes":[{"episode_number":1.0,"id":1},{"episode_number":2e0},
		{"episode_number":0,"id":3},{"id":4},{"episode_number":1.5,"id":5}]}`)
	episodes, err := newSeasonResponse("season", 1, body).decode(map[int]struct{}{0: {}, 1: {}, 2: {}})
	require.NoError(t, err)
	require.Equal(t, 3, episodes[0].ID)
	require.Equal(t, 1, episodes[1].ID)
	require.Equal(t, 1, episodes[1].EpisodeNumber)
	require.Equal(t, 2, episodes[2].EpisodeNumber)
}

func TestBuildSeasonRejectsInvalidSourcesAndKeepsLastGood(t *testing.T) {
	responses := []string{
		`{"season_number":1,"episodes":[{"episode_number":1}]}`,
		`{"season_number":1,"episodes":[{"id":2}]}`,
		`{"season_number":1,"episodes":[null]}`,
		`{"season_number":1,"episodes":[{"episode_number":1},false]}`,
		`{"season_number":1,"episodes":[{"episode_number":1.5}]}`,
		`{"season_number":2,"episodes":[{"episode_number":1}]}`,
		`{"episodes":[{"episode_number":0},{"episode_number":1e0}]}`,
	}
	var calls atomic.Int32
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, responses[calls.Add(1)-1])
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":2}]}}`)
	good, err := ss.GetLogicSeries(t.Context(), 7, originalTestShow(), nil)
	require.Nil(t, err)
	require.NotNil(t, good)
	ss.GetLogicCache().Delete("logic_series_7")
	key := seasonURL(7, 1, nil)
	first := ss.upstreamTMDB.seasons.get(key)
	require.NotNil(t, first)
	for _, invalid := range responses[1 : len(responses)-1] {
		logic, err := ss.GetLogicSeries(t.Context(), 7, originalTestShow(), nil)
		require.NotNil(t, err, invalid)
		require.Same(t, good, logic)
		_, found := ss.CachedLogicSeries(7)
		require.False(t, found)
		require.Same(t, first, ss.upstreamTMDB.seasons.get(key))
	}
	refreshed, err := ss.GetLogicSeries(t.Context(), 7, originalTestShow(), nil)
	require.Nil(t, err)
	require.Len(t, refreshed.Seasons[0].EpisodesMap, 2)
	require.Equal(t, 1, refreshed.Seasons[0].EpisodesMap[1].SeasonNum())
	require.Equal(t, 0, refreshed.Seasons[0].EpisodesMap[1].EpisodeNum())
}

func TestMappedSeasonIndexesExactFieldNames(t *testing.T) {
	body := []byte(`{"SEASON_NUMBER":99,"episodes":[{"id":7,"episode_number":1,"EPISODE_NUMBER":77}],
		"Episodes":[{"id":99,"episode_number":1}]}`)
	episodes, err := newSeasonResponse("season", 1, body).decode(map[int]struct{}{1: {}})
	require.NoError(t, err)
	require.Equal(t, 7, episodes[1].ID)
	require.Equal(t, 1, episodes[1].EpisodeNumber)
	require.EqualValues(t, 77, episodes[1].Other["EPISODE_NUMBER"])
}

func TestMappedSeasonLateReaderCannotReplaceRefresh(t *testing.T) {
	var calls atomic.Int32
	allowFirst := make(chan struct{})
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-allowFirst
			fmt.Fprint(w, `{"episodes":[{"episode_number":1,"id":11}]}`)
			return
		}
		fmt.Fprint(w, `{"episodes":[{"episode_number":1,"id":21},{"episode_number":2,"id":22}]}`)
	})
	u := ss.upstreamTMDB
	fetch := func(ctx context.Context, number int) int {
		episodes, err := u.GetMappedSeasonEpisodes(ctx, 7, 1, nil, map[int]struct{}{number: {}})
		if err != nil {
			t.Error(err)
		}
		return episodes[number].ID
	}
	paused, resume := make(chan struct{}), make(chan struct{})
	old := make(chan int, 1)
	go func() {
		old <- fetch(waitingContext{t.Context(), func() {
			close(paused)
			<-resume
		}}, 1)
	}()
	<-paused
	// 普通季和虚拟季共享首次下载，后者尚未取走结果时索引已经发布。
	_, err := u.GetSeasonDetail(waitingContext{t.Context(), func() { close(allowFirst) }}, 7, 1, nil)
	first := fetch(t.Context(), 1)
	second := fetch(t.Context(), 2)
	close(resume)
	require.Equal(t, 11, <-old)
	require.Nil(t, err)
	require.Equal(t, 11, first)
	require.Equal(t, 22, second)
	require.Equal(t, 21, fetch(t.Context(), 1))
	require.EqualValues(t, 2, calls.Load())
}

func TestMappedSeasonSharesMissingEpisodeRecheck(t *testing.T) {
	var calls atomic.Int32
	var joined sync.WaitGroup
	joined.Add(2)
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		joined.Wait()
		fmt.Fprint(w, `{"episodes":[{"episode_number":2,"id":22}]}`)
	})
	u := ss.upstreamTMDB
	key := seasonURL(7, 1, nil)
	u.seasons.put(newSeasonResponse(key, 1, []byte(`{"episodes":[{"episode_number":1}]}`)))
	results := make(chan int, 2)
	for range 2 {
		go func() {
			ctx := waitingContext{t.Context(), sync.OnceFunc(joined.Done)}
			episodes, err := u.GetMappedSeasonEpisodes(ctx, 7, 1, nil, map[int]struct{}{2: {}})
			if err != nil {
				t.Error(err)
			}
			results <- episodes[2].ID
		}()
	}
	for range 2 {
		require.Equal(t, 22, <-results)
	}
	require.EqualValues(t, 1, calls.Load())
}

func TestMappedSeasonRechecksMissingEpisodeAndSkipsFailures(t *testing.T) {
	invalid := []string{`not JSON`, `null`, `{}`, `{"episodes":[]}`,
		`{"season_number":null,"episodes":[{"episode_number":1}]}`,
		`{"season_number":"1","episodes":[{"episode_number":1}]}`,
	}
	responses := append(invalid,
		`{"episodes":[{"episode_number":1}]}`,
		`{"episodes":[{"episode_number":1},{"episode_number":2}]}`,
		`{"episodes":[{"episode_number":1}]}`,
	)
	var calls atomic.Int32
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(responses) {
			t.Error("unexpected retry")
			w.WriteHeader(500)
			return
		}
		fmt.Fprint(w, responses[i])
	})
	u := ss.upstreamTMDB
	fetch := func(number int) error {
		_, err := u.GetMappedSeasonEpisodes(t.Context(), 7, 1, nil, map[int]struct{}{number: {}})
		return err
	}
	for range invalid {
		require.Error(t, fetch(1))
		require.Empty(t, u.seasons.items)
	}
	require.NoError(t, fetch(1))
	require.NoError(t, fetch(2))
	require.NoError(t, fetch(1))
	require.EqualValues(t, len(invalid)+2, calls.Load())
	require.ErrorContains(t, fetch(3), "missing mapped episode")
	require.Empty(t, u.seasons.items)
	require.EqualValues(t, len(responses), calls.Load())
}
