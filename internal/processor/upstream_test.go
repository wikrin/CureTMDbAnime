package processor

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 等到每个调用方都已加入同一次请求，再放行模拟上游。
type waitingContext struct {
	context.Context
	ready func()
}

func (c waitingContext) Done() <-chan struct{} {
	c.ready()
	return c.Context.Done()
}

func TestTVDetailsShareOnlyResponseBytes(t *testing.T) {
	var calls atomic.Int32
	var waiting sync.WaitGroup
	waiting.Add(16)
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		waiting.Wait()
		if got := r.URL.Query().Get("append_to_response"); got != "credits,images,external_ids" {
			t.Errorf("append_to_response=%q", got)
		}
		fmt.Fprint(w, `{"id":7,"next_episode_to_air":{"episode_number":1}}`)
	})
	params := url.Values{"append_to_response": {"credits", "images"}}
	results := make(chan map[string]any, 16)
	for range 16 {
		go func() {
			ctx := waitingContext{t.Context(), sync.OnceFunc(waiting.Done)}
			data, err := ss.upstreamTMDB.GetTVDetail(ctx, 7, params)
			if err != nil {
				t.Error(err)
			}
			results <- data
		}()
	}
	for range 16 {
		data := <-results
		require.NotNil(t, data)
		next := data["next_episode_to_air"].(map[string]any)
		require.EqualValues(t, 1, next["episode_number"])
		next["episode_number"] = 99
	}
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, []string{"credits", "images"}, params["append_to_response"])
	_, err := ss.upstreamTMDB.GetTVDetail(t.Context(), 7, url.Values{"append_to_response": {"credits", "images,external_ids"}})
	require.Nil(t, err)
}

func TestBuildOmitsAppendedDetails(t *testing.T) {
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if query := r.URL.Query(); query.Has("append_to_response") || query.Get("language") != "ja" {
			t.Errorf("unexpected metadata query %v", query)
		}
		fmt.Fprint(w, `{"season_number":1,"episodes":[{"episode_number":1}]}`)
	})
	configureSplitterReference(t, ss, `{"7":{"seasons":[{"season_number":1,"episode_count":1}]}}`)
	params := url.Values{"append_to_response": {"images"}, "language": {"ja"}}
	_, err := ss.GetLogicSeries(t.Context(), 7, originalTestShow(), params)
	require.Nil(t, err)
	require.Equal(t, "images", params.Get("append_to_response"))
}

func TestSeasonAndEpisodeShareOnlyInFlightRequests(t *testing.T) {
	for _, kind := range []string{"season", "episode"} {
		t.Run(kind, func(t *testing.T) {
			var calls atomic.Int32
			var joined sync.WaitGroup
			joined.Add(16)
			ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				joined.Wait()
				fmt.Fprint(w, `{"id":7}`)
			})
			fetch := func(ctx context.Context) map[string]any {
				u := ss.upstreamTMDB
				if kind == "season" {
					data, _ := u.GetSeasonDetail(ctx, 7, 1, nil)
					return data
				}
				data, _ := u.GetEpisodeDetail(ctx, 7, 1, 1, nil)
				return data
			}
			results := make(chan map[string]any, 16)
			for range 16 {
				go func() {
					results <- fetch(waitingContext{t.Context(), sync.OnceFunc(joined.Done)})
				}()
			}
			for range 16 {
				data := <-results
				require.EqualValues(t, 7, data["id"])
				data["id"] = 0
			}
			require.EqualValues(t, 1, calls.Load())
			require.NotNil(t, fetch(t.Context()))
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestDetailCanceledOnlyAfterLastWaiterLeaves(t *testing.T) {
	var calls atomic.Int32
	stopped := make(chan struct{}, 2)
	started := make(chan struct{})
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			stopped <- struct{}{}
			return
		}
		fmt.Fprint(w, `{"id":7}`)
	})
	u := ss.upstreamTMDB
	start := func() (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		joined := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := u.GetTVDetail(waitingContext{ctx, sync.OnceFunc(func() { close(joined) })}, 7, nil)
			done <- err
		}()
		<-joined
		return cancel, done
	}
	cancelFirst, first := start()
	<-started
	cancelSecond, second := start()
	cancelFirst()
	require.ErrorIs(t, <-first, context.Canceled)
	select {
	case <-stopped:
		t.Fatal("the other waiter still needs this request")
	default:
	}
	cancelSecond()
	require.ErrorIs(t, <-second, context.Canceled)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("abandoned request still active")
	}
	data, err := u.GetTVDetail(t.Context(), 7, nil)
	require.Nil(t, err)
	require.EqualValues(t, 7, data["id"])
	require.EqualValues(t, 2, calls.Load())
}

func TestCompletedDetailWaiterDoesNotKeepNewRequestAlive(t *testing.T) {
	var calls atomic.Int32
	allowFirst := make(chan struct{})
	started := make(chan struct{})
	stopped := make(chan struct{})
	ss := splitterTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-allowFirst
			fmt.Fprint(w, `{"id":7}`)
			return
		}
		close(started)
		<-r.Context().Done()
		close(stopped)
	})
	u := ss.upstreamTMDB
	paused, resume := make(chan struct{}), make(chan struct{})
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		_, _ = u.GetTVDetail(waitingContext{t.Context(), func() {
			close(paused)
			<-resume
		}}, 7, nil)
	}()
	<-paused
	defer func() {
		close(resume)
		<-oldDone
	}()
	_, err := u.GetTVDetail(waitingContext{t.Context(), func() { close(allowFirst) }}, 7, nil)
	require.Nil(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := u.GetTVDetail(ctx, 7, nil)
		done <- err
	}()
	<-started
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("a completed waiter blocked cancellation of the next request")
	}
}
