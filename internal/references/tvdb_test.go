package references

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/net"
)

func TestTVDBClientGetSeriesEpisodes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login":
			if r.Method != http.MethodPost {
				t.Errorf("login method = %s, want POST", r.Method)
			}
			w.Write([]byte(`{"data":{"token":"test-token"}}`))
		case "/series/456/episodes/official/eng":
			if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
				t.Errorf("authorization = %q, want Bearer test-token", got)
			}
			if got := r.URL.Query().Get("page"); got != "0" {
				t.Errorf("page = %q, want 0", got)
			}
			w.Write([]byte(`{"data":{"series":{"id":456},"episodes":[{"id":1,"name":"One","seasonNumber":1,"number":1},{"id":2,"name":"Two","seasonNumber":1,"number":2},{"id":3,"name":"Three","seasonNumber":2,"number":1}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	original := config.AppSettings
	config.AppSettings.TVDBAPIKey = "test-key"
	config.AppSettings.TVDBAPIURL = server.URL
	defer func() { config.AppSettings = original }()

	entry, err := NewTVDBClient().GetSeriesEpisodes(context.Background(), 456)
	if err != nil {
		t.Fatalf("GetSeasonInfo() error = %v", err)
	}
	if entry == nil || len(entry.Seasons) != 2 {
		t.Fatalf("GetSeasonInfo() = %#v, want two seasons", entry)
	}
	if entry.Seasons[0].EpisodeCount != 2 || entry.Seasons[1].EpisodeCount != 1 {
		t.Fatalf("episode counts = %d, %d; want 2, 1", entry.Seasons[0].EpisodeCount, entry.Seasons[1].EpisodeCount)
	}
}

func configureTVDBTestClient(t *testing.T, server *httptest.Server) *TVDBClient {
	t.Helper()
	original := config.AppSettings
	config.AppSettings.TVDBAPIKey = "test-key"
	config.AppSettings.TVDBAPIURL = server.URL
	t.Cleanup(func() { config.AppSettings = original })
	return NewTVDBClient()
}

func TestTVDBClientGetSeriesEpisodesPaginatesAndDeduplicates(t *testing.T) {
	var pagesMu sync.Mutex
	pages := make(map[string]int)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/login" {
			w.Write([]byte(`{"data":{"token":"test-token"}}`))
			return
		}
		if r.URL.Path != "/series/456/episodes/official/eng" {
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		pagesMu.Lock()
		pages[page]++
		pagesMu.Unlock()
		switch page {
		case "0":
			// 使用同源绝对链接验证仅接受配置的来源，
			// 同时保留全部分页查询参数。
			fmt.Fprintf(w, `{"data":{"name":"Paged","episodes":[{"id":1,"seasonNumber":1,"number":1},{"id":2,"seasonNumber":1,"number":3},{"id":10,"seasonNumber":0,"number":1},{"id":11,"seasonNumber":1,"number":0}]},"links":{"next":%q}}`, server.URL+"/series/456/episodes/official/eng?page=1")
		case "1":
			w.Write([]byte(`{"data":{"episodes":[{"id":2,"seasonNumber":1,"number":3},{"id":3,"seasonNumber":1,"number":4},{"id":4,"seasonNumber":2,"number":1}]},"links":{"next":null}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	entry, err := configureTVDBTestClient(t, server).GetSeriesEpisodes(context.Background(), 456)
	if err != nil {
		t.Fatalf("GetSeriesEpisodes() error = %v", err)
	}
	if entry == nil || len(entry.Seasons) != 2 {
		t.Fatalf("entry = %#v, want two seasons", entry)
	}
	if entry.Seasons[0].SeasonNumber != 1 || entry.Seasons[0].EpisodeCount != 4 {
		t.Fatalf("season 1 = %#v, want highest unique episode number 4", entry.Seasons[0])
	}
	if entry.Seasons[1].SeasonNumber != 2 || entry.Seasons[1].EpisodeCount != 1 {
		t.Fatalf("season 2 = %#v, want one episode", entry.Seasons[1])
	}
	pagesMu.Lock()
	defer pagesMu.Unlock()
	if pages["0"] != 1 || pages["1"] != 1 {
		t.Fatalf("pages requested = %#v, want one request for pages 0 and 1", pages)
	}
}

func TestTVDBNestedPaginationWithMalformedRows(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			fmt.Fprint(w, `{"data":{"token":"test-token"}}`)
			return
		}
		switch r.URL.Query().Get("page") {
		case "0":
			fmt.Fprint(w, `{"data":{"episodes":[null,7,{"seasonNumber":"1","number":100},
				{"seasonNumber":1,"number":1,"id":"missing","aired":"2025-01-01"},
				{"seasonNumber":1,"number":2,"id":11}],"links":{"next":1,"Next":null}}}`)
		case "1":
			fmt.Fprint(w, `{"links":null,"data":{"links":{"next":2},"episodes":[
				{"seasonNumber":1,"number":1,"aired":"2025-02-01"},
				{"seasonNumber":1,"number":50,"id":11},
				{"seasonNumber":1,"number":5}]}}`)
		default:
			t.Errorf("unexpected page: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	entry, err := configureTVDBTestClient(t, server).GetSeriesEpisodes(t.Context(), 456)
	if err != nil || entry == nil || len(entry.Seasons) != 1 {
		t.Fatalf("series = %+v, error = %v", entry, err)
	}
	if season := entry.Seasons[0]; season.FirstAirDate != "2025-01-01" || season.EpisodeCount != 5 {
		t.Fatalf("expected first valid episode and max nonduplicate number, got %+v", season)
	}
}

func TestTVDBPaginationUsesExactFieldNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			fmt.Fprint(w, `{"data":{"token":"test-token"}}`)
			return
		}
		switch r.URL.Query().Get("page") {
		case "0":
			fmt.Fprint(w, `{"data":{"episodes":[{"seasonNumber":1,"number":1,"Number":99,"aired":"2025-01-01"}],
				"Episodes":[]},"links":{"next":1},"Links":null}`)
		case "1":
			fmt.Fprint(w, `{"data":{"episodes":[7,{"seasonNumber":1,"number":3,"Number":99}],
				"links":{"next":2},"Links":null}}`)
		case "2":
			fmt.Fprint(w, `{"data":{"episodes":[{"seasonNumber":1,"number":5,"Number":99}]},"Data":null}`)
		default:
			t.Errorf("unexpected page: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	entry, err := configureTVDBTestClient(t, server).GetSeriesEpisodes(t.Context(), 456)
	if err != nil || entry == nil || len(entry.Seasons) != 1 {
		t.Fatalf("series = %+v, error = %v", entry, err)
	}
	if season := entry.Seasons[0]; season.FirstAirDate != "2025-01-01" || season.EpisodeCount != 5 {
		t.Fatalf("expected first episode and all three pages, got %+v", season)
	}
}

func TestTVDBSupplementBudgetLoginPaginationAndCache(t *testing.T) {
	var logins, pages atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			logins.Add(1)
			w.Write([]byte(`{"data":{"token":"test-token"}}`))
			return
		}
		pages.Add(1)
		switch r.URL.Query().Get("page") {
		case "0":
			w.Write([]byte(`{"data":{"episodes":[
 				{"seasonNumber":1,"number":5,"aired":"2026-02-02"},
 				{"seasonNumber":2,"number":3,"aired":"2026-04-03"},
 				{"seasonNumber":3,"number":1,"aired":null}
 			]},"links":{"next":1}}`))
		case "1":
			w.Write([]byte(`{"data":{"episodes":[
 				{"seasonNumber":1,"number":1,"aired":"2026-01-05"},
 				{"seasonNumber":3,"number":2,"aired":"2026-07-10"}
 			]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := configureTVDBTestClient(t, server)
	primary := net.WithMetadataBudget(context.Background())
	cold, cancel := net.WithSupplementBudget(primary)
	defer cancel()
	if entry, err := client.GetSeriesEpisodes(cold, 456); entry != nil || !net.IsMetadataBusy(err) || !net.SupplementExhausted(cold) {
		t.Fatalf("login and first page should exhaust budget: entry=%v, err=%v", entry, err)
	}
	if client.CachedSeriesEpisodes(456) != nil || logins.Load() != 1 || pages.Load() != 1 {
		t.Fatalf("incomplete pagination cached or retried: logins=%d pages=%d", logins.Load(), pages.Load())
	}
	warm, stop := net.WithSupplementBudget(primary)
	defer stop()
	entry, err := client.GetSeriesEpisodes(warm, 456)
	if err != nil || entry == nil || !net.SupplementExhausted(warm) {
		t.Fatalf("two pages with cached token: entry=%v, err=%v", entry, err)
	}
	if s := entry.Season(1); s == nil || !s.HasFirstEpisode || s.FirstAirDate != "2026-01-05" || s.EpisodeCount != 5 {
		t.Fatalf("episode 1 on later page: %+v", s)
	}
	if s := entry.Season(2); s == nil || s.HasFirstEpisode || s.FirstAirDate != "" || s.EpisodeCount != 3 {
		t.Fatalf("missing episode 1: %+v", s)
	}
	if s := entry.Season(3); s == nil || !s.HasFirstEpisode || s.FirstAirDate != "" || s.EpisodeCount != 2 {
		t.Fatalf("episode 1 without air date: %+v", s)
	}
	if cached, err := client.GetSeriesEpisodes(warm, 456); err != nil || cached == nil || client.CachedSeriesEpisodes(456) == nil {
		t.Fatalf("cache unavailable after budget exhaustion: entry=%v, err=%v", cached, err)
	}
	if logins.Load() != 1 || pages.Load() != 3 {
		t.Fatalf("unexpected requests: logins=%d pages=%d", logins.Load(), pages.Load())
	}
}

func TestTVDBSupplementTokenWaitHonorsDeadline(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			close(started)
			<-release
			w.Write([]byte(`{"data":{"token":"test-token"}}`))
			return
		}
		w.Write([]byte(`{"data":{"episodes":[{"seasonNumber":1,"number":1}]}}`))
	}))
	defer server.Close()
	client := configureTVDBTestClient(t, server)
	primary := net.WithMetadataBudget(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := client.GetSeriesEpisodes(primary, 456)
		first <- err
	}()
	defer func() {
		close(release)
		if err := <-first; err != nil {
			t.Errorf("primary login: %v", err)
		}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("primary login did not start")
	}
	parent, cancel := context.WithTimeout(primary, 20*time.Millisecond)
	defer cancel()
	ctx, stop := net.WithSupplementBudget(parent)
	defer stop()
	second := make(chan error, 1)
	go func() {
		_, err := client.GetSeriesEpisodes(ctx, 789)
		second <- err
	}()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) || !net.SupplementExhausted(ctx) {
			t.Fatalf("token wait: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supplement blocked on primary login after deadline")
	}
}

func TestTVDBClientDoesNotCacheIncompletePagination(t *testing.T) {
	var pageCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login":
			w.Write([]byte(`{"data":{"token":"test-token"}}`))
		case "/series/456/episodes/official/eng":
			atomic.AddInt32(&pageCalls, 1)
			if r.URL.Query().Get("page") == "0" {
				w.Write([]byte(`{"data":{"episodes":[{"id":1,"seasonNumber":1,"number":1}]},"links":{"next":"/series/456/episodes/official/eng?page=1"}}`))
				return
			}
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte(`{"message":"temporary failure"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := configureTVDBTestClient(t, server)

	for attempt := 0; attempt < 2; attempt++ {
		if _, err := client.GetSeriesEpisodes(context.Background(), 456); err == nil {
			t.Fatal("GetSeriesEpisodes() unexpectedly succeeded")
		}
	}
	if got := atomic.LoadInt32(&pageCalls); got != 4 {
		t.Fatalf("episode page calls = %d, want 4; failed result was cached", got)
	}
}

func TestTVDBClientRejectsPaginationCyclesAndPageBound(t *testing.T) {
	t.Run("cycle", func(t *testing.T) {
		var calls int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/login" {
				w.Write([]byte(`{"data":{"token":"test-token"}}`))
				return
			}
			atomic.AddInt32(&calls, 1)
			next := "/series/456/episodes/official/eng?page=1"
			if r.URL.Query().Get("page") == "1" {
				next = "/series/456/episodes/official/eng?page=0"
			}
			fmt.Fprintf(w, `{"data":{"episodes":[{"id":%s,"seasonNumber":1,"number":1}]},"links":{"next":%q}}`, r.URL.Query().Get("page"), next)
		}))
		defer server.Close()
		if _, err := configureTVDBTestClient(t, server).GetSeriesEpisodes(context.Background(), 456); err == nil {
			t.Fatal("cycle unexpectedly succeeded")
		}
		if got := atomic.LoadInt32(&calls); got != 2 {
			t.Fatalf("cycle requests = %d, want 2", got)
		}
	})

	t.Run("page bound", func(t *testing.T) {
		var calls int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/login" {
				w.Write([]byte(`{"data":{"token":"test-token"}}`))
				return
			}
			atomic.AddInt32(&calls, 1)
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			fmt.Fprintf(w, `{"data":{"episodes":[{"id":%d,"seasonNumber":1,"number":%d}]},"links":{"next":%q}}`, page+1, page+1, "/series/456/episodes/official/eng?page="+strconv.Itoa(page+1))
		}))
		defer server.Close()
		if _, err := configureTVDBTestClient(t, server).GetSeriesEpisodes(context.Background(), 456); err == nil {
			t.Fatal("unbounded pagination unexpectedly succeeded")
		}
		if got := atomic.LoadInt32(&calls); got != TVDBMaxEpisodePages {
			t.Fatalf("bounded requests = %d, want %d", got, TVDBMaxEpisodePages)
		}
	})
}

func TestTVDBClientRejectsMalformedPaginationResponse(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "missing data", body: `{"links":{"next":null}}`},
		{name: "missing episodes", body: `{"data":{},"links":{"next":null}}`},
		{name: "null episodes", body: `{"data":{"episodes":null}}`},
		{name: "invalid episodes", body: `{"data":{"episodes":{}}}`},
		{name: "invalid nested links", body: `{"data":{"episodes":[],"links":[]}}`},
		{name: "external next", body: `{"data":{"episodes":[]},"links":{"next":"https://external.invalid/series/456/episodes/official/eng?page=1"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/login" {
					w.Write([]byte(`{"data":{"token":"test-token"}}`))
					return
				}
				w.Write([]byte(tt.body))
			}))
			defer server.Close()
			if _, err := configureTVDBTestClient(t, server).GetSeriesEpisodes(context.Background(), 456); err == nil {
				t.Fatal("malformed response unexpectedly succeeded")
			}
		})
	}
}

func TestTVDBClientCancellationIsNotCached(t *testing.T) {
	var calls int32
	started := make(chan struct{})
	var startedOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/login" {
			w.Write([]byte(`{"data":{"token":"test-token"}}`))
			return
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			startedOnce.Do(func() { close(started) })
			<-r.Context().Done()
			return
		}
		w.Write([]byte(`{"data":{"episodes":[{"id":1,"seasonNumber":1,"number":1}]}}`))
	}))
	defer server.Close()
	client := configureTVDBTestClient(t, server)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := client.GetSeriesEpisodes(ctx, 456)
		errCh <- err
	}()
	<-started
	cancel()
	if err := <-errCh; err == nil {
		t.Fatal("canceled GetSeriesEpisodes() unexpectedly succeeded")
	}
	if entry, err := client.GetSeriesEpisodes(context.Background(), 456); err != nil || entry == nil {
		t.Fatalf("retry after cancellation = %#v, %v; canceled result was cached", entry, err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("episode calls = %d, want 2", got)
	}
}
