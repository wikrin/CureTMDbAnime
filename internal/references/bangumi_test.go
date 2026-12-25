package references

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/model"
)

func TestExtractSeasonNumber(t *testing.T) {
	// 创建一个 BangumiAPIClient 实例，以便访问 seasonNumberRegexes
	client := NewBangumiAPIClient()

	tests := []struct {
		name     string
		nameCN   string
		expected int
	}{
		// 中文季号
		{"", "番剧 第一季", 1},
		{"", "番剧 第二季", 2},
		{"", "番剧 第十一季", 11},
		{"", "番剧 第十二季", 12},
		{"", "番剧 第二十季", 20},
		{"", "番剧 第二十三季", 23},
		{"", "番剧 第三十五季", 35},
		{"", "番剧 第一期", 1},
		{"", "番剧 第七期", 7},
		{"", "番剧 第 伍 季", 5},
		{"", "番剧 第陆季", 6},
		{"", "番剧 拾季", 10},
		{"", "番剧 壹季", 1},

		// 英文季号
		{"Anime Season 1", "", 1},
		{"Anime Season 5", "", 5},
		{"Anime Season 12", "", 12},
		{"Anime S 3", "", 3},
		{"Anime S 04", "", 4},
		{"Season 7 Anime", "", 7},

		// 英文序数季号
		{"Anime 1st season", "", 1},
		{"Anime 2nd season", "", 2},
		{"Anime 10th season", "", 10},
		{"Anime 23rd season", "", 23},

		// 罗马数字季号
		{"Anime Season I", "", 1},
		{"Anime S II", "", 2},
		{"Anime Season V", "", 5},
		{"Anime Season X", "", 10},
		{"Anime Season XII", "", 12},

		// 混合大小写和空格
		{"anime SeasoN  01 ", "", 1},
		{"anime s VII", "", 7},

		// nameCN 优先
		{"Anime Season 2", "番剧 第一季", 1},
		{"Anime S III", "番剧 第二季", 2},

		// 没有季号
		{"Just Anime Title", "", DefaultSeasonNumber},
		{"", "仅有动漫标题", DefaultSeasonNumber},
		{"", "", DefaultSeasonNumber}, // 空字符串
		{"Another Title", "另一个标题", DefaultSeasonNumber},

		// 数字作为季号 (当没有明确的 "Season" 或 "季" 字样时，默认 SeasonNumber)
		{"Anime 123", "", DefaultSeasonNumber},
		{"", "动漫 456", DefaultSeasonNumber},
	}

	for _, tt := range tests {
		t.Run(tt.nameCN+" / "+tt.name, func(t *testing.T) {
			got := client.ExtractSeasonNumber(tt.name, tt.nameCN)
			if got != tt.expected {
				t.Errorf("ExtractSeasonNumber(%q, %q) = %v, want %v", tt.name, tt.nameCN, got, tt.expected)
			}
		})
	}
}

func TestNumberConverter(t *testing.T) {
	tests := []struct {
		input    string
		expected int
	}{
		{"1", 1},
		{"10", 10},
		{"0", 0},
		{"一", 1},
		{"五", 5},
		{"十", 10},
		{"壹", 1},
		{"陆", 6},
		{"拾", 10},
		{"I", 1},
		{"V", 5},
		{"X", 10},
		{"II", 2},
		{"IV", 4},
		{"IX", 9},
		{"XII", 12},
		{"abc", 0},
		{"", 0},
		{"非法字符1", 0},
		{"十一", 11},
		{"十二", 12},
		{"二十", 20},
		{"二十三", 23},
		{"三十五", 35},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := numberConverter(tt.input)
			if got != tt.expected {
				t.Errorf("numberConverter(%q) = %v, want %v", tt.input, got, tt.expected)
			}
		})
	}
}

func TestBangumiEpisodeCountProvenance(t *testing.T) {
	tests := []struct {
		name      string
		detail    map[string]any
		wantCount int
		estimated bool
	}{
		{name: "explicit eps", detail: map[string]any{BangumiEpisodes: float64(24)}, wantCount: 24},
		{name: "explicit total episodes", detail: map[string]any{BangumiEpisodes: float64(0), BangumiTotalEpisodes: float64(13)}, wantCount: 13},
		{name: "zero values", detail: map[string]any{BangumiEpisodes: float64(0), BangumiTotalEpisodes: float64(0)}, wantCount: DefaultEpisodeCount, estimated: true},
		{name: "unknown values", detail: map[string]any{BangumiEpisodes: "unknown"}, wantCount: DefaultEpisodeCount, estimated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count, estimated := bangumiEpisodeCount(tt.detail)
			if count != tt.wantCount || estimated != tt.estimated {
				t.Fatalf("bangumiEpisodeCount(%#v) = (%d, %t), want (%d, %t)", tt.detail, count, estimated, tt.wantCount, tt.estimated)
			}
		})
	}
}

func TestBangumiFirstEpisodeAndFullListUseSeparateCacheEntries(t *testing.T) {
	var firstHits, fullHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/v0/episodes" || query.Get("subject_id") != "42" {
			t.Errorf("unexpected episodes request: %s", r.URL)
		}
		if query.Has("limit") {
			if query.Get("limit") != "1" {
				t.Errorf("unexpected episode limit: %s", r.URL)
			}
			firstHits.Add(1)
			w.Write([]byte(`{"data":[{"sort":1,"ep":1}]}`))
			return
		}
		fullHits.Add(1)
		w.Write([]byte(`{"data":[{"sort":1,"ep":1},{"sort":2,"ep":2}]}`))
	}))
	defer server.Close()
	client := NewBangumiAPIClient()
	client.baseURL = server.URL + "/"
	for range 2 {
		sequential, err := client.IsFirstEpisodeSequential(t.Context(), 42)
		if err != nil || !sequential {
			t.Fatalf("IsFirstEpisodeSequential() = %t, %v", sequential, err)
		}
		episodes, err := client.Episodes(t.Context(), 42)
		if err != nil || len(episodes) != 2 {
			t.Fatalf("Episodes() = %#v, %v", episodes, err)
		}
	}
	if firstHits.Load() != 1 || fullHits.Load() != 1 {
		t.Fatalf("upstream calls: first=%d full=%d", firstHits.Load(), fullHits.Load())
	}
}

func TestBangumiSeasonInfoKeepsSequelOrderAndCachesDetails(t *testing.T) {
	thirdStarted := make(chan struct{})
	var active, hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/subjects") {
			if r.URL.Path == "/v0/subjects/1/subjects" {
				w.Write([]byte(`[{"id":2,"relation":"续集"},{"id":3,"relation":"续集"},{"id":4,"relation":"续集"}]`))
			} else {
				w.Write([]byte(`[]`))
			}
			return
		}
		if r.URL.Path == "/v0/episodes" {
			if r.URL.Query().Get("subject_id") != "2" {
				t.Errorf("unexpected first episode check: %s", r.URL)
			}
			w.Write([]byte(`{"data":[{"sort":1,"ep":1}]}`))
			return
		}
		hits.Add(1)
		if active.Add(1) > 2 {
			t.Error("more than two concurrent detail calls")
		}
		defer active.Add(-1)
		switch r.URL.Path {
		case "/v0/subjects/1":
			// 第二条详情完成并开始查询第三条后，才返回第一条。
			select {
			case <-thirdStarted:
			case <-r.Context().Done():
				return
			}
			w.Write([]byte(`{"name_cn":"前篇","eps":10}`))
		case "/v0/subjects/2":
			w.Write([]byte(`{"name_cn":"后篇","eps":11}`))
		case "/v0/subjects/3":
			close(thirdStarted)
			w.Write([]byte(`{"name_cn":"第三季","eps":12}`))
		case "/v0/subjects/4":
			w.Write([]byte(`{"platform":"OVA"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewBangumiAPIClient()
	client.baseURL = server.URL + "/"
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for range 2 {
		entry, err := client.SeasonInfo(ctx, map[string]any{"id": float64(1)})
		if err != nil || entry == nil || len(entry.Seasons) != 3 {
			t.Fatalf("SeasonInfo() = %#v, %v", entry, err)
		}
		for i, season := range entry.Seasons {
			if season.SeasonNumber != i+1 || season.EpisodeCount != 10+i {
				t.Fatalf("season %d = %#v", i+1, season)
			}
		}
	}
	if hits.Load() != 4 {
		t.Fatalf("detail calls = %d, want 4", hits.Load())
	}
}

func TestBangumiSequelDetailsCancelOnError(t *testing.T) {
	for _, mode := range []string{"empty detail", "caller cancellation"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			started, stopped := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v0/subjects/1":
					close(started)
					<-r.Context().Done()
					close(stopped)
				case "/v0/subjects/2":
					select {
					case <-started:
					case <-r.Context().Done():
						return
					}
					if mode == "caller cancellation" {
						cancel()
						<-r.Context().Done()
						return
					}
					w.Write([]byte("null"))
				default:
					t.Errorf("unexpected detail after failure: %s", r.URL)
				}
			}))
			defer server.Close()
			defer cancel()
			client := NewBangumiAPIClient()
			client.baseURL = server.URL + "/"
			details, err := client.sequelDetails(ctx, []int{1, 2, 3})
			if err == nil || details != nil || client.cache.ItemCount() != 0 {
				t.Fatalf("details = %#v, error = %v, cached = %d", details, err, client.cache.ItemCount())
			}
			if mode == "caller cancellation" && !errors.Is(err, context.Canceled) {
				t.Fatalf("caller cancellation lost: %v", err)
			}
			if mode == "empty detail" && !strings.Contains(err.Error(), "Bangumi ID 2 详情为空") {
				t.Fatalf("original failure lost: %v", err)
			}
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("in-flight sibling was not canceled")
			}
		})
	}
}

func TestBangumiSeasonInfoAggregatesEstimatedCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ContentTypeHeader, ApplicationJSON)
		switch r.URL.Path {
		case "/v0/subjects/1/subjects":
			w.Write([]byte(`[{"id":2,"relation":"续集"}]`))
		case "/v0/subjects/2/subjects":
			w.Write([]byte(`[]`))
		case "/v0/subjects/1":
			w.Write([]byte(`{"id":1,"name":"Example Season 1","name_cn":"示例 第一季","eps":10}`))
		case "/v0/subjects/2":
			// 缺少 eps 和 total_episodes，此条目使用默认估计值 12。
			w.Write([]byte(`{"id":2,"name":"Example Season 1","name_cn":"示例 第一季"}`))
		case "/v0/episodes":
			w.Write([]byte(`{"data":[{"sort":1,"ep":2}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	original := config.AppSettings
	config.AppSettings.BangumiAPIURL = server.URL
	config.AppSettings.BangumiUseProxy = false
	defer func() { config.AppSettings = original }()

	entry, err := NewBangumiAPIClient().SeasonInfo(context.Background(), map[string]any{BangumiResponseID: float64(1)})
	if err != nil {
		t.Fatalf("SeasonInfo() error = %v", err)
	}
	if entry == nil || len(entry.Seasons) != 1 {
		t.Fatalf("SeasonInfo() = %#v, want one merged season", entry)
	}
	season := entry.Seasons[0]
	if season.EpisodeCount != 22 {
		t.Fatalf("merged episode count = %d, want explicit 10 + estimated 12", season.EpisodeCount)
	}
	if !season.EpisodeCountEstimated {
		t.Fatal("merged season lost estimated component provenance")
	}
}

func TestSeasonEntryEpisodeCountEstimatedIsInternal(t *testing.T) {
	encoded, err := json.Marshal(model.SeasonEntry{EpisodeCount: 12, EpisodeCountEstimated: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "EpisodeCountEstimated") || strings.Contains(string(encoded), "episode_count_estimated") {
		t.Fatalf("internal provenance field was serialized: %s", encoded)
	}

	var series model.SeriesEntry
	if err := series.Decode(map[string]any{
		"seasons": []any{map[string]any{
			"episode_count":           float64(12),
			"episode_count_estimated": true,
			"season_number":           float64(1),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(series.Seasons) != 1 || series.Seasons[0].EpisodeCountEstimated {
		t.Fatalf("rule decoding unexpectedly populated internal provenance: %#v", series.Seasons)
	}
}
