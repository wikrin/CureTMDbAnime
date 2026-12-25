package service

import (
	"context"
	"curetmdbanime/internal/model"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/processor"
	"github.com/stretchr/testify/require"
)

func TestTVServiceSummarizesSeasonsWithoutAirDate(t *testing.T) {
	logic := &model.LogicSeries{}
	logic.AddSeason(nil, nil, 1, map[int]*model.EpisodeMap{1: {Type: "tv"}}, nil)
	show, err := new(TVService).applyTVLogicAndTransform(7, map[string]any{"id": 7}, logic)
	require.Nil(t, err)
	require.Equal(t, 1, show.NumberOfSeasons)
	require.Equal(t, 1, show.NumberOfEpisodes)
	require.Nil(t, show.Seasons[0].AirDate)
}

func TestTVServiceReusesCheckedUnmodified(t *testing.T) {
	old := config.AppSettings
	var tvRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3/tv/987654" {
			tvRequests.Add(1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"season_number": 1, "episode_number": 1, "episodes": []any{}})
	}))
	defer server.Close()
	defer func() { config.AppSettings = old }()
	config.AppSettings.TmdbAPIURL = server.URL
	config.AppSettings.CureSource = ""
	config.AppSettings.DataDir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(config.AppSettings.DataDir, "curetmdb.json"), []byte(`{}`), 0600))
	splitter := processor.GetSeasonSplitterInstance()
	splitter.GetLogicCache().Flush()
	defer splitter.GetLogicCache().Flush()
	logic, err := splitter.GetLogicSeries(context.Background(), 987654, map[string]any{"id": 987654}, url.Values{})
	require.Nil(t, err)
	require.Nil(t, logic)
	svc := &TVService{splitter: splitter, upstream: processor.NewUpstreamTMDB()}
	_, err = svc.GetSeasonDetail(context.Background(), 987654, 1, url.Values{})
	require.Nil(t, err)
	_, err = svc.GetEpisodeDetail(context.Background(), 987654, 1, 1, url.Values{})
	require.Nil(t, err)
	require.Zero(t, tvRequests.Load(), "a checked negative should bypass loading TV details")
}

func TestTVServiceUsesSnapshotAcrossCacheExpiryAndCrossShowIncludes(t *testing.T) {
	old := config.AppSettings
	defer func() { config.AppSettings = old }()
	splitter := processor.GetSeasonSplitterInstance()
	splitter.GetLogicCache().Flush()
	defer splitter.GetLogicCache().Flush()
	number, one, other := 1, 1, 99
	logic := &model.LogicSeries{Seasons: []*model.LogicSeason{{SeasonNumber: 3, EpisodesMap: map[int]*model.EpisodeMap{
		1: {Type: "tv", SeasonNumber: &number, EpisodeNumber: &one},
		2: {Type: "tv", TMDBID: &other, SeasonNumber: &number, EpisodeNumber: &one},
	}}}}
	splitter.GetLogicCache().SetDefault("logic_series_987654", logic)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 在组装响应期间使当前缓存过期。
		splitter.GetLogicCache().Delete("logic_series_987654")
		name := "local"
		if strings.Contains(r.URL.Path, "/tv/99/") {
			name = "cross show"
		}
		if strings.Contains(r.URL.Path, "/episode/") {
			_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "season_number": 1, "episode_number": 1})
			return
		}
		if !strings.Contains(r.URL.Path, "/season/") {
			t.Errorf("unexpected TV reload %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"season_number": 1, "episodes": []any{map[string]any{"name": name, "season_number": 1, "episode_number": 1}}})
	}))
	defer server.Close()
	config.AppSettings.TmdbAPIURL = server.URL
	svc := &TVService{splitter: splitter, upstream: processor.NewUpstreamTMDB()}
	snapshot, err := svc.ensureLogicLoaded(context.Background(), 987654, url.Values{})
	require.Nil(t, err)
	require.Same(t, logic, snapshot)
	season, err := svc.GetSeasonDetail(context.Background(), 987654, 3, url.Values{})
	require.Nil(t, err)
	require.Len(t, season.Episodes, 2)
	require.Equal(t, "local", *season.Episodes[0].Name)
	require.Equal(t, "cross show", *season.Episodes[1].Name)
	require.Len(t, snapshot.Seasons[0].EpisodesMap, 2)
	require.Equal(t, model.IntPair{Season: 3, Episode: 1}, snapshot.OrgMap(987654)[model.IntPair{Season: 1, Episode: 1}])
	splitter.GetLogicCache().SetDefault("logic_series_987654", logic)
	episode, err := svc.GetEpisodeDetail(context.Background(), 987654, 3, 2, url.Values{})
	require.Nil(t, err)
	require.Equal(t, "cross show", *episode.Name)
	require.Equal(t, 3, episode.SeasonNumber)
	require.Equal(t, 2, episode.EpisodeNumber)
}

func TestTVServiceRejectsPartialLogicalSeason(t *testing.T) {
	old := config.AppSettings
	defer func() { config.AppSettings = old }()
	splitter := processor.GetSeasonSplitterInstance()
	splitter.GetLogicCache().Flush()
	defer splitter.GetLogicCache().Flush()
	one, two := 1, 2
	logic := &model.LogicSeries{Seasons: []*model.LogicSeason{{SeasonNumber: 3, EpisodesMap: map[int]*model.EpisodeMap{
		1: {Type: "tv", SeasonNumber: &one, EpisodeNumber: &one}, 2: {Type: "tv", SeasonNumber: &two, EpisodeNumber: &one},
	}}}}
	splitter.GetLogicCache().SetDefault("logic_series_987654", logic)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/season/2") {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		require.True(t, strings.HasSuffix(r.URL.Path, "/season/1"), "must not silently fallback to a different season")
		_ = json.NewEncoder(w).Encode(map[string]any{"season_number": 1, "episodes": []any{map[string]any{"season_number": 1, "episode_number": 1}}})
	}))
	defer server.Close()
	config.AppSettings.TmdbAPIURL = server.URL
	svc := &TVService{splitter: splitter, upstream: processor.NewUpstreamTMDB()}
	season, err := svc.GetSeasonDetail(context.Background(), 987654, 3, url.Values{})
	require.NotNil(t, err)
	require.Nil(t, season)
}

func TestVirtualSeasonStopsRemainingSourcesOnFailure(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 12)
	stopped := make(chan struct{}, 12)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/3/tv/7/season/1" {
			for range 3 {
				select {
				case <-started:
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"status_message":"missing first season"}`)
			return
		}
		started <- struct{}{}
		<-r.Context().Done()
		stopped <- struct{}{}
	}))
	defer server.Close()
	old := config.AppSettings.TmdbAPIURL
	defer func() { config.AppSettings.TmdbAPIURL = old }()
	config.AppSettings.TmdbAPIURL = server.URL
	svc := TVService{upstream: processor.NewUpstreamTMDB()}
	one := 1
	mappings := make(map[int]*model.EpisodeMap)
	for i := 1; i <= 12; i++ {
		mappings[i] = &model.EpisodeMap{Type: "tv", SeasonNumber: &i, EpisodeNumber: &one}
	}
	logic := &model.LogicSeries{Seasons: []*model.LogicSeason{{SeasonNumber: 3, EpisodesMap: mappings}}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	season, err := svc.fetchAndMergeLogicSeasonEpisodes(ctx, 7, 3, nil, logic)
	require.Nil(t, season)
	require.ErrorContains(t, err, "missing first season")
	require.EqualValues(t, 4, calls.Load())
	for range 3 {
		select {
		case <-stopped:
		case <-ctx.Done():
			t.Fatal("outstanding requests still active")
		}
	}
}

func TestVirtualSeasonDecodesOnlyMappedEpisodes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/7/season/0":
			// 未映射的集包含无法转换为 Episode 的字段。
			fmt.Fprint(w, `{"episodes":[{"episode_number":1,"runtime":{}},
				{"id":42,"episode_number":9,"guest_stars":[{"name":"guest"}]}]}`)
		case "/3/movie/19":
			fmt.Fprint(w, `{"id":19,"title":"movie","release_date":"2020-01-01"}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer server.Close()
	old := config.AppSettings.TmdbAPIURL
	defer func() { config.AppSettings.TmdbAPIURL = old }()
	config.AppSettings.TmdbAPIURL = server.URL
	svc := TVService{upstream: processor.NewUpstreamTMDB()}
	zero, nine, movie := 0, 9, 19
	logic := &model.LogicSeries{Seasons: []*model.LogicSeason{{SeasonNumber: 3, EpisodesMap: map[int]*model.EpisodeMap{
		1: {Type: "movie", TMDBID: &movie},
		2: {Type: "tv", SeasonNumber: &zero, EpisodeNumber: &nine},
		3: {Type: "tv", SeasonNumber: &zero, EpisodeNumber: &nine},
	}}}}
	season, err := svc.fetchAndMergeLogicSeasonEpisodes(t.Context(), 7, 3, nil, logic)
	require.NoError(t, err)
	require.Len(t, season.Episodes, 3)
	require.Equal(t, "movie", *season.Episodes[0].Name)
	require.Equal(t, "2020-01-01", *season.Episodes[0].AirDate)
	for i, episode := range season.Episodes[1:] {
		require.Equal(t, 42, episode.ID)
		require.Equal(t, i+2, episode.EpisodeNumber)
		require.Equal(t, 3, episode.SeasonNumber)
		require.Equal(t, []any{map[string]any{"name": "guest"}}, episode.Other["guest_stars"])
	}
}
