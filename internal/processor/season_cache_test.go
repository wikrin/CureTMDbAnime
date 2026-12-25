package processor

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSeasonCacheLimitsAndExpiry(t *testing.T) {
	var cache seasonCache
	expires := time.Now().Add(seasonTTL)
	for i := 0; i < seasonCacheEntries; i++ {
		cache.put(&seasonResponse{strconv.Itoa(i), []byte{1}, expires})
	}
	first := cache.get("0")
	require.NotNil(t, first)
	cache.put(&seasonResponse{"extra", []byte{2}, expires})
	require.Nil(t, cache.get("1"))
	require.Same(t, first, cache.get("0"))
	require.Equal(t, seasonCacheEntries, cache.bytes)
	first.expires = time.Now().Add(-time.Second)
	require.Nil(t, cache.get("0"))
	require.Equal(t, seasonCacheEntries-1, cache.bytes)
	large := make([]byte, seasonCacheBytes+1)
	cache.put(&seasonResponse{"large", large, expires})
	require.Nil(t, cache.get("large"))
	cache.put(&seasonResponse{"full", large[:seasonCacheBytes], expires})
	require.Len(t, cache.items, 1)
	old := cache.get("full")
	cache.put(&seasonResponse{"full", []byte{3}, expires.Add(time.Second)})
	cache.discard(old)
	cache.put(old)
	require.Equal(t, []byte{3}, cache.get("full").body)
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
	old := &seasonResponse{key, []byte(`{"episodes":[{"episode_number":2}]}`), time.Now().Add(seasonTTL)}
	u.seasons.put(old)
	result, err := ss.processTV(ctx, 7, originalTestShow(), nil)
	require.NoError(t, err)
	require.NotNil(t, result.pending.get(key))
	require.Same(t, old, u.seasons.get(key))
	cancel()
	require.ErrorIs(t, u.publishSeasons(ctx, result.pending), context.Canceled)
	require.Same(t, old, u.seasons.get(key))
}

func TestMappedSeasonRechecksMissingEpisodeAndSkipsFailures(t *testing.T) {
	responses := []string{`not JSON`, `null`, `{}`, `{"episodes":[]}`,
		`{"episodes":[{"episode_number":1}]}`,
		`{"episodes":[{"episode_number":1},{"episode_number":2}]}`,
		`{"episodes":[{"episode_number":1}]}`,
	}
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
	for range 4 {
		require.Error(t, fetch(1))
		require.Empty(t, u.seasons.items)
	}
	require.NoError(t, fetch(1))
	require.NoError(t, fetch(2))
	require.NoError(t, fetch(1))
	require.EqualValues(t, 6, calls.Load())
	require.ErrorContains(t, fetch(3), "missing mapped episode")
	require.Empty(t, u.seasons.items)
	require.EqualValues(t, 7, calls.Load())
}
