package references

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"curetmdbanime/internal/net"
)

func TestBangumiSeasonHintsSearchWindow(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v0/search/subjects" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		var query struct {
			Keyword string
			Filter  struct {
				Type  []int
				Dates []string `json:"air_date"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
			t.Error(err)
		}
		if query.Keyword != "ShowA" || !slices.Equal(query.Filter.Type, []int{2}) ||
			!slices.Equal(query.Filter.Dates, []string{">=2025-12-22", "<=2027-04-11"}) {
			t.Errorf("unexpected search: %+v", query)
		}
		io.WriteString(w, `{"data":[
			{"name":"Show A 外伝 第2期","platform":"TV","date":"2026-01-01"},
			{"name":"Show A 4th Season","platform":"TV","date":"2027-04-02","eps":0,"total_episodes":13},
			{"name":"Show A Season III","name_cn":"示例 第三季","platform":"TV","date":"2026-10-02"},
			{"name":"SHOW・A 第２期","platform":"TV","type":2,"date":"2025-12-31","eps":24},
			{"name":"Show A 第2期","platform":"TV","date":"2025-12-31","eps":24},
			{"name":"Show A S2 Part 2","platform":"TV","date":"2026-04-03"},
			{"name":"Show A 第2クール","platform":"TV","date":"2026-07-01"},
			{"name":"Show A","name_cn":"示例 第三季 后半","platform":"TV","date":"2027-01-01"}
		]}`)
	}))
	defer server.Close()
	b := NewBangumiAPIClient()
	b.baseURL = server.URL + "/"
	ctx := net.WithMetadataBudget(context.Background())
	want := []SeasonHint{
		{Number: 2, Date: "2025-12-31", Count: 24},
		{Number: 2, Date: "2026-04-03", Continuation: true},
		{Date: "2026-07-01", Continuation: true},
		{Number: 3, Date: "2026-10-02"},
		{Number: 3, Date: "2027-01-01", Continuation: true},
		{Number: 4, Date: "2027-04-02", Count: 13},
	}
	for _, cachedOnly := range []bool{false, true, false} {
		got, err := b.SeasonHints(ctx, "Show: A", "2026-01-01", "2027-04-01", cachedOnly)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("cachedOnly=%t: got %+v, %v, want %+v", cachedOnly, got, err, want)
		}
	}
	for _, query := range [][3]string{
		{"Show: B", "2026-01-01", "2027-04-01"},
		{"Show: A", "2026-01-02", "2027-04-01"},
		{"Show: A", "2026-01-01", "2027-04-02"},
	} {
		if got, err := b.SeasonHints(ctx, query[0], query[1], query[2], true); got != nil || err != nil {
			t.Fatalf("unrelated cache query %v: %+v, %v", query, got, err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("expected a single search, got %d requests", hits.Load())
	}
}

func TestBangumiSeasonHintsRejectUncertainBoundaries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[
			{"name":"Show","platform":"TV","date":"2026-01-01"},
			{"name":"Show 2","platform":"TV","date":"2026-01-02"},
			{"name":"Show Reboot Season 2","platform":"TV","date":"2026-01-03"},
			{"name":"Other","name_cn":"Show 第二季","platform":"TV","date":"2026-01-04"},
			{"name":"Show Season 2","name_cn":"示例 第三季","platform":"TV","date":"2026-01-05"},
			{"name":"Show Season 2","name_cn":"示例 第三季 第二季","platform":"TV","date":"2026-01-05"},
			{"name":"Show Season 2","name_cn":"示例 外传 第二季","platform":"TV","date":"2026-01-06"},
			{"name":"Show Season 2","platform":"OVA","date":"2026-01-07"},
			{"name":"Show Season 2","platform":"剧场版","date":"2026-01-08"},
			{"name":"Show Season 2","platform":"TV","type":6,"date":"2026-01-09"},
			{"name":"Show Season 2","platform":"TV","date":"2026-02-29"},
			{"name":"Show Season 2","platform":"TV","date":"2024-01-01"},
			{"name":"Show Season 2","platform":"TV","date":"2026-02-01"},
			{"name":"Show Season 3","platform":"TV","date":"2026-02-01"},
			{"name":"Show Season 2","platform":"TV","date":"2026-02-01"},
			{"name":"Show Season 2","platform":"TV","date":"2026-02-02"},
			{"name":"Show Season 2 Part 2","platform":"TV","date":"2026-02-02"}
		]}`)
	}))
	defer server.Close()
	b := NewBangumiAPIClient()
	b.baseURL = server.URL + "/"
	got, err := b.SeasonHints(context.Background(), "Show", "2026-01-01", "2026-03-01", false)
	if err != nil || len(got) != 0 {
		t.Fatalf("uncertain season accepted: %+v, %v", got, err)
	}
}

func TestBangumiSeasonHintsCacheOnlyDefinitiveMisses(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			http.Error(w, "temporary", http.StatusServiceUnavailable)
		case 2:
			io.WriteString(w, `{"total":2,"data":[{"name":"Other","platform":"TV"}]}`)
		default:
			io.WriteString(w, `{"total":0,"data":[]}`)
		}
	}))
	defer server.Close()
	b := NewBangumiAPIClient()
	b.baseURL = server.URL + "/"
	lookup := func(cachedOnly bool) ([]SeasonHint, error) {
		return b.SeasonHints(context.Background(), "Show", "2026-01-01", "2026-01-01", cachedOnly)
	}
	if got, err := lookup(false); err == nil || got != nil {
		t.Fatalf("upstream error swallowed: %+v, %v", got, err)
	}
	for range 2 {
		if got, err := lookup(true); err != nil || got != nil {
			t.Fatalf("incomplete response cached: %+v, %v", got, err)
		}
		if got, err := lookup(false); err != nil || len(got) > 0 {
			t.Fatalf("retry: %+v, %v", got, err)
		}
	}
	if got, err := lookup(true); err != nil || got == nil || len(got) != 0 || hits.Load() != 3 {
		t.Fatalf("expected cached empty result: %#v, %v, requests=%d", got, err, hits.Load())
	}
}
