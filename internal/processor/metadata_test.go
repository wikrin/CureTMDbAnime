package processor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/net"
	"curetmdbanime/internal/references"
)

func TestSeasonWorkersRespectMetadataGate(t *testing.T) {
	var calls, active atomic.Int32
	var peak int32
	var mu sync.Mutex
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		mu.Lock()
		peak = max(peak, n)
		mu.Unlock()
		time.Sleep(15 * time.Millisecond)
		fmt.Fprintf(w, `{"season_number":%s,"episodes":[]}`, filepath.Base(r.URL.Path))
	})
	ss.upstreamTMDB = NewUpstreamTMDB()
	ctx := net.WithMetadataBudget(t.Context())
	var wg sync.WaitGroup
	for id := 1; id <= 4; id++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seasons, err := ss.fetchRawSeasonsConcurrently(ctx, id, 12, nil, &seasonCache{})
			if err != nil || len(seasons) != 12 {
				t.Errorf("show %d: %d seasons, %v", id, len(seasons), err)
			}
			for i, season := range seasons {
				if season["season_number"] != float64(i+1) {
					t.Errorf("unexpected season at index %d: %v", i, season)
				}
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 48, calls.Load())
	mu.Lock()
	defer mu.Unlock()
	require.LessOrEqual(t, int(peak), net.TMDBMetadataConcurrency)
}

func TestSeasonWorkersCancelBatchOnFailure(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{}, 3)
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/3/tv/1/season/1" {
			for range 3 {
				select {
				case <-entered:
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"status_message":"failed source"}`)
			return
		}
		entered <- struct{}{}
		<-r.Context().Done()
	})
	ss.upstreamTMDB = NewUpstreamTMDB()
	ctx, cancel := context.WithTimeout(net.WithMetadataBudget(t.Context()), 2*time.Second)
	defer cancel()
	seasons, err := ss.fetchRawSeasonsConcurrently(ctx, 1, 12, nil, &seasonCache{})
	require.Nil(t, seasons)
	require.ErrorContains(t, err, "failed source")
	require.NoError(t, ctx.Err())
	require.EqualValues(t, 4, calls.Load())
}

func TestMetadataBuildActiveIntegration(t *testing.T) {
	saved := config.AppSettings
	defer func() { config.AppSettings = saved }()
	var bangumiHits, tvdbHits, seasonHits, detailHits atomic.Int32
	blockSeason := atomic.Bool{}
	seasonEntered := make(chan struct{}, 1)
	seasonRelease := make(chan struct{})
	holdEntered := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/hold":
			holdEntered <- struct{}{}
			<-r.Context().Done()
		case r.URL.Path == "/3/tv/1":
			detailHits.Add(1)
			io.WriteString(w, `{"id":1,"number_of_seasons":1}`)
		case r.URL.Path == "/3/tv/1/season/1":
			seasonHits.Add(1)
			if blockSeason.Load() {
				seasonEntered <- struct{}{}
				select {
				case <-seasonRelease:
				case <-r.Context().Done():
				}
				if r.Context().Err() != nil {
					return
				}
			}
			io.WriteString(w, `{"season_number":1,"episodes":[{"episode_number":1,"air_date":"2024-01-01"},{"episode_number":2,"air_date":"2024-01-02"},{"episode_number":3,"air_date":"2024-01-03"},{"episode_number":4,"air_date":"2024-01-04"}]}`)
		case r.URL.Path == "/v0/subjects/100":
			bangumiHits.Add(1)
			io.WriteString(w, `{"id":100,"name":"sample"}`)
		case r.URL.Path == "/login":
			tvdbHits.Add(1)
			io.WriteString(w, `{"data":{"token":"test"}}`)
		default:
			bangumiHits.Add(1)
			io.WriteString(w, `{"data":[]}`)
		}
	}))
	defer server.Close()
	config.AppSettings.Proxy = ""
	config.AppSettings.DataDir = t.TempDir()
	config.AppSettings.CureSource = ""
	config.AppSettings.TmdbAPIURL = server.URL
	config.AppSettings.BangumiAPIURL = server.URL
	config.AppSettings.TVDBAPIURL = server.URL
	config.AppSettings.TVDBAPIKey = "test"
	config.AppSettings.ReferencePriority = []string{"bangumi", "tvdb"}
	rules := `{"1":{"seasons":[{"season_number":1,"episode_count":2},{"season_number":2,"episode_count":2}]}}`
	if err := os.WriteFile(filepath.Join(config.AppSettings.DataDir, "curetmdb.json"), []byte(rules), 0600); err != nil {
		t.Fatal(err)
	}
	splitter := &SeasonSplitter{
		cureTMDb: references.NewCureTMDb(), bangumiAPI: references.NewBangumiAPIClient(), tvdbAPI: references.NewTVDBClient(),
		upstreamTMDB: NewUpstreamTMDB(), logicCache: cache.New(time.Hour, time.Minute),
	}
	original := map[string]any{
		"id": 1, "original_name": "sample", "first_air_date": "2024-01-01", "origin_country": []any{"JP"},
		"genres": []any{map[string]any{"id": float64(16)}}, "external_ids": map[string]any{"tvdb_id": 100},
		"number_of_seasons": 1, "vote_average": 8.0,
		"seasons": []any{map[string]any{"season_number": 1, "episode_count": 4, "air_date": "2024-01-01"}},
	}
	t.Run("caller cancellation stops waiting while shared build continues", func(t *testing.T) {
		blockSeason.Store(true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := splitter.GetLogicSeries(ctx, 1, original, url.Values{})
			if err == nil {
				result <- nil
			} else {
				result <- err
			}
		}()
		select {
		case <-seasonEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("metadata season request did not start")
		}
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error=%v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("build did not cancel")
		}
		if splitter.logicCache.ItemCount() != 0 {
			t.Fatal("canceled partial build was cached")
		}
		blockSeason.Store(false)
		close(seasonRelease)
	})
	t.Run("uncached construction fetches seasons and caches complete logic", func(t *testing.T) {
		logic, err := splitter.GetLogicSeries(context.Background(), 1, original, url.Values{})
		if err != nil || logic == nil || len(logic.Seasons) != 2 {
			t.Fatalf("logic=%v error=%v", logic, err)
		}
		before := seasonHits.Load()
		if _, err := splitter.GetLogicSeries(context.Background(), 1, original, url.Values{}); err != nil {
			t.Fatal(err)
		}
		if seasonHits.Load() != before {
			t.Fatal("logic cache hit issued outbound season request")
		}
	})
	occupySource := func(t *testing.T, source net.MetadataSource, limit int) {
		t.Helper()
		ctx, cancel := context.WithCancel(net.WithMetadataBudget(context.Background()))
		results := make(chan error, limit)
		for i := 0; i < limit; i++ {
			go func() {
				client := net.NewAPIClient(net.ClientOptions{MetadataSource: source})
				_, err := client.DoRequest(ctx, http.MethodGet, server.URL, "/hold", nil, nil, nil)
				results <- err
			}()
			select {
			case <-holdEntered:
			case <-time.After(3 * time.Second):
				cancel()
				t.Fatal("source did not reach concurrency limit")
			}
		}
		t.Cleanup(func() {
			cancel()
			for i := 0; i < limit; i++ {
				select {
				case <-results:
				case <-time.After(3 * time.Second):
					t.Error("held request did not cancel")
				}
			}
		})
	}
	t.Run("reference constructors gate custom hosts after reference cache", func(t *testing.T) {
		if _, err := splitter.bangumiAPI.Detail(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
		before := bangumiHits.Load()
		occupySource(t, net.MetadataSourceBangumi, 2)
		if _, err := splitter.bangumiAPI.Detail(net.WithMetadataBudget(context.Background()), 100); err != nil {
			t.Fatal("cached reference consumed admission:", err)
		}
		if bangumiHits.Load() != before {
			t.Fatal("reference cache missed")
		}
		// Bangumi 本地配额失败必须停止来源回退，不能继续登录 TVDB。
		refOriginal := maps.Clone(original)
		refOriginal["id"] = 2
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := splitter.GetLogicSeries(ctx, 2, refOriginal, url.Values{})
		if err == nil || !net.IsMetadataBusy(err) || !errors.Is(err, net.ErrMetadataTimeout) {
			t.Fatalf("error=%v", err)
		}
		if bangumiHits.Load() != before || tvdbHits.Load() != 0 {
			t.Fatal("local busy issued outbound or tried fallback")
		}
		if _, found := splitter.logicCache.Get("logic_series_2"); found {
			t.Fatal("busy build was cached")
		}
		occupySource(t, net.MetadataSourceTVDB, 2)
		tvdbCtx, cancelTVDB := context.WithTimeout(net.WithMetadataBudget(context.Background()), 50*time.Millisecond)
		defer cancelTVDB()
		if _, err := splitter.tvdbAPI.GetSeriesEpisodes(tvdbCtx, 100); !net.IsMetadataBusy(err) {
			t.Fatalf("TVDB constructor missing source: %v", err)
		}
		if tvdbHits.Load() != 0 {
			t.Fatal("TVDB login bypassed admission")
		}
	})
	t.Run("busy season construction leaves original TV detail available", func(t *testing.T) {
		occupySource(t, net.MetadataSourceTMDB, 4)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		splitter.logicCache.Delete("logic_series_1")
		_, err := splitter.GetLogicSeries(ctx, 1, original, url.Values{})
		if err == nil || !net.IsMetadataBusy(err) {
			t.Fatalf("build season bypassed admission: %v", err)
		}
		if splitter.logicCache.ItemCount() != 0 {
			t.Fatal("busy season build was cached")
		}
		detail, se := splitter.upstreamTMDB.GetTVDetail(context.Background(), 1, url.Values{})
		if se != nil || detail == nil || detailHits.Load() != 1 {
			t.Fatalf("original detail blocked: %v", se)
		}
	})
}
