package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/config"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
)

// 定义 UpstreamTMDB 的单例实例和 Once 对象
var (
	upstreamTMDBInstance *UpstreamTMDB
	once                 sync.Once
)

// 负责与 TMDB API 交互
type UpstreamTMDB struct {
	httpClient *http.Client
	requestMu  sync.Mutex
	inflight   map[string]*detailRequest
	seasons    seasonCache
}

type detailRequest struct {
	done         chan struct{}
	cancel       context.CancelFunc
	waiters      int
	mappedSeason *int
	result       *detailResponse
	err          *model.ServiceError
}

type detailResponse struct {
	body      []byte
	season    *seasonResponse
	fromCache bool
}

// 创建一个 TMDB 上游客户端实例
func NewUpstreamTMDB() *UpstreamTMDB {
	return &UpstreamTMDB{
		httpClient: net.GetHTTPClient(net.ClientOptions{UseProxy: true, MetadataSource: net.MetadataSourceTMDB}),
	}
}

// 返回 UpstreamTMDB 单例
func GetUpstreamTMDBInstance() *UpstreamTMDB {
	once.Do(func() {
		upstreamTMDBInstance = NewUpstreamTMDB()
	})
	return upstreamTMDBInstance
}

func tmdbURL(path string, params url.Values) string {
	fullURL := fmt.Sprintf("%s/3/%s", config.AppSettings.TmdbAPIURL, path)
	if len(params) > 0 {
		fullURL += "?" + params.Encode()
	}
	return fullURL
}

func (u *UpstreamTMDB) fetch(ctx context.Context, fullURL string) ([]byte, *model.ServiceError) {
	resp, err := net.GetResponse(ctx, u.httpClient, fullURL, nil)
	if err != nil {
		return nil, model.NewServiceError(http.StatusInternalServerError, "上游请求失败", err)
	}
	if resp == nil {
		return nil, model.NewServiceError(http.StatusInternalServerError, "HTTP 响应为空", err)
	}

	bodyBytes, err := net.ReadResponseBody(resp)
	if err != nil {
		return nil, model.NewServiceError(http.StatusInternalServerError, "读取响应体错误", err)
	}

	if resp.StatusCode != http.StatusOK {
		result, decodeErr := decodeTMDB(bodyBytes, nil)
		if decodeErr != nil {
			return nil, decodeErr
		}
		var se model.ServiceError
		if err = se.Decode(result); err != nil {
			return nil, model.NewServiceError(http.StatusInternalServerError, "结构体转换错误", err)
		}
		se.Code = resp.StatusCode
		return nil, &se
	}
	return bodyBytes, nil
}

// 普通详情只共享下载。虚拟季还共享本轮下载的只读集号索引。
func (u *UpstreamTMDB) fetchShared(ctx context.Context, fullURL string, mappedSeason *int) (*detailResponse, *model.ServiceError) {
	if err := ctx.Err(); err != nil {
		return nil, model.NewServiceError(http.StatusRequestTimeout, "等待上游请求取消", err)
	}
	// 查缓存和登记下载共用一把锁，避免重复取源或加入刚取消的请求。
	u.requestMu.Lock()
	if mappedSeason != nil {
		if cached := u.seasons.get(fullURL); cached != nil {
			u.requestMu.Unlock()
			return &detailResponse{season: cached, fromCache: true}, nil
		}
	}
	if u.inflight == nil {
		u.inflight = make(map[string]*detailRequest)
	}
	request := u.inflight[fullURL]
	if request == nil {
		requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logicBuildTimeout)
		request = &detailRequest{done: make(chan struct{}), cancel: cancel}
		u.inflight[fullURL] = request
		go u.downloadDetail(requestCtx, fullURL, request)
	}
	request.waiters++
	if mappedSeason != nil {
		request.mappedSeason = mappedSeason
	}
	u.requestMu.Unlock()

	select {
	case <-ctx.Done():
		u.requestMu.Lock()
		request.waiters--
		if request.waiters == 0 && u.inflight[fullURL] == request {
			delete(u.inflight, fullURL)
			request.cancel()
		}
		u.requestMu.Unlock()
		return nil, model.NewServiceError(http.StatusRequestTimeout, "等待上游请求取消", ctx.Err())
	case <-request.done:
		return request.result, request.err
	}
}

func (u *UpstreamTMDB) downloadDetail(ctx context.Context, key string, request *detailRequest) {
	defer request.cancel()
	body, err := u.fetch(ctx, key)
	response := &detailResponse{body: body}
	u.requestMu.Lock()
	if number := request.mappedSeason; err == nil && number != nil && u.inflight[key] == request {
		// 构建索引期间同一 URL 仍可加入本轮，其他 URL 无需等待。
		u.requestMu.Unlock()
		response.season = newSeasonResponse(key, *number, body)
		index, indexErr := response.season.index()
		u.requestMu.Lock()
		if indexErr == nil && len(index) > 0 && u.inflight[key] == request {
			u.seasons.put(response.season)
		}
	}
	// 旧下载完成时，同一 URL 可能已开始下一轮。只唤醒本轮等待者。
	if u.inflight[key] == request {
		delete(u.inflight, key)
	}
	request.result, request.err = response, err
	close(request.done)
	u.requestMu.Unlock()
}

func decodeTMDB(bodyBytes []byte, requestErr *model.ServiceError) (map[string]any, *model.ServiceError) {
	if requestErr != nil {
		return nil, requestErr
	}
	var result map[string]any
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return nil, model.NewServiceError(http.StatusInternalServerError, "解析 JSON 响应错误", err)
	}

	seasons, _ := result["seasons"].([]any)
	episodes, _ := result["episodes"].([]any)
	logger.Debug("TMDB 响应: ID=%d, 字节数=%d, 字段数=%d, 季列表长度=%d, 集列表长度=%d",
		collection.GetInt(result, "id"), len(bodyBytes), len(result), len(seasons), len(episodes))
	return result, nil
}

func (u *UpstreamTMDB) sharedDetails(ctx context.Context, fullURL string) (map[string]any, *model.ServiceError) {
	if net.HasMetadataBudget(ctx) {
		return decodeTMDB(u.fetch(ctx, fullURL))
	}
	response, err := u.fetchShared(ctx, fullURL, nil)
	if err != nil {
		return nil, err
	}
	return decodeTMDB(response.body, nil)
}

// 获取指定 TMDB ID 电视剧详情
func (u *UpstreamTMDB) GetTVDetail(ctx context.Context, tmdbID int, params url.Values) (map[string]any, *model.ServiceError) {
	query := make(url.Values, len(params)+1)
	maps.Copy(query, params)
	// TMDB 接收逗号分隔的列表，客户端也可能将多个扩展分开传入。
	appendToResponse := strings.Join(query["append_to_response"], ",")
	if appendToResponse == "" {
		appendToResponse = "external_ids"
	} else if !strings.Contains(","+appendToResponse+",", ",external_ids,") {
		appendToResponse += ",external_ids"
	}
	query.Set("append_to_response", appendToResponse)

	path := fmt.Sprintf("tv/%d", tmdbID)
	return u.sharedDetails(ctx, tmdbURL(path, query))
}

func seasonURL(tmdbID, seasonNumber int, params url.Values) string {
	return tmdbURL(fmt.Sprintf("tv/%d/season/%d", tmdbID, seasonNumber), params)
}

// 普通季只共享进行中的下载，直接返回上游的完整响应。
func (u *UpstreamTMDB) GetSeasonDetail(ctx context.Context, tmdbID, seasonNumber int, params url.Values) (map[string]any, *model.ServiceError) {
	return u.sharedDetails(ctx, seasonURL(tmdbID, seasonNumber, params))
}

// 获取指定电视剧特定季度特定剧集详情
func (u *UpstreamTMDB) GetEpisodeDetail(ctx context.Context, tmdbID int, seasonNumber int, episodeNumber int, params url.Values) (map[string]any, *model.ServiceError) {
	path := fmt.Sprintf("tv/%d/season/%d/episode/%d", tmdbID, seasonNumber, episodeNumber)
	return u.sharedDetails(ctx, tmdbURL(path, params))
}

// 获取指定 TMDB ID 电影详情
func (u *UpstreamTMDB) GetMovieDetail(ctx context.Context, tmdbID int, params url.Values) (map[string]any, *model.ServiceError) {
	path := fmt.Sprintf("movie/%d", tmdbID)
	result, err := u.sharedDetails(ctx, tmdbURL(path, params))
	if err != nil {
		return nil, err
	}
	if result != nil {
		collection.RenameKeysInPlace(
			result,
			map[string]string{
				"release_date":  "air_date",
				"title":         "name",
				"backdrop_path": "still_path",
			},
		)
		result["season_number"] = -1
		result["episode_number"] = tmdbID
	}
	return result, nil
}
