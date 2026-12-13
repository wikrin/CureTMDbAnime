package references

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/patrickmn/go-cache"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/config"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
)

const (
	TVDBCacheTTL          = 12 * time.Hour
	TVDBTokenRefreshAhead = 24 * time.Hour
	TVDBTokenTTL          = 30 * 24 * time.Hour
	// TVDBMaxEpisodePages 限制分页数量，防止异常分页链无限循环。
	TVDBMaxEpisodePages = 100
)

// TVDBClient 从 TheTVDB 获取分季参照数据。
type TVDBClient struct {
	apiClient *net.APIClient
	baseURL   string
	apiKey    string
	cache     *cache.Cache

	tokenMu  chan struct{}
	token    string
	tokenExp time.Time
}

func NewTVDBClient() *TVDBClient {
	baseURL := strings.TrimRight(strings.TrimSpace(config.AppSettings.TVDBAPIURL), "/")
	if baseURL == "" {
		baseURL = config.DefaultSettings.TVDBAPIURL
	}
	apiKey := strings.TrimSpace(config.AppSettings.TVDBAPIKey)
	if apiKey == "" {
		logger.Warn("TVDB API key 未配置，跳过 TVDB 系列数据查询")
	}

	return &TVDBClient{
		apiClient: net.NewAPIClient(net.ClientOptions{UseProxy: true, MetadataSource: net.MetadataSourceTVDB}),
		baseURL:   baseURL,
		apiKey:    apiKey,
		cache:     cache.New(TVDBCacheTTL, 10*time.Minute),
		tokenMu:   make(chan struct{}, 1),
	}
}

func tvdbSeriesCacheKey(tvdbID int) string {
	return "tvdb_series_" + strconv.Itoa(tvdbID)
}

// CachedSeriesEpisodes 只读取完整分页的缓存，返回的条目由调用方只读共享。
func (t *TVDBClient) CachedSeriesEpisodes(tvdbID int) *model.SeriesEntry {
	cached, _ := t.cache.Get(tvdbSeriesCacheKey(tvdbID))
	entry, _ := cached.(*model.SeriesEntry)
	return entry
}

func (t *TVDBClient) GetSeriesEpisodes(ctx context.Context, tvdbID int) (*model.SeriesEntry, error) {
	if t.apiKey == "" {
		return nil, nil
	}

	if entry := t.CachedSeriesEpisodes(tvdbID); entry != nil {
		logger.Debug("%d 数据命中缓存", tvdbID)
		return entry, nil
	}

	entry, err := t.fetchSeriesEntry(ctx, tvdbID)
	if err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("%d 查询失败: %v", tvdbID, err)
		} else {
			logger.Error("%d 查询失败: %v", tvdbID, err)
		}
		return nil, err
	}
	if entry != nil {
		t.cache.SetDefault(tvdbSeriesCacheKey(tvdbID), entry)
		logger.Debug("%d，解析出 %d 个季度，已缓存", tvdbID, len(entry.Seasons))
	}
	return entry, nil
}

func (t *TVDBClient) fetchSeriesEntry(ctx context.Context, seriesID int) (*model.SeriesEntry, error) {
	endpoint := fmt.Sprintf("/series/%d/episodes/official/eng", seriesID)
	params := url.Values{"page": {"0"}}
	visited := make(map[string]struct{})
	seasons := make(map[int]*model.SeasonEntry)
	seenIDs := make(map[int]struct{})
	seenNumbers := make(map[string]struct{})
	var seriesName string
	pageCount := 0

	for page := 0; ; page++ {
		if page >= TVDBMaxEpisodePages {
			return nil, fmt.Errorf("TVDB 剧集分页超过上限 %d", TVDBMaxEpisodePages)
		}

		requestKey := endpoint + "?" + params.Encode()
		if _, ok := visited[requestKey]; ok {
			return nil, fmt.Errorf("TVDB 剧集分页出现循环: %s", requestKey)
		}
		visited[requestKey] = struct{}{}

		response := make(map[string]any)
		if err := t.doJSON(ctx, http.MethodGet, endpoint, nil, params, &response); err != nil {
			return nil, fmt.Errorf("详情查询失败（页 %d）: %w", page, err)
		}

		data, ok := response["data"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("TVDB 响应缺少有效的 data 字段（页 %d）", page)
		}
		episodes, ok := data["episodes"].([]any)
		if !ok {
			return nil, fmt.Errorf("TVDB 响应缺少有效的 episodes 字段（页 %d）", page)
		}
		if name, ok := data["name"].(string); ok && name != "" {
			seriesName = name
		}

		for _, rawEpisode := range episodes {
			episode, ok := rawEpisode.(map[string]any)
			if !ok {
				continue
			}
			seasonNumber := collection.GetInt(episode, "seasonNumber")
			episodeNumber := collection.GetInt(episode, "number")
			if seasonNumber <= 0 || episodeNumber <= 0 {
				continue
			}

			// 优先按 TVDB ID 去重，同时检查季号和集号组合，
			// 避免 ID 缺失时重复页面导致集数增加。
			episodeID := collection.GetInt(episode, "id")
			numberKey := fmt.Sprintf("%d:%d", seasonNumber, episodeNumber)
			if episodeID > 0 {
				if _, exists := seenIDs[episodeID]; exists {
					continue
				}
			}
			if _, exists := seenNumbers[numberKey]; exists {
				continue
			}
			if episodeID > 0 {
				seenIDs[episodeID] = struct{}{}
			}
			seenNumbers[numberKey] = struct{}{}

			season := seasons[seasonNumber]
			if season == nil {
				season = &model.SeasonEntry{
					SeasonNumber: seasonNumber,
				}
				seasons[seasonNumber] = season
			}
			if episodeNumber == 1 {
				season.HasFirstEpisode = true
				season.FirstAirDate, _ = episode["aired"].(string)
			}
			// 采用最大集号保留编号空缺，
			// 不能因记录缺号就认定该季集数更少。
			if episodeNumber > season.EpisodeCount {
				season.EpisodeCount = episodeNumber
			}
		}

		pageCount++
		logger.Debug("TVDB 分页读取完成: tvdbID=%d, 页码=%s, 本页记录数=%d", seriesID, params.Get("page"), len(episodes))
		next, hasNext, err := tvdbNextPage(response, data)
		if err != nil {
			return nil, fmt.Errorf("TVDB 剧集分页解析失败（页 %d）: %w", page, err)
		}
		if !hasNext {
			break
		}
		endpoint, params, err = t.nextEpisodeRequest(endpoint, next)
		if err != nil {
			return nil, fmt.Errorf("TVDB 剧集分页链接不安全（页 %d）: %w", page, err)
		}
	}

	if len(seasons) == 0 {
		logger.Warn("%d 返回剧集数据，但没有可用的季度信息", seriesID)
		return nil, nil
	}
	counts := make(map[int]int, len(seasons))
	for number, season := range seasons {
		counts[number] = season.EpisodeCount
	}
	logger.Info("TVDB 剧集读取完成: tvdbID=%d, 页数=%d, 有效去重记录数=%d, 季集号上限=%v", seriesID, pageCount, len(seenNumbers), counts)
	result := make([]*model.SeasonEntry, 0, len(seasons))
	for _, season := range seasons {
		result = append(result, season)
		logger.Debug("%s 季 %d，集数: %d（计数来源: TVDB）", seriesName, season.SeasonNumber, season.EpisodeCount)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].SeasonNumber < result[j].SeasonNumber
	})
	return &model.SeriesEntry{Seasons: result}, nil
}

// tvdbNextPage 兼容响应顶层或 data 对象中的 links 字段。
// 兼容 TVDB 返回的两种位置；links 缺失表示当前页已完整，
// links 存在但格式错误时返回错误。
func tvdbNextPage(response, data map[string]any) (any, bool, error) {
	rawLinks, exists := response["links"]
	if !exists {
		rawLinks, exists = data["links"]
	}
	if !exists || rawLinks == nil {
		return nil, false, nil
	}
	links, ok := rawLinks.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("links 字段格式错误: %T", rawLinks)
	}
	next, exists := links["next"]
	if !exists || next == nil {
		return nil, false, nil
	}
	return next, true, nil
}

func (t *TVDBClient) nextEpisodeRequest(currentEndpoint string, next any) (string, url.Values, error) {
	if page, ok := tvdbPageNumber(next); ok {
		return currentEndpoint, url.Values{"page": {strconv.Itoa(page)}}, nil
	}

	link, ok := next.(string)
	if !ok || strings.TrimSpace(link) == "" {
		return "", nil, fmt.Errorf("next 字段格式错误: %T", next)
	}
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return "", nil, fmt.Errorf("next URL 无法解析: %w", err)
	}
	if parsed.Fragment != "" || parsed.User != nil || parsed.Host != "" && !t.sameTVDBOrigin(parsed) {
		return "", nil, fmt.Errorf("next URL 必须指向已配置的 TVDB 地址")
	}

	endpoint := parsed.Path
	if parsed.IsAbs() {
		base, err := url.Parse(t.baseURL)
		if err != nil {
			return "", nil, fmt.Errorf("TVDB 基础 URL 无法解析: %w", err)
		}
		basePath := strings.TrimRight(base.Path, "/")
		if basePath != "" && basePath != "/" {
			if endpoint == basePath {
				endpoint = "/"
			} else if strings.HasPrefix(endpoint, basePath+"/") {
				endpoint = strings.TrimPrefix(endpoint, basePath)
			} else {
				return "", nil, fmt.Errorf("next URL 路径不在已配置的 TVDB 地址下")
			}
		}
	}
	if endpoint == "" {
		endpoint = currentEndpoint
	}
	if endpoint != currentEndpoint {
		return "", nil, fmt.Errorf("next URL 不是当前剧集分页端点")
	}
	params := parsed.Query()
	if _, ok := tvdbPageNumber(params.Get("page")); !ok {
		return "", nil, fmt.Errorf("next URL 缺少有效 page 参数")
	}
	return endpoint, params, nil
}

func tvdbPageNumber(value any) (int, bool) {
	var page int
	switch value := value.(type) {
	case float64:
		if value < 0 || value != math.Trunc(value) || value > float64(int(^uint(0)>>1)) {
			return 0, false
		}
		page = int(value)
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || parsed < 0 {
			return 0, false
		}
		page = parsed
	case int:
		page = value
		if page < 0 {
			return 0, false
		}
	default:
		return 0, false
	}
	return page, true
}

func (t *TVDBClient) sameTVDBOrigin(next *url.URL) bool {
	base, err := url.Parse(t.baseURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(base.Scheme, next.Scheme) && strings.EqualFold(base.Host, next.Host)
}

func (t *TVDBClient) doJSON(ctx context.Context, method, endpoint string, body any, params url.Values, result any) error {
	token, err := t.getToken(ctx)
	if err != nil {
		return err
	}
	headers := map[string]string{"Authorization": "Bearer " + token}
	bodyBytes, err := t.apiClient.DoRequest(ctx, method, t.baseURL, endpoint, body, params, headers)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(bodyBytes, result); err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("TVDB 响应 JSON 解码失败，方法: %s, 端点: %s: %v", method, endpoint, err)
		} else {
			logger.Error("TVDB 响应 JSON 解码失败，方法: %s, 端点: %s: %v", method, endpoint, err)
		}
		return fmt.Errorf("TVDB 响应解码失败: %w", err)
	}
	return nil
}

func (t *TVDBClient) getToken(ctx context.Context) (string, error) {
	select {
	case t.tokenMu <- struct{}{}:
		defer func() { <-t.tokenMu }()
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("%w: %w", net.ErrMetadataTimeout, ctx.Err())
		}
		return "", ctx.Err()
	}
	if t.token != "" && time.Now().Add(TVDBTokenRefreshAhead).Before(t.tokenExp) {
		return t.token, nil
	}

	logger.Debug("TVDB token 不存在或即将过期，重新登录")
	body := map[string]string{"apikey": t.apiKey}
	responseBody, err := t.apiClient.DoRequest(ctx, http.MethodPost, t.baseURL, "/login", body, nil, nil)
	if err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("TVDB 登录请求失败: %v", err)
		} else {
			logger.Error("TVDB 登录请求失败: %v", err)
		}
		return "", fmt.Errorf("TVDB 登录失败: %w", err)
	}
	response := make(map[string]any)
	if err := json.Unmarshal(responseBody, &response); err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("TVDB 登录响应 JSON 解码失败: %v", err)
		} else {
			logger.Error("TVDB 登录响应 JSON 解码失败: %v", err)
		}
		return "", fmt.Errorf("TVDB 登录响应解码失败: %w", err)
	}
	data, ok := response["data"].(map[string]any)
	if !ok {
		logger.Error("TVDB 登录响应缺少有效的 data 字段")
		return "", fmt.Errorf("TVDB 登录响应缺少有效的 data 字段")
	}
	token, ok := data["token"].(string)
	if !ok || token == "" {
		logger.Error("TVDB 登录响应缺少 token")
		return "", fmt.Errorf("TVDB 登录响应缺少 token")
	}
	t.token = token
	t.tokenExp = time.Now().Add(TVDBTokenTTL)
	logger.Debug("TVDB token 获取成功")
	return t.token, nil
}
