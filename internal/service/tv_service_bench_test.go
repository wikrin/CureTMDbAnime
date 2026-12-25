package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/processor"
)

// 从不同长度的原始季取最后 12 集，包含取源、映射和客户端 JSON 编码。
func BenchmarkVirtualSeason(b *testing.B) {
	for _, count := range []int{12, 60, 96, 1000} {
		b.Run(fmt.Sprintf("episodes=%d", count), func(b *testing.B) {
			episodes := make([]map[string]any, count)
			for i := range episodes {
				episodes[i] = map[string]any{
					"id": 1000 + i, "episode_number": i + 1, "season_number": 1,
					"name": "测试剧集", "air_date": "2024-01-01", "vote_count": 12,
				}
			}
			body, err := json.Marshal(map[string]any{"season_number": 1, "episodes": episodes})
			if err != nil {
				b.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(body)
			}))
			defer server.Close()
			old := config.AppSettings.TmdbAPIURL
			defer func() { config.AppSettings.TmdbAPIURL = old }()
			config.AppSettings.TmdbAPIURL = server.URL
			svc := TVService{upstream: processor.NewUpstreamTMDB()}
			one := 1
			mappings := make(map[int]*model.EpisodeMap, 12)
			for order := 1; order <= 12; order++ {
				number := count - 12 + order
				mappings[order] = &model.EpisodeMap{Type: "tv", SeasonNumber: &one, EpisodeNumber: &number}
			}
			logic := &model.LogicSeries{Seasons: []*model.LogicSeason{{SeasonNumber: 3, EpisodesMap: mappings}}}
			params := url.Values{"language": {"zh-CN"}}
			fetch := func(b *testing.B, id int) {
				season, err := svc.fetchAndMergeLogicSeasonEpisodes(b.Context(), id, 3, params, logic)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := json.Marshal(season); err != nil {
					b.Fatal(err)
				}
			}
			b.Run("cold", func(b *testing.B) {
				b.ReportAllocs()
				id := 1
				for b.Loop() {
					id++
					fetch(b, id)
				}
			})
			b.Run("warm", func(b *testing.B) {
				fetch(b, 1)
				b.ReportAllocs()
				for b.Loop() {
					fetch(b, 1)
				}
			})
		})
	}
}
