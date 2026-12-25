package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func waitGate(t *testing.T, gate *metadataGate, active, waiting int) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		gate.mu.Lock()
		ok := gate.active == active && len(gate.queue) == waiting
		gate.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("gate did not reach active=%d waiting=%d", active, waiting)
		case <-tick.C:
		}
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for request")
		var zero T
		return zero
	}
}

func TestMetadataPerSourceConcurrencyAndQueue(t *testing.T) {
	for _, source := range []MetadataSource{MetadataSourceTMDB, MetadataSourceTVDB, MetadataSourceBangumi} {
		t.Run(string(source), func(t *testing.T) {
			gate := metadataSources[source]
			limit := gate.limit
			entered := make(chan struct{}, 2*limit)
			release := make(chan struct{})
			var active, maximum atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := active.Add(1)
				defer active.Add(-1)
				for old := maximum.Load(); n > old && !maximum.CompareAndSwap(old, n); old = maximum.Load() {
				}
				entered <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
				}
				io.WriteString(w, `{}`)
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(WithMetadataBudget(context.Background()))
			defer cancel()
			defer close(release)
			results := make(chan error, 2*limit)
			start := func() {
				go func() {
					// 不同客户端实例仍须共享同一来源的配额。
					client := NewAPIClient(ClientOptions{MetadataSource: source})
					_, err := client.DoRequest(ctx, http.MethodGet, server.URL, "", nil, nil, nil)
					results <- err
				}()
			}
			for i := 0; i < limit; i++ {
				start()
				receive(t, entered)
			}
			for i := 0; i < limit; i++ {
				start()
			}
			waitGate(t, gate, limit, limit)
			client := NewAPIClient(ClientOptions{MetadataSource: source})
			if _, err := client.DoRequest(ctx, http.MethodGet, server.URL, "", nil, nil, nil); !errors.Is(err, ErrMetadataBusy) {
				t.Fatalf("queue full: %v", err)
			}
			for i := 0; i < 2*limit; i++ {
				release <- struct{}{}
				if err := receive(t, results); err != nil {
					t.Fatal(err)
				}
			}
			waitGate(t, gate, 0, 0)
			if maximum.Load() != int32(limit) {
				t.Fatalf("maximum=%d want=%d", maximum.Load(), limit)
			}
		})
	}
}

func TestMetadataQueueCapacityDuringHandoff(t *testing.T) {
	gate := newMetadataGate(1)
	// 模拟刚释放执行位、已唤醒的队首尚未重新持锁的瞬间。
	gate.queue = []uint64{0}
	gate.nextTicket = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queued := make(chan error, 1)
	go func() {
		_, err := gate.acquire(ctx)
		queued <- err
	}()
	waitGate(t, gate, 0, 2)
	if _, err := gate.acquire(t.Context()); !errors.Is(err, ErrMetadataBusy) {
		t.Fatalf("queue full: %v", err)
	}
	cancel()
	if err := receive(t, queued); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued request: %v", err)
	}
	waitGate(t, gate, 0, 1)
}

func TestSeasonBatchesTakeTurnsAtAdmission(t *testing.T) {
	gate := newMetadataGate(2)
	hold, err := gate.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	start, err := gate.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		show    int
		release func()
		err     error
	}
	granted := make(chan result, 4)
	for show := 1; show <= 2; show++ {
		ctx := WithSeasonBatch(t.Context())
		for range 2 {
			go func() {
				release, err := gate.acquire(ctx)
				granted <- result{show, release, err}
			}()
		}
		waitGate(t, gate, 2, show)
	}
	start()
	for i, want := range []int{1, 2, 1, 2} {
		got := receive(t, granted)
		if got.err != nil || got.show != want {
			t.Fatalf("turn %d: show=%d err=%v, want show=%d", i, got.show, got.err, want)
		}
		waitGate(t, gate, 2, min(2, 3-i))
		got.release()
	}
	waitGate(t, gate, 1, 0)
}

func TestSeasonBatchCancellationAndCooldown(t *testing.T) {
	gate := newMetadataGate(1)
	hold, err := gate.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	batch := WithSeasonBatch(t.Context())
	queued := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := gate.acquire(batch)
			queued <- err
		}()
	}
	waitGate(t, gate, 1, 1)
	ctx, cancel := context.WithTimeout(batch, 10*time.Millisecond)
	defer cancel()
	if _, err := gate.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("local wait: %v", err)
	}
	gate.observe(&http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"2"}}})
	for range 2 {
		if err := receive(t, queued); !errors.Is(err, ErrMetadataBusy) {
			t.Fatalf("cooldown: %v", err)
		}
	}
	waitGate(t, gate, 1, 0)
}

func TestMetadataQueueTimeoutAndCancellation(t *testing.T) {
	gate := newMetadataGate(1)
	release, err := gate.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	queued := make(chan error, 1)
	go func() { _, err := gate.acquire(ctx); queued <- err }()
	waitGate(t, gate, 1, 1)
	if _, err := gate.acquire(context.Background()); !errors.Is(err, ErrMetadataBusy) {
		t.Fatal(err)
	}
	cancel()
	if err := receive(t, queued); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitGate(t, gate, 1, 0)
	started := time.Now()
	if _, err := gate.acquire(context.Background()); !errors.Is(err, ErrMetadataTimeout) || !IsMetadataBusy(fmt.Errorf("wrapped: %w", err)) {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < 2*time.Second || elapsed > 3*time.Second {
		t.Fatalf("queue wait=%v", elapsed)
	}
	deadlineCtx, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	if _, err := gate.acquire(deadlineCtx); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrMetadataTimeout) {
		t.Fatal(err)
	}
	waitGate(t, gate, 1, 0)
}

func TestMetadataBypassAndSameCustomHostClassification(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); io.WriteString(w, `{}`) }))
	defer server.Close()
	gate := metadataSources[MetadataSourceTVDB]
	releases := make([]func(), 0, gate.limit)
	for i := 0; i < gate.limit; i++ {
		release, err := gate.acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	gate.mu.Lock()
	gate.cooldown = time.Now().Add(time.Minute)
	gate.mu.Unlock()
	defer func() { gate.mu.Lock(); gate.cooldown = time.Time{}; gate.mu.Unlock() }()
	for _, tc := range []struct {
		source MetadataSource
		marked bool
		busy   bool
	}{
		{MetadataSourceTVDB, true, true},
		{MetadataSourceTVDB, false, false},
		{MetadataSourceBangumi, true, false},
		{"", true, false},
	} {
		ctx := context.Background()
		if tc.marked {
			ctx = WithMetadataBudget(ctx)
		}
		client := NewAPIClient(ClientOptions{MetadataSource: tc.source})
		_, err := client.DoRequest(ctx, http.MethodGet, server.URL, "", nil, nil, nil)
		if tc.busy {
			if !errors.Is(err, ErrMetadataBusy) {
				t.Fatal(err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("hits=%d", hits.Load())
	}
}

func TestSupplementBudgetSharesRequestsAcrossSourcesAndRedirects(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		io.WriteString(w, `{}`)
	}))
	defer server.Close()
	primary := WithMetadataBudget(context.Background())
	started := time.Now()
	ctx, cancel := WithSupplementBudget(primary)
	defer cancel()
	if deadline, ok := ctx.Deadline(); !ok || deadline.Before(started.Add(3*time.Second)) || deadline.After(time.Now().Add(3*time.Second)) {
		t.Fatalf("supplement deadline = %v, want three seconds from start", deadline)
	}
	request := func(ctx context.Context, source MetadataSource, path string) error {
		client := NewAPIClient(ClientOptions{MetadataSource: source})
		_, err := client.DoRequest(ctx, http.MethodGet, server.URL, path, nil, nil, nil)
		return err
	}
	if err := request(ctx, MetadataSourceTMDB, "/first"); err != nil || SupplementExhausted(ctx) {
		t.Fatalf("first request: %v, exhausted=%t", err, SupplementExhausted(ctx))
	}
	if err := request(ctx, MetadataSourceBangumi, "/redirect"); !IsMetadataBusy(err) || !SupplementExhausted(ctx) {
		t.Fatalf("redirect: %v, exhausted=%t", err, SupplementExhausted(ctx))
	}
	if err := request(ctx, MetadataSourceTVDB, "/third"); !IsMetadataBusy(err) || hits.Load() != 2 {
		t.Fatalf("exhausted request: %v, upstream hits=%d", err, hits.Load())
	}
	if err := request(primary, MetadataSourceTVDB, "/primary"); err != nil || hits.Load() != 3 {
		t.Fatalf("primary request: %v, upstream hits=%d", err, hits.Load())
	}
}

func TestMetadataResponseBodyAndFailureRelease(t *testing.T) {
	gate := metadataSources[MetadataSourceTMDB]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	client := NewHTTPClient(ClientOptions{MetadataSource: MetadataSourceTMDB})
	ctx, cancel := context.WithCancel(WithMetadataBudget(context.Background()))
	resp, err := GetResponse(ctx, client, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitGate(t, gate, 1, 0)
	cancel()
	waitGate(t, gate, 0, 0)
	resp.Body.Close()
	resp.Body.Close()
	waitGate(t, gate, 0, 0)
	deadlineCtx, stop := context.WithTimeout(WithMetadataBudget(context.Background()), 20*time.Millisecond)
	defer stop()
	resp, err = GetResponse(deadlineCtx, client, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, ErrMetadataTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("body deadline: %v", err)
	}
	resp.Body.Close()
	waitGate(t, gate, 0, 0)
	// 提前关闭响应或读到 EOF 时都必须释放配额。
	complete := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "data") }))
	defer complete.Close()
	for _, read := range []bool{false, true} {
		resp, err := GetResponse(WithMetadataBudget(context.Background()), client, complete.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if read {
			if _, err := io.ReadAll(resp.Body); err != nil {
				t.Fatal(err)
			}
		}
		resp.Body.Close()
		waitGate(t, gate, 0, 0)
	}
	complete.Close()
	_, err = GetResponse(WithMetadataBudget(context.Background()), client, complete.URL, nil)
	if err == nil {
		t.Fatal("expected transport failure")
	}
	waitGate(t, gate, 0, 0)
}

func TestMetadataRetryAfterSharedCooldownNoRetry(t *testing.T) {
	gate := metadataSources[MetadataSourceBangumi]
	defer func() { gate.mu.Lock(); gate.cooldown = time.Time{}; gate.mu.Unlock() }()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "999999")
		w.WriteHeader(429)
		io.WriteString(w, `{}`)
	}))
	defer server.Close()
	ctx := WithMetadataBudget(context.Background())
	client := NewAPIClient(ClientOptions{MetadataSource: MetadataSourceBangumi})
	if _, err := client.DoRequest(ctx, http.MethodGet, server.URL, "", nil, nil, nil); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatal("retried 429")
	}
	gate.mu.Lock()
	remaining := time.Until(gate.cooldown)
	gate.mu.Unlock()
	if remaining <= 29*time.Second || remaining > 30*time.Second {
		t.Fatalf("cooldown=%v", remaining)
	}
	other := NewAPIClient(ClientOptions{MetadataSource: MetadataSourceBangumi})
	if _, err := other.DoRequest(ctx, http.MethodGet, server.URL, "", nil, nil, nil); !errors.Is(err, ErrMetadataBusy) {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatal("cooldown did not reject locally")
	}
	// 元数据标记和冷却期都不能影响普通原始请求。
	other.DoRequest(context.Background(), http.MethodGet, server.URL, "", nil, nil, nil)
	if hits.Load() != 2 {
		t.Fatal("original request was blocked")
	}
	gate.mu.Lock()
	gate.cooldown = time.Now().Add(-time.Second)
	gate.mu.Unlock()
	client.DoRequest(ctx, http.MethodGet, server.URL, "", nil, nil, nil)
	if hits.Load() != 3 {
		t.Fatal("expired cooldown was not released")
	}
}

func TestMetadataRetryAfterParsing(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 0}, {"bogus", 0}, {"0", 0}, {"-1", 0}, {"2", 2 * time.Second}, {"999999999999999999", 30 * time.Second},
		{now.Add(5 * time.Second).Format(http.TimeFormat), 5 * time.Second},
		{now.Add(-time.Second).Format(http.TimeFormat), 0},
		{now.Add(time.Hour).Format(http.TimeFormat), 30 * time.Second},
	} {
		if got := retryAfterDuration(tc.value, now); got != tc.want {
			t.Errorf("%q: %v want %v", tc.value, got, tc.want)
		}
	}
}
