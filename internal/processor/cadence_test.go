package processor

import (
	"context"
	"curetmdbanime/internal/collection"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnalyzeEpisodeCadence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dates []string
		want  episodeCadence
	}{
		{"weekly", []string{"2024-01-01", "2024-01-08", "2024-01-15", "2024-01-22"}, episodeCadence{dated: 4, medianDays: 7, continuity: 1}},
		{"hiatus", []string{"2024-01-01", "2024-01-08", "2024-01-15", "2025-01-01"}, episodeCadence{dated: 4, medianDays: 7, continuity: 2.0 / 3, hiatus: 1}},
		{"missing and invalid", []string{"", "not-a-date", "2024-02-30", "2024-01-01"}, episodeCadence{dated: 1, missing: 3}},
		{"irregular", []string{"2024-01-01", "2024-01-08", "2024-01-15", "2024-02-04"}, episodeCadence{dated: 4, medianDays: 7, continuity: 2.0 / 3, irregular: 1}},
		{"batch", []string{"2024-01-01", "2024-01-01", "2024-01-01"}, episodeCadence{dated: 3, sameDay: 2}},
		{"even median", []string{"2024-01-01", "2024-01-08", "2024-01-17"}, episodeCadence{dated: 3, medianDays: 8, continuity: 1}},
		{"empty", nil, episodeCadence{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var episodes []map[string]any
			for _, date := range tc.dates {
				episodes = append(episodes, map[string]any{"air_date": date})
			}
			got := analyzeEpisodeCadence(datedEpisodes(episodes))
			got.gaps = nil
			require.Equal(t, tc.want, got)
		})
	}
}

func TestCadencePreservesBreakLocations(t *testing.T) {
	c := analyzeEpisodeCadence(datedEpisodes([]map[string]any{
		{"air_date": "2024-01-01"}, {"air_date": "2024-01-08"}, {"air_date": "2024-02-05"},
		{"air_date": "2024-03-11"}, {"air_date": "2024-03-18"}, {"air_date": "2024-03-25"},
		{}, {"air_date": "2025-03-25"},
	}))
	require.Equal(t, []int{0, 7, 28, 35, 7, 7, 0, 0}, c.gaps)
	require.False(t, c.longGap(c.gaps[2]))
	require.True(t, c.longGap(c.gaps[3]))
	require.Equal(t, 1, c.hiatus)
}

func TestCrossSeasonSameDayDifferentIDs(t *testing.T) {
	first, second := rawTestSeason(1, 3), rawTestSeason(2, 1)
	original := first["episodes"].([]map[string]any)[2]
	original["id"] = 31
	duplicate := second["episodes"].([]map[string]any)[0]
	duplicate["id"] = 32
	duplicate["air_date"] = original["air_date"]
	duplicate["overview"] = "补充简介"

	result := RemoveDuplicateEpisodes([]map[string]any{first, second})
	require.Len(t, result, 1)
	episodes := getEpisodesAsMapSlice(result[0]["episodes"])
	require.Len(t, episodes, 3)
	require.Equal(t, 31, episodes[2]["id"])
	require.Equal(t, 1, episodes[2]["season_number"])
	require.Equal(t, 3, episodes[2]["episode_number"])
	require.Equal(t, "补充简介", episodes[2]["overview"])
}

func TestCrossSeasonDoubleReleaseAndUnknownDates(t *testing.T) {
	first, second := rawTestSeason(1, 4), rawTestSeason(2, 5)
	for _, season := range []map[string]any{first, second} {
		episodes := getEpisodesAsMapSlice(season["episodes"])
		episodes[1]["air_date"] = episodes[0]["air_date"]
		episodes[2]["air_date"] = "2024-02-30"
		delete(episodes[3], "air_date")
	}
	later := getEpisodesAsMapSlice(second["episodes"])
	later[1]["overview"] = "连播第二集"
	later[4]["air_date"] = later[0]["air_date"]
	result := RemoveDuplicateEpisodes([]map[string]any{first, second})
	require.Len(t, result, 2)
	kept := getEpisodesAsMapSlice(result[0]["episodes"])
	require.Len(t, kept, 4)
	require.NotContains(t, kept[0], "overview")
	require.Equal(t, "连播第二集", kept[1]["overview"])
	require.NotContains(t, kept[1], "id")
	require.Equal(t, later[2:], getEpisodesAsMapSlice(result[1]["episodes"]))
}

func TestFlattenAndSortEpisodesDeterministicTiesAndMissing(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		first := map[string]any{"season_number": float64(1), "episodes": []map[string]any{
			{"episode_number": 3, "air_date": ""}, {"episode_number": 2, "air_date": "2024-01-01"}, {"episode_number": 1, "air_date": "2024-01-01"},
		}}
		second := map[string]any{"season_number": 2, "episodes": []map[string]any{
			{"episode_number": 2, "air_date": "invalid"}, {"episode_number": 1, "air_date": "2024-01-01"},
		}}
		seasons := []map[string]any{first, second}
		if reverse {
			seasons[0], seasons[1] = seasons[1], seasons[0]
		}
		episodes := flattenAndSortEpisodes(datedSeasons(seasons))
		var slots []string
		for _, ep := range episodes {
			slots = append(slots, fmt.Sprintf("%d/%d", collection.GetInt(ep.raw, "season_number"), collection.GetInt(ep.raw, "episode_number")))
		}
		require.Equal(t, []string{"1/1", "1/2", "2/1", "1/3", "2/2"}, slots)
	}
}

func TestCadenceDiagnosticsDoNotCreateBoundariesOrRequests(t *testing.T) {
	var requests atomic.Int32
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		require.Equal(t, "/3/tv/7/season/1", r.URL.Path)
		season := rawTestSeason(1, 10)
		episodes := season["episodes"].([]map[string]any)
		dates := []string{"2024-01-01", "2024-01-08", "2024-01-15", "2024-01-22", "2025-01-01", "2025-01-08", "2025-01-15", "2025-01-22", "", "invalid"}
		for i, date := range dates {
			episodes[i]["air_date"] = date
		}
		_ = json.NewEncoder(w).Encode(season)
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":8}]}}`)
	logic, err := ss.GetLogicSeries(context.Background(), 7, originalTestShow(), nil)
	require.Nil(t, err)
	require.Len(t, logic.Seasons, 1)
	require.Len(t, logic.Seasons[0].EpisodesMap, 10)
	require.EqualValues(t, 1, requests.Load())
	for order := 1; order <= 10; order++ {
		require.Equal(t, order, logic.Seasons[0].EpisodesMap[order].EpisodeNum())
	}
}

func TestTimelineDateWindowAndUnknownTail(t *testing.T) {
	timeline := seasonTimeline{episodes: datedEpisodes([]map[string]any{
		{"air_date": "1969-12-31"}, {"air_date": "1970-01-01"},
		{"air_date": "2024-02-29"}, {"air_date": "2024-02-30"}, {},
	})}
	require.Equal(t, -1, timeline.matchDate("1970-01-01", -1))
	require.Equal(t, 1, timeline.matchDate("1970-01-01", 1))
	require.Equal(t, 2, timeline.matchDate("2024-03-01", -1))
	require.Equal(t, -1, timeline.matchDate("2024-02-30", 3))
	from, to := timeline.dateRange()
	require.Equal(t, "1969-12-31", from)
	require.Equal(t, "2024-02-29", to)
	require.Equal(t, 1, analyzeEpisodeCadence(timeline.episodes).gaps[1])
}
