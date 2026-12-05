package references

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"curetmdbanime/internal/net"
)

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
