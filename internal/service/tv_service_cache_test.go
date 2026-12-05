package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/processor"
	"github.com/stretchr/testify/require"
)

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
