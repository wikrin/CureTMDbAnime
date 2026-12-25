package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/references"
	"github.com/stretchr/testify/require"
)

func weeklySeason(n int, starts ...string) map[string]any {
	raw := rawTestSeason(n, 0)
	var eps []map[string]any
	for i := 0; i < len(starts); i += 2 {
		first, err := time.Parse(time.DateOnly, starts[i])
		if err != nil {
			panic(err)
		}
		count, err := strconv.Atoi(starts[i+1])
		if err != nil {
			panic(err)
		}
		for j := range count {
			eps = append(eps, map[string]any{"season_number": n, "episode_number": len(eps) + 1, "air_date": first.AddDate(0, 0, j*7).Format(time.DateOnly)})
		}
	}
	raw["episodes"] = eps
	return raw
}

func showWithOverflow(count int) map[string]any {
	show := originalTestShow()
	show["origin_country"] = []string{"JP"}
	show["genres"] = []any{map[string]any{"id": float64(16)}}
	show["external_ids"] = map[string]any{"tvdb_id": float64(456)}
	show["seasons"] = []any{map[string]any{"season_number": 1, "episode_count": count, "air_date": "2024-01-01"}}
	return show
}

func assertSeasonCounts(t *testing.T, logic *model.LogicSeries, want ...int) {
	t.Helper()
	require.NotNil(t, logic)
	require.Len(t, logic.Seasons, len(want))
	orig := 0
	for i, count := range want {
		s := logic.Seasons[i]
		require.Equal(t, i+1, s.SeasonNumber)
		require.Len(t, s.EpisodesMap, count)
		for j := 1; j <= count; j++ {
			orig++
			ep := s.EpisodesMap[j]
			require.NotNil(t, ep)
			require.Equal(t, orig, ep.EpisodeNum())
		}
	}
}

func TestSupplementTVDBMultipleSeasons(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seasons []int
		starts  []string
		total   int
		want    []int
	}{
		{"same coverage and future slots", []int{24, 24, 24, 12}, nil, 60, []int{24, 24, 12}},
		{"three missing seasons", []int{24, 24, 12, 12, 24}, nil, 96, []int{24, 24, 12, 12, 24}},
		{"different season numbering", []int{12, 12, 24, 12}, nil, 60, []int{24, 24, 12}},
		{"misaligned date wins", []int{25, 24, 12}, []string{"", "", "2024-12-02"}, 60, []int{24, 24, 12}},
		{"mismatch no date", []int{25, 24, 12}, nil, 60, []int{24, 36}},
		{"only one released", []int{24, 24, 12}, []string{"", "", "2024-12-02"}, 49, []int{24, 24, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/3/tv/7/season/1":
					_ = json.NewEncoder(w).Encode(weeklySeason(1, "2024-01-01", fmt.Sprint(tc.total)))
				case "/login":
					requests.Add(1)
					fmt.Fprint(w, `{"data":{"token":"test"}}`)
				case "/series/456/episodes/official/eng":
					requests.Add(1)
					var records []map[string]any
					for i, count := range tc.seasons {
						first := map[string]any{"seasonNumber": i + 1, "number": 1}
						if tc.starts != nil {
							first["aired"] = tc.starts[i]
						}
						records = append(records, first, map[string]any{"seasonNumber": i + 1, "number": count})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"episodes": records}})
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(404)
				}
			})
			configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":24},{"season_number":2,"episode_count":24}]}}`)
			config.AppSettings.TVDBAPIURL = config.AppSettings.TmdbAPIURL
			config.AppSettings.BangumiAPIURL = config.AppSettings.TmdbAPIURL
			config.AppSettings.TVDBAPIKey = "test"
			config.AppSettings.ReferencePriority = []string{"tvdb", "bangumi"}
			ss.tvdbAPI = references.NewTVDBClient()
			ss.bangumiAPI = references.NewBangumiAPIClient()
			show := showWithOverflow(tc.total)
			if tc.total == 49 { // A small, continuous overflow only uses existing cached evidence.
				_, err := ss.tvdbAPI.GetSeriesEpisodes(context.Background(), 456)
				require.NoError(t, err)
			}
			logic, err := ss.GetLogicSeries(context.Background(), 7, show, nil)
			require.Nil(t, err)
			assertSeasonCounts(t, logic, tc.want...)
			require.EqualValues(t, 2, requests.Load())
			require.Same(t, logic, ss.MappingSnapshot(7))
		})
	}
}

func TestBangumiConfirmsOverflowPosition(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		want        []int
	}{
		{"season after two more episodes", "test 第2期", []int{14, 12}},
		{"same season second cour", "test 第1期 第2クール", []int{26}},
		{"skip unrelated title", "test side story 第2期", []int{26}},
		{"do not skip a season", "test 第3期", []int{26}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/3/tv/7/season/1":
					_ = json.NewEncoder(w).Encode(weeklySeason(1, "2024-01-01", "14", "2025-01-01", "12"))
				case "/v0/search/subjects":
					hits.Add(1)
					fmt.Fprintf(w, `{"total":1,"data":[{"id":3,"type":2,"name":%q,"platform":"TV","date":"2025-01-01","eps":12}]}`, tc.title)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(404)
				}
			})
			configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":12}]}}`)
			config.AppSettings.ReferencePriority = []string{"bangumi"}
			config.AppSettings.BangumiAPIURL = config.AppSettings.TmdbAPIURL
			ss.bangumiAPI = references.NewBangumiAPIClient()
			logic, err := ss.GetLogicSeries(context.Background(), 7, showWithOverflow(26), nil)
			require.Nil(t, err)
			assertSeasonCounts(t, logic, tc.want...)
			require.EqualValues(t, 1, hits.Load())
		})
	}
}

func TestLocalBoundaryEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		counts       []int
		raw          map[string]any
		want         []int
	}{
		{"historical season gap", "curetmdb", []int{24, 24}, weeklySeason(1, "2023-10-22", "24", "2025-01-10", "24", "2026-10-02", "12", "2027-04-02", "12"), []int{24, 24, 24}},
		{"single release after historical gap", "curetmdb", []int{24, 24}, weeklySeason(1, "2023-10-22", "24", "2025-01-10", "24", "2026-10-02", "1"), []int{24, 24, 1}},
		{"no history for production delay", "curetmdb", []int{12}, weeklySeason(1, "2024-01-01", "12", "2025-01-01", "12"), []int{24}},
		{"estimated 12 is not a boundary", "bangumi", []int{12}, weeklySeason(1, "2024-01-01", "12", "2025-01-01", "3"), []int{15}},
		{"unreported TVDB episodes", "tvdb", []int{8}, weeklySeason(1, "2026-11-06", "10"), []int{10}},
		{"empty future season", "curetmdb", []int{12, 12, 12}, weeklySeason(1, "2024-01-01", "15"), []int{12, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(tc.raw) })
			entry := &model.SeriesEntry{}
			for i, count := range tc.counts {
				entry.Seasons = append(entry.Seasons, &model.SeasonEntry{SeasonNumber: i + 1, EpisodeCount: count, EpisodeCountEstimated: tc.source == "bangumi"})
			}
			result, err := ss.buildLogicSeries(context.Background(), 7, model.TVShow{ID: 7, NumberOfSeasons: 1}, &seriesReference{entry, tc.source}, nil)
			require.NoError(t, err)
			assertSeasonCounts(t, result.logic, tc.want...)
		})
	}
}

func TestUncoveredOriginalSeasonSurvivesRename(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3/tv/7/season/2" {
			_ = json.NewEncoder(w).Encode(weeklySeason(2, "2024-01-15", "1"))
			return
		}
		_ = json.NewEncoder(w).Encode(weeklySeason(1, "2024-01-01", "2"))
	})
	configureSplitterReference(t, ss, `{"7":{"name":"renamed","seasons":[{"season_number":1,"episode_count":2}]}}`)
	show := originalTestShow()
	show["number_of_seasons"] = 2
	show["seasons"] = []any{map[string]any{"season_number": 1, "episode_count": 2}, map[string]any{"season_number": 2, "episode_count": 1}}
	logic, err := ss.GetLogicSeries(context.Background(), 7, show, nil)
	require.Nil(t, err)
	require.Equal(t, "renamed", *logic.Name)
	require.Len(t, logic.Seasons, 2)
	require.Equal(t, 2, logic.SeasonInfo(2).EpisodesMap[1].SeasonNum())
}
