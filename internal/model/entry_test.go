package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMissingEpisodesCountsDistinctIncludes(t *testing.T) {
	season := SeasonEntry{EpisodeCount: 6}
	require.Equal(t, []int{1, 2, 3, 4, 5, 6}, season.MissingEpisodes())
	season.Include = []*IncludeEntry{{Order: 2, Count: 2}, {Order: 3, Count: 2}}
	require.Equal(t, []int{1, 5, 6}, season.MissingEpisodes())
	season.Include = append(season.Include, &IncludeEntry{Order: 9, Count: 1}, &IncludeEntry{Order: 0, Count: 1})
	require.Equal(t, []int{1}, season.MissingEpisodes())
	season.EpisodeCount = 4
	require.Equal(t, []int{}, season.MissingEpisodes())
	season.EpisodeCount = 0
	require.Equal(t, []int{}, season.MissingEpisodes())
}
