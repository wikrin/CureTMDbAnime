package model

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEpisodeIndexIsScopedToThePublishedSeries(t *testing.T) {
	var series LogicSeries
	one, two, other := 1, 2, 99
	series.AddSeason(nil, nil, 3, map[int]*EpisodeMap{
		1: {Type: "tv", SeasonNumber: &one, EpisodeNumber: &two},
		2: {Type: "tv", TMDBID: &other, SeasonNumber: &one, EpisodeNumber: &one},
		3: {Type: "movie", TMDBID: &other},
	}, nil)
	want := series.OrgMap(7)
	require.Len(t, want, 2)
	require.Equal(t, want, maps.Collect(series.EpisodeMappings(7)))
	series.IndexEpisodes(7)
	clear(series.OrgMap(7))
	require.Equal(t, want, maps.Collect(series.EpisodeMappings(7)))
	for source, target := range want {
		got, found := series.MappedEpisode(7, source)
		require.True(t, found)
		require.Equal(t, target, got)
	}
	require.Len(t, maps.Collect(series.EpisodeMappings(other)), 3)
	series.AddSeason(nil, nil, 4, map[int]*EpisodeMap{
		1: {Type: "tv", SeasonNumber: &two, EpisodeNumber: &one},
	}, nil)
	require.Len(t, maps.Collect(series.EpisodeMappings(7)), 3)
}
