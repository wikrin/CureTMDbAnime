package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/processor"
	"curetmdbanime/internal/references"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestTVRequestCancellation(t *testing.T) {
	ctx, disconnect := context.WithCancel(t.Context())
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/3/tv/7", nil)
	serviceCtx, cancel := tvServiceContext(c)
	defer cancel()
	disconnect()
	require.ErrorIs(t, serviceCtx.Err(), context.Canceled)
}

func TestIncompleteReferenceResponseIncludesRetryAfter(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprint("mixed=", mixed), func(t *testing.T) {
			cause := references.ErrIncompleteReference
			status := http.StatusServiceUnavailable
			if mixed {
				cause = errors.Join(cause, errors.New("HTTP 503"))
				status = http.StatusInternalServerError
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/3/tv/7/season/1", nil)
			c.Params = gin.Params{{Key: "tmdb_id", Value: "7"}}
			handleError(c, model.NewServiceError(status, "参照不可用", cause))
			require.Equal(t, status, w.Code)
			wantRetry := "60"
			if mixed {
				wantRetry = ""
			}
			require.Equal(t, wantRetry, w.Header().Get("Retry-After"))
		})
	}
}

func TestSupplementedSeasonRoutes(t *testing.T) {
	var episodes []map[string]any
	for i, day := range []string{"2023-10-22", "2025-01-10", "2026-10-02"} {
		first, err := time.Parse(time.DateOnly, day)
		require.NoError(t, err)
		n := 24
		if i == 2 {
			n = 12
		}
		for j := range n {
			number := len(episodes) + 1
			episodes = append(episodes, map[string]any{"id": number, "season_number": 1, "episode_number": number, "name": fmt.Sprint(number), "air_date": first.AddDate(0, 0, 7*j).Format(time.DateOnly)})
		}
	}
	var seasons atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/220542":
			fmt.Fprint(w, `{"id":220542,"name":"show","number_of_seasons":1,"seasons":[{"season_number":1,"episode_count":60}],"next_episode_to_air":{"season_number":1,"episode_number":49}}`)
		case "/3/tv/220542/season/1":
			seasons.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"season_number": 1, "episodes": episodes})
		case "/3/tv/220542/season/1/episode/49":
			_ = json.NewEncoder(w).Encode(episodes[48])
		default:
			t.Errorf("unexpected origin request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	old := config.AppSettings
	defer func() { config.AppSettings = old }()
	config.AppSettings.TmdbAPIURL = server.URL
	config.AppSettings.DataDir = t.TempDir()
	config.AppSettings.CureSource = ""
	config.AppSettings.Proxy = ""
	require.NoError(t, os.WriteFile(filepath.Join(config.AppSettings.DataDir, "curetmdb.json"), []byte(`{"220542":{"seasons":[{"season_number":1,"episode_count":24},{"season_number":2,"episode_count":24}]}}`), 0600))
	splitter := processor.GetSeasonSplitterInstance()
	defer splitter.GetLogicCache().Delete("logic_series_220542")
	router := gin.New()
	RegisterTVRoutes(router.Group("/3/tv"))
	RegisterCacheRoutes(router.Group("/cache"))
	get := func(path string, target any) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, 200, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), target))
	}
	var show struct {
		Count int           `json:"number_of_seasons"`
		Total int           `json:"number_of_episodes"`
		Next  model.Episode `json:"next_episode_to_air"`
	}
	get("/3/tv/220542", &show)
	require.Equal(t, 3, show.Count)
	require.Equal(t, 60, show.Total)
	require.Equal(t, 3, show.Next.SeasonNumber)
	require.Equal(t, 1, show.Next.EpisodeNumber)
	var season model.Season
	get("/3/tv/220542/season/3", &season)
	require.Len(t, season.Episodes, 12)
	require.Equal(t, 49, season.Episodes[0].ID)
	require.Equal(t, 60, season.Episodes[11].ID)
	for _, n := range []int{1, 2} {
		var earlier model.Season
		get(fmt.Sprintf("/3/tv/220542/season/%d", n), &earlier)
		require.Len(t, earlier.Episodes, 24)
	}
	require.EqualValues(t, 1, seasons.Load())
	var episode model.Episode
	get("/3/tv/220542/season/3/episode/1", &episode)
	require.Equal(t, 49, episode.ID)
	require.Equal(t, 3, episode.SeasonNumber)
	require.Equal(t, 1, episode.EpisodeNumber)
	var mapping map[string]map[string]model.IntPair
	get("/cache/mapping/220542", &mapping)
	require.Equal(t, model.IntPair{Season: 3, Episode: 1}, mapping["1"]["49"])
}
