package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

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
			logic, err := ss.buildLogicSeries(context.Background(), 7, model.TVShow{VoteAverage: &vote, NumberOfSeasons: 1}, entry, url.Values{})
			require.NoError(t, err)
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
			_ = json.NewEncoder(w).Encode(rawTestSeason(0, 1))
		case "/3/tv/7/season/1":
			_ = json.NewEncoder(w).Encode(rawTestSeason(1, 2))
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
	vote := 8.0
	logic, err := ss.buildLogicSeries(context.Background(), 7, model.TVShow{VoteAverage: &vote, NumberOfSeasons: 1}, entry, url.Values{})
	require.NoError(t, err)
	require.Len(t, logic.Seasons, 3)
	require.Equal(t, 0, logic.Seasons[0].EpisodesMap[1].SeasonNum())
	require.Equal(t, 99, *logic.Seasons[1].EpisodesMap[1].TMDBID)
	require.Len(t, logic.Seasons[2].EpisodesMap, 2)
	require.Equal(t, 2, logic.Seasons[2].EpisodesMap[2].EpisodeNum())
}
