package service

import (
	"context"
	"curetmdbanime/internal/model"
	"encoding/json"
	"errors"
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
	"curetmdbanime/internal/net"
	"curetmdbanime/internal/processor"
	"curetmdbanime/internal/references"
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

type fixedSeasonLogic struct {
	logic *model.LogicSeries
	err   *model.ServiceError
}

func (f fixedSeasonLogic) CachedLogicSeries(int) (*model.LogicSeries, bool) { return nil, false }

func (f fixedSeasonLogic) GetLogicSeries(context.Context, int, map[string]any, url.Values) (*model.LogicSeries, *model.ServiceError) {
	return f.logic, f.err
}

func TestTVServiceKeepsNumberingConsistentWhenReferenceIsIncomplete(t *testing.T) {
	for _, previous := range []string{"none", "mixed failure", "mixed busy", "confirmed original", "virtual"} {
		t.Run(previous, func(t *testing.T) {
			old := config.AppSettings
			t.Cleanup(func() { config.AppSettings = old })
			var contentRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/3/tv/7":
					fmt.Fprint(w, `{"id":7,"number_of_seasons":1,"number_of_episodes":2,"seasons":[{"season_number":1,"episode_count":2}]}`)
				case "/3/tv/7/season/1":
					contentRequests.Add(1)
					fmt.Fprint(w, `{"season_number":1,"episodes":[{"id":101,"season_number":1,"episode_number":1},{"id":102,"season_number":1,"episode_number":2}]}`)
				case "/3/tv/7/season/1/episode/1", "/3/tv/7/season/1/episode/2":
					contentRequests.Add(1)
					number := 1
					if strings.HasSuffix(r.URL.Path, "/2") {
						number = 2
					}
					fmt.Fprintf(w, `{"id":%d,"season_number":1,"episode_number":%d}`, 100+number, number)
				default:
					t.Errorf("unexpected upstream request: %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			config.AppSettings.TmdbAPIURL = server.URL
			config.AppSettings.Proxy = ""
			provider := fixedSeasonLogic{err: model.NewServiceError(503, "资料不足", references.ErrIncompleteReference)}
			seasonNumber, wantID := 1, 101
			switch previous {
			case "mixed failure":
				provider.err = model.NewServiceError(500, "来源失败", errors.Join(references.ErrIncompleteReference, errors.New("HTTP 503")))
			case "mixed busy":
				provider.err = model.NewServiceError(500, "来源失败", errors.Join(references.ErrIncompleteReference, net.ErrMetadataBusy))
			case "confirmed original":
				provider.err = nil // 分季器已验证完整原始结果仍有效。
			case "virtual":
				one, two := 1, 2
				provider.logic = &model.LogicSeries{}
				provider.logic.AddSeason(nil, nil, 3, map[int]*model.EpisodeMap{1: {Type: "tv", SeasonNumber: &one, EpisodeNumber: &two}}, nil)
				seasonNumber, wantID = 3, 102
			}
			svc := &TVService{splitter: provider, upstream: processor.NewUpstreamTMDB()}
			show, showErr := svc.GetTVDetail(t.Context(), 7, nil)
			season, seasonErr := svc.GetSeasonDetail(t.Context(), 7, seasonNumber, nil)
			episode, episodeErr := svc.GetEpisodeDetail(t.Context(), 7, seasonNumber, 1, nil)
			if previous == "none" || previous == "mixed failure" || previous == "mixed busy" {
				require.Nil(t, show)
				require.Nil(t, season)
				require.Nil(t, episode)
				for _, err := range []*model.ServiceError{showErr, seasonErr, episodeErr} {
					require.Same(t, provider.err, err)
				}
				require.Zero(t, contentRequests.Load(), "没有完整编号依据时不能读取同编号的原始内容")
				return
			}
			require.Nil(t, showErr)
			require.Nil(t, seasonErr)
			require.Nil(t, episodeErr)
			require.Equal(t, seasonNumber, show.Seasons[0].SeasonNumber)
			require.Equal(t, seasonNumber, season.SeasonNumber)
			require.Equal(t, seasonNumber, episode.SeasonNumber)
			require.Equal(t, wantID, season.Episodes[0].ID)
			require.Equal(t, wantID, episode.ID)
		})
	}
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
