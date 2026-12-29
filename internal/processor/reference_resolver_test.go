package processor

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
	"curetmdbanime/internal/references"
)

func referenceTestShow(seasonCount int) model.TVShow {
	show := model.TVShow{
		Genres:        []map[string]any{{"id": float64(16)}},
		OriginCountry: []string{"JP"},
	}
	for season := 1; season <= seasonCount; season++ {
		count, airDate := 12, "2024-01-01"
		if season > 1 {
			airDate = "2024-07-01"
		}
		show.Seasons = append(show.Seasons, model.Season{SeasonNumber: season, EpisodeCount: &count, AirDate: &airDate})
	}
	return show
}

func TestResolveSeriesReferenceContinuesAfterIncompleteSource(t *testing.T) {
	for _, fallback := range []string{"complete", "empty", "failure"} {
		t.Run(fallback, func(t *testing.T) {
			want := &model.SeriesEntry{}
			var calls int
			entry, err := resolveSeriesReference(t.Context(), referenceTestShow(1), []string{"bangumi", "tvdb"},
				func(context.Context, model.TVShow) (*model.SeriesEntry, error) { return nil, nil },
				map[string]referenceSource{
					"bangumi": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
						return nil, false, references.ErrIncompleteReference
					},
					"tvdb": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
						calls++
						if fallback == "complete" {
							return want, false, nil
						}
						if fallback == "failure" {
							return nil, false, errors.New("HTTP 503")
						}
						return nil, false, nil
					},
				})
			require.Equal(t, 1, calls)
			if fallback == "complete" {
				require.NoError(t, err)
				require.Same(t, want, entry.SeriesEntry)
			} else {
				require.Nil(t, entry)
				require.ErrorIs(t, err, references.ErrIncompleteReference)
				require.Equal(t, fallback == "empty", references.IsIncompleteReference(err))
			}
		})
	}
}

func TestResolveSeriesReferenceKeepsIncompleteErrorWhenFallbackAborts(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"metadata busy", net.ErrMetadataBusy},
		{"metadata timeout", net.ErrMetadataTimeout},
		{"canceled", context.Canceled},
		{"deadline exceeded", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			entry, err := resolveSeriesReference(t.Context(), referenceTestShow(1), []string{"bangumi", "tvdb"},
				func(context.Context, model.TVShow) (*model.SeriesEntry, error) { return nil, nil },
				map[string]referenceSource{
					"bangumi": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
						calls = append(calls, "bangumi")
						return nil, false, references.ErrIncompleteReference
					},
					"tvdb": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
						calls = append(calls, "tvdb")
						return nil, false, tc.err
					},
				})
			require.Equal(t, []string{"bangumi", "tvdb"}, calls)
			require.Nil(t, entry)
			require.ErrorIs(t, err, references.ErrIncompleteReference, "提前中止也不能丢弃此前的资料不足错误")
			require.ErrorIs(t, err, tc.err)
			require.False(t, references.IsIncompleteReference(err), "混合错误不能进入纯资料不足的重试缓存")
		})
	}
}

func TestResolveSeriesReferenceKeepsCureTMDbFirst(t *testing.T) {
	show := referenceTestShow(1)
	want := &model.SeriesEntry{}
	var externalCalls int

	got, err := resolveSeriesReference(context.Background(), show, []string{"tvdb", "bangumi"},
		func(context.Context, model.TVShow) (*model.SeriesEntry, error) {
			return want, nil
		},
		map[string]referenceSource{
			"tvdb": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
				externalCalls++
				return nil, false, nil
			},
		},
	)

	require.NoError(t, err)
	require.Same(t, want, got.SeriesEntry)
	require.Equal(t, "curetmdb", got.source)
	require.Zero(t, externalCalls)
}

func TestResolveSeriesReferenceUsesConfiguredOrderAndContinuesAfterOrdinaryFailure(t *testing.T) {
	show := referenceTestShow(1)
	want := &model.SeriesEntry{}
	var calls []string

	got, err := resolveSeriesReference(context.Background(), show, []string{"bangumi", "tvdb"},
		func(context.Context, model.TVShow) (*model.SeriesEntry, error) {
			return nil, nil
		},
		map[string]referenceSource{
			"bangumi": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
				calls = append(calls, "bangumi")
				return nil, false, errors.New("temporary source failure")
			},
			"tvdb": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
				calls = append(calls, "tvdb")
				return want, false, nil
			},
		},
	)

	require.NoError(t, err)
	require.Equal(t, []string{"bangumi", "tvdb"}, calls)
	require.Same(t, want, got.SeriesEntry)
	require.Equal(t, "tvdb", got.source)
}

func TestResolveSeriesReferenceStopsOnAbortedExternalLookup(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "metadata busy", err: net.ErrMetadataBusy},
		{name: "canceled", err: context.Canceled},
		{name: "deadline exceeded", err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			show := referenceTestShow(1)
			var laterCalls int
			_, err := resolveSeriesReference(context.Background(), show, []string{"bangumi", "tvdb"},
				func(context.Context, model.TVShow) (*model.SeriesEntry, error) {
					return nil, nil
				},
				map[string]referenceSource{
					"bangumi": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
						return nil, false, tc.err
					},
					"tvdb": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
						laterCalls++
						return nil, false, nil
					},
				},
			)

			require.ErrorIs(t, err, tc.err)
			require.Zero(t, laterCalls)
		})
	}
}

func TestBangumiReferenceStopsConfiguredFallbackForSingleSeasonContinuation(t *testing.T) {
	show := referenceTestShow(2)
	var bangumiFetches, tvdbFetches int
	bangumi := bangumiReferenceSource{
		checkTwoSeasons: func(context.Context, model.TVShow) (bool, error) { return true, nil },
		fetch: func(context.Context, model.TVShow) (*model.SeriesEntry, error) {
			bangumiFetches++
			return nil, nil
		},
	}

	got, err := resolveSeriesReference(context.Background(), show, []string{"bangumi", "tvdb"},
		func(context.Context, model.TVShow) (*model.SeriesEntry, error) {
			return nil, nil
		},
		map[string]referenceSource{
			"bangumi": bangumi.lookup,
			"tvdb": func(context.Context, model.TVShow) (*model.SeriesEntry, bool, error) {
				tvdbFetches++
				return nil, false, nil
			},
		},
	)

	require.NoError(t, err)
	require.Nil(t, got)
	require.Zero(t, bangumiFetches)
	require.Zero(t, tvdbFetches)
}
