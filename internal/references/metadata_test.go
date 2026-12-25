package references

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/net"
)

func TestBangumiConcurrentSeasonInfo(t *testing.T) {
	for _, tc := range []struct {
		shows  int
		cached bool
	}{{1, true}, {3, true}, {4, false}, {4, true}} {
		t.Run(fmt.Sprintf("%d shows/cached relations=%t", tc.shows, tc.cached), func(t *testing.T) {
			var active, calls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/v0/subjects/{id}/subjects", func(w http.ResponseWriter, r *http.Request) {
				id, _ := strconv.Atoi(r.PathValue("id"))
				if id%2 == 1 {
					fmt.Fprintf(w, `[{"id":%d,"relation":"续集"}]`, id+1)
					return
				}
				io.WriteString(w, `[]`)
			})
			mux.HandleFunc("/v0/subjects/{id}", func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if active.Add(1) > int32(min(tc.shows, net.BangumiMetadataConcurrency)) {
					t.Error("Bangumi detail concurrency exceeded the available show or source slots")
				}
				defer active.Add(-1)
				time.Sleep(15 * time.Millisecond)
				id, _ := strconv.Atoi(r.PathValue("id"))
				fmt.Fprintf(w, `{"name":"Season %d","eps":12}`, 2-id%2)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			client := NewBangumiAPIClient()
			client.baseURL = server.URL + "/"
			ctx := net.WithMetadataBudget(t.Context())
			// 预热关系缓存时，多路详情请求同时进入准入队列。
			if tc.cached {
				for i := range tc.shows {
					if _, err := client.GetAllSequels(ctx, 2*i+1); err != nil {
						t.Fatal(err)
					}
				}
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(tc.shows)
			for i := range tc.shows {
				go func() {
					defer wg.Done()
					<-start
					entry, err := client.SeasonInfo(ctx, map[string]any{"id": float64(2*i + 1)})
					if err != nil || entry == nil || len(entry.Seasons) != 2 {
						t.Errorf("show %d: entry=%+v, err=%v", i, entry, err)
					}
				}()
			}
			close(start)
			wg.Wait()
			if calls.Load() != int32(tc.shows*2) {
				t.Fatalf("got %d detail calls, want %d", calls.Load(), tc.shows*2)
			}
		})
	}
}

func TestBangumiSeasonInfoRejectsBurstBeyondQueue(t *testing.T) {
	const requests = 12
	const capacity = 2 * net.BangumiMetadataConcurrency
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			io.WriteString(w, "[]")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(net.WithMetadataBudget(t.Context()), 4*time.Second)
	defer cancel()
	client := NewBangumiAPIClient()
	client.baseURL = server.URL + "/"
	results := make(chan error, requests)
	for id := 1; id <= requests; id++ {
		go func() {
			_, err := client.SeasonInfo(ctx, map[string]any{"id": float64(id)})
			results <- err
		}()
	}
	// 两个请求执行、两个排队，其余应立即拒绝，不能在来源队列外继续等候。
	for range requests - capacity {
		if err := <-results; !errors.Is(err, net.ErrMetadataBusy) {
			t.Fatalf("expected full queue, got %v", err)
		}
	}
	close(release)
	for range capacity {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

func TestBangumiMetadataCancellationPropagation(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); io.WriteString(w, `{}`) }))
	defer server.Close()
	ctx, cancel := context.WithCancel(net.WithMetadataBudget(context.Background()))
	cancel()
	newClient := func() *BangumiAPIClient {
		b := NewBangumiAPIClient()
		b.baseURL = server.URL + "/"
		return b
	}
	seedSequels := func(b *BangumiAPIClient) {
		b.cache.SetDefault("GET:"+b.baseURL+"v0/subjects/1/subjects", []any{map[string]any{"id": float64(2), "relation": BangumiRelationSequel}})
		b.cache.SetDefault("GET:"+b.baseURL+"v0/subjects/2/subjects", []any{})
	}
	t.Run("recursive subjects", func(t *testing.T) {
		if _, err := newClient().GetAllSequels(ctx, 1); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation swallowed: %v", err)
		}
	})
	t.Run("season detail", func(t *testing.T) {
		b := newClient()
		seedSequels(b)
		if _, err := b.SeasonInfo(ctx, map[string]any{"id": float64(1)}); !errors.Is(err, context.Canceled) {
			t.Fatalf("detail cancellation swallowed: %v", err)
		}
	})
	t.Run("season episode sequence", func(t *testing.T) {
		b := newClient()
		seedSequels(b)
		for _, id := range []string{"1", "2"} {
			b.cache.SetDefault("GET:"+b.baseURL+"v0/subjects/"+id, map[string]any{"name": "sample", "name_cn": "sample", "eps": float64(12)})
		}
		if _, err := b.SeasonInfo(ctx, map[string]any{"id": float64(1)}); !errors.Is(err, context.Canceled) {
			t.Fatalf("episode cancellation swallowed: %v", err)
		}
	})
	if hits.Load() != 0 {
		t.Fatalf("canceled metadata requests reached upstream: %d", hits.Load())
	}
}
