package processor

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"curetmdbanime/internal/model"
	"github.com/stretchr/testify/require"
)

func TestOverflowLogExcludesExplicitIncludes(t *testing.T) {
	for _, includes := range []bool{false, true} {
		t.Run(map[bool]string{false: "普通溢出", true: "显式引用"}[includes], func(t *testing.T) {
			ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(rawTestSeason(1, 10))
			})
			entry := &model.SeriesEntry{Seasons: []*model.SeasonEntry{{SeasonNumber: 1, EpisodeCount: 8}}}
			if includes {
				one, other := 1, 99
				entry.Seasons[0].Include = []*model.IncludeEntry{
					{Order: 1, SeasonNumber: &one, EpisodeNumber: &one, Count: 1, Type: "tv"},
					{Order: 2, SeasonNumber: &one, EpisodeNumber: &one, TMDBID: &other, Count: 1, Type: "tv"},
				}
			}
			vote := 8.0
			result, err := ss.buildLogicSeries(context.Background(), 7, model.TVShow{VoteAverage: &vote, NumberOfSeasons: 1}, &seriesReference{entry, "curetmdb"}, nil)
			require.NoError(t, err)
			logic := result.logic
			require.Len(t, logic.Seasons, 1)
			require.Equal(t, 1, logic.Seasons[0].SeasonNumber)
			episodes := logic.Seasons[0].EpisodesMap
			wantCount := 10
			if includes {
				wantCount = 11
			}
			require.Len(t, episodes, wantCount)
			for order := 1; order <= wantCount; order++ {
				mapping := episodes[order]
				require.NotNil(t, mapping)
				require.Equal(t, "tv", mapping.Type)
				require.Equal(t, 1, mapping.SeasonNum())
				if includes && order == 2 {
					require.NotNil(t, mapping.TMDBID)
					require.Equal(t, 99, *mapping.TMDBID)
					require.Equal(t, 1, mapping.EpisodeNum())
					continue
				}
				if mapping.TMDBID != nil {
					require.Equal(t, 7, *mapping.TMDBID)
				}
				wantEpisode := order
				if includes && order > 2 {
					wantEpisode--
				}
				require.Equal(t, wantEpisode, mapping.EpisodeNum())
			}
		})
	}
}
