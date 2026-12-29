package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"time"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
	"curetmdbanime/internal/processor"
	"curetmdbanime/internal/references"
)

// 负责处理电视剧相关的业务逻辑
type TVService struct {
	splitter seasonLogicProvider     // 剧集季分割器
	upstream *processor.UpstreamTMDB // 上游 TMDb API 客户端
}

type seasonLogicProvider interface {
	CachedLogicSeries(int) (*model.LogicSeries, bool)
	GetLogicSeries(context.Context, int, map[string]any, url.Values) (*model.LogicSeries, *model.ServiceError)
}

// 创建并返回一个 TVService 实例
func NewTVService() *TVService {
	return &TVService{
		splitter: processor.GetSeasonSplitterInstance(), // 获取季分割器单例
		upstream: processor.GetUpstreamTMDBInstance(),   // 获取上游 TMDb 客户端单例
	}
}

// 确保给定 tmdbID 的 LogicSeries 已加载到缓存
// 这是处理自定义剧集逻辑的前提
// 直接返回快照，避免缓存条目在查询后立即过期造成不一致。
func (s *TVService) ensureLogicLoaded(ctx context.Context, tmdbID int, params url.Values) (*model.LogicSeries, *model.ServiceError) {
	if logic, found := s.splitter.CachedLogicSeries(tmdbID); found {
		return logic, nil
	}
	metadataParams := maps.Clone(params)
	metadataParams.Del("append_to_response")
	original, err := s.upstream.GetTVDetail(ctx, tmdbID, metadataParams)
	if err != nil {
		return nil, err
	}
	if original == nil {
		return nil, model.NewServiceError(http.StatusNotFound, fmt.Sprintf("未找到 TMDB ID %d 的电视剧详情", tmdbID), nil)
	}
	return s.splitter.GetLogicSeries(ctx, tmdbID, original, params)
}

// 获取电视剧详情，并应用自定义逻辑
func (s *TVService) GetTVDetail(ctx context.Context, tmdbID int, params url.Values) (*model.TVShow, *model.ServiceError) {
	originalTVShowData, err := s.upstream.GetTVDetail(ctx, tmdbID, params)
	if err != nil {
		logger.Error("upstream.GetTVDetail 获取上游电视剧详情失败: %v", err)
		return nil, err
	}
	if originalTVShowData == nil {
		return nil, model.NewServiceError(http.StatusNotFound, fmt.Sprintf("未找到 TMDB ID %d 的电视剧详情", tmdbID), nil)
	}

	// 尝试获取自定义剧集逻辑
	logicSeriesData, err := s.splitter.GetLogicSeries(ctx, tmdbID, originalTVShowData, params)
	if err != nil {
		// 资料不足且没有完整旧结果时，三个详情接口统一保留错误，避免编号切回原始结构。
		if logicSeriesData == nil && errors.Is(err, references.ErrIncompleteReference) {
			return nil, err
		}
		if net.IsMetadataBusy(err) || references.IsIncompleteReference(err) {
			logger.Debug("获取剧集逻辑暂不可用: tmdbID=%d, 原因=%v", tmdbID, err)
		} else {
			logger.Warn("获取剧集逻辑失败: TMDB ID=%d, 错误=%v", tmdbID, err)
		}
		// 如果逻辑获取失败，继续使用原始数据，仅记录警告
	}

	// 合并原始 TMDb 数据和自定义逻辑，转换为 model.TVShow
	finalTVShow, err := s.applyTVLogicAndTransform(tmdbID, originalTVShowData, logicSeriesData)
	if err != nil {
		logger.Error("应用剧集逻辑并转换电视剧信息失败: TMDB ID=%d, 错误=%v", tmdbID, err)
		return nil, err
	}

	return finalTVShow, nil
}

// 合并原始 TMDb 电视剧数据和自定义 LogicSeries 数据
// 转换为最终的 model.TVShow 结构
func (s *TVService) applyTVLogicAndTransform(tmdbID int, originalTVShowData map[string]any, logicSeriesData *model.LogicSeries) (*model.TVShow, *model.ServiceError) {
	var tvShow model.TVShow
	if err := tvShow.Decode(originalTVShowData); err != nil {
		return nil, model.NewServiceError(http.StatusInternalServerError, "解码原始电视剧数据到 model.TVShow 失败", err)
	}

	// 如果存在自定义逻辑，则应用
	if logicSeriesData != nil {
		if logicSeriesData.Name != nil && (tvShow.Name == nil || *logicSeriesData.Name != *tvShow.Name) {
			tvShow.Name = logicSeriesData.Name
			logger.Debug("剧集名称已重写为: %s", *logicSeriesData.Name)
		}

		s.remapTVDetailEpisodeReferences(tmdbID, tvShow.Other, logicSeriesData)

		mergedSeasons := make([]model.Season, 0, len(logicSeriesData.Seasons)+1)
		season0 := s.findSeasonByNumber(tvShow.Seasons, 0)
		if season0 != nil {
			mergedSeasons = append(mergedSeasons, *season0)
		}

		for _, logicSeason := range logicSeriesData.Seasons {
			newSeason := model.Season{
				AirDate:      logicSeason.AirDate,
				EpisodeCount: logicSeason.EpisodeCount(),
				ID:           tmdbID*1000 + logicSeason.SeasonNumber,
				Name:         logicSeason.Name,
				Overview:     logicSeason.Overview,
				PosterPath:   logicSeason.PosterPath,
				SeasonNumber: logicSeason.SeasonNumber,
				VoteAverage:  logicSeason.VoteAverage,
			}
			airDate := ""
			if newSeason.AirDate != nil {
				airDate = *newSeason.AirDate
			}
			logger.Debug("季 %d 总集数=%d, 首播日期=%s", newSeason.SeasonNumber, *newSeason.EpisodeCount, airDate)
			mergedSeasons = append(mergedSeasons, newSeason)
		}

		tvShow.SetSeasons(mergedSeasons)
		logger.Info("剧集信息重写完成: TMDB ID=%d, 正片季数=%d, 总集数=%d", tmdbID, tvShow.NumberOfSeasons, tvShow.NumberOfEpisodes)
	}

	return &tvShow, nil
}

// 获取季详情，并应用自定义逻辑（如果可用）
func (s *TVService) GetSeasonDetail(ctx context.Context, tmdbID, seasonNumber int, params url.Values) (*model.Season, *model.ServiceError) {
	logicSeries, err := s.ensureLogicLoaded(ctx, tmdbID, params)
	if err != nil {
		if logicSeries == nil && errors.Is(err, references.ErrIncompleteReference) {
			return nil, err
		}
		if net.IsMetadataBusy(err) || references.IsIncompleteReference(err) {
			logger.Debug("加载剧集逻辑暂不可用: tmdbID=%d, 原因=%v", tmdbID, err)
		} else {
			logger.Warn("无法为剧集加载逻辑: TMDB ID=%d, 错误=%v", tmdbID, err)
		}
		if logicSeries == nil {
			if net.IsMetadataBusy(err) && ctx.Err() == nil {
				logger.WarnThrottled("季详情繁忙回退", 30*time.Second, "分季构建暂不可用，返回原始季详情: tmdbID=%d, 季号=%d, 原因=本地配额繁忙", tmdbID, seasonNumber)
				return s.getUpstreamSeasonDetail(ctx, tmdbID, seasonNumber, params)
			}
			return nil, err
		}
	}

	if logicSeries != nil {

		// 尝试合并并返回逻辑季信息
		logicSeason, mergeErr := s.fetchAndMergeLogicSeasonEpisodes(ctx, tmdbID, seasonNumber, params, logicSeries)
		if mergeErr != nil {
			return nil, model.NewServiceError(http.StatusBadGateway, "合并逻辑季剧集失败", mergeErr)
		}
		if logicSeason != nil {
			return logicSeason, nil
		}
	}

	// 如果没有自定义逻辑，则获取上游季详情
	return s.getUpstreamSeasonDetail(ctx, tmdbID, seasonNumber, params)
}

// 获取原始季的剧集数据
// 根据 LogicSeries 进行剧集重映射和聚合，生成逻辑季的 model.Season
// 来源包含剧集 ID，避免显式跨剧引用发生冲突。
type episodeSource struct {
	kind       string
	id, season int
}

func mappingSource(tmdbID int, mapping *model.EpisodeMap) (episodeSource, error) {
	id := tmdbID
	if mapping.TMDBID != nil {
		id = *mapping.TMDBID
	}
	if mapping.Type == "tv" && mapping.SeasonNumber != nil {
		return episodeSource{kind: "tv", id: id, season: *mapping.SeasonNumber}, nil
	}
	if mapping.Type == "movie" && mapping.TMDBID != nil {
		return episodeSource{kind: "movie", id: id, season: -1}, nil
	}
	return episodeSource{}, fmt.Errorf("invalid episode source: %+v", mapping)
}

func (s *TVService) fetchAndMergeLogicSeasonEpisodes(ctx context.Context, tmdbID, seasonNumber int, params url.Values, logicSeries *model.LogicSeries) (*model.Season, error) {
	logicSeason := logicSeries.SeasonInfo(seasonNumber)
	if logicSeason == nil {
		return nil, nil
	}
	wanted := make(map[episodeSource]map[int]struct{})
	for _, mapping := range logicSeason.EpisodesMap {
		source, err := mappingSource(tmdbID, mapping)
		if err != nil {
			return nil, err
		}
		if wanted[source] == nil {
			wanted[source] = make(map[int]struct{})
		}
		wanted[source][mapping.EpisodeNum()] = struct{}{}
	}
	// 相同映射按相同顺序请求来源，多个客户端才能共享同一批正在进行的下载。
	sources := slices.Collect(maps.Keys(wanted))
	slices.SortFunc(sources, func(a, b episodeSource) int {
		return cmp.Or(cmp.Compare(a.id, b.id), cmp.Compare(a.season, b.season), cmp.Compare(a.kind, b.kind))
	})
	results, err := net.FetchBatch(ctx, len(sources), net.TMDBMetadataConcurrency, func(ctx context.Context, i int) (map[int]model.Episode, error) {
		source := sources[i]
		return s.fetchSourceEpisodes(ctx, source, params, wanted[source])
	})
	if err != nil {
		return nil, err
	}
	bySource := make(map[episodeSource]map[int]model.Episode, len(sources))
	for i, source := range sources {
		bySource[source] = results[i]
	}
	finalEpisodes := make([]model.Episode, 0, len(logicSeason.EpisodesMap))
	for order, mapping := range logicSeason.EpisodesMap {
		source, _ := mappingSource(tmdbID, mapping)
		episode, found := bySource[source][mapping.EpisodeNum()]
		if !found {
			return nil, fmt.Errorf("missing mapped episode: source=%+v episode=%d", source, mapping.EpisodeNum())
		}
		episode.SeasonNumber, episode.EpisodeNumber = seasonNumber, order
		finalEpisodes = append(finalEpisodes, episode)
	}
	sort.Slice(finalEpisodes, func(i, j int) bool { return finalEpisodes[i].EpisodeNumber < finalEpisodes[j].EpisodeNumber })
	return &model.Season{
		AirDate: logicSeason.AirDate, Episodes: finalEpisodes, EpisodeCount: logicSeason.EpisodeCount(),
		Name: logicSeason.Name, Overview: logicSeason.Overview, ID: tmdbID*1000 + seasonNumber,
		PosterPath: logicSeason.PosterPath, SeasonNumber: seasonNumber,
	}, nil
}

func (s *TVService) fetchSourceEpisodes(ctx context.Context, source episodeSource, params url.Values, wanted map[int]struct{}) (map[int]model.Episode, error) {
	if source.kind == "tv" {
		return s.upstream.GetMappedSeasonEpisodes(ctx, source.id, source.season, params, wanted)
	}
	data, err := s.upstream.GetMovieDetail(ctx, source.id, params)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, fmt.Errorf("missing source data: %+v", source)
	}
	var episode model.Episode
	if err := episode.Decode(data); err != nil {
		return nil, err
	}
	return map[int]model.Episode{source.id: episode}, nil
}

// 从上游 TMDb 获取季详情
func (s *TVService) getUpstreamSeasonDetail(ctx context.Context, tmdbID, seasonNumber int, params url.Values) (*model.Season, *model.ServiceError) {
	upstreamSeasonData, err := s.upstream.GetSeasonDetail(ctx, tmdbID, seasonNumber, params)
	if err != nil {
		logger.Error("获取上游季详情失败: TMDB ID=%d, 季号=%d, 错误=%v", tmdbID, seasonNumber, err)
		return nil, err
	}
	if upstreamSeasonData == nil {
		return nil, model.NewServiceError(http.StatusNotFound, fmt.Sprintf("未找到 TMDB ID %d, 季号 %d 的季详情", tmdbID, seasonNumber), nil)
	}

	var season model.Season
	if err := season.Decode(upstreamSeasonData); err != nil {
		return nil, model.NewServiceError(http.StatusInternalServerError, "解码上游季信息到 model.Season 失败", err)
	}
	return &season, nil
}

// 获取剧集详情，并应用自定义逻辑（如果可用）
func (s *TVService) GetEpisodeDetail(ctx context.Context, tmdbID, seasonNumber, episodeNumber int, params url.Values) (*model.Episode, *model.ServiceError) {
	logicSeries, err := s.ensureLogicLoaded(ctx, tmdbID, params)
	if err != nil {
		if logicSeries == nil && errors.Is(err, references.ErrIncompleteReference) {
			return nil, err
		}
		if net.IsMetadataBusy(err) || references.IsIncompleteReference(err) {
			logger.Debug("加载剧集逻辑暂不可用: tmdbID=%d, 原因=%v", tmdbID, err)
		} else {
			logger.Warn("无法为剧集加载逻辑: TMDB ID=%d, 错误=%v", tmdbID, err)
		}
	}

	if logicSeries != nil {

		// 尝试获取并应用逻辑剧集信息
		logicEpisode, serviceErr := s.fetchAndApplyLogicEpisodeDetail(ctx, tmdbID, seasonNumber, episodeNumber, params, logicSeries)
		if serviceErr != nil {
			return nil, serviceErr
		}
		if logicEpisode != nil {
			return logicEpisode, nil
		}
	}
	// 获取上游剧集详情
	return s.getUpstreamEpisodeDetail(ctx, tmdbID, seasonNumber, episodeNumber, params)
}

// 根据 LogicSeries 的剧集映射
// 获取上游剧集详情，并转换为逻辑剧集信息
func (s *TVService) fetchAndApplyLogicEpisodeDetail(ctx context.Context, tmdbID int, seasonNumber int, episodeNumber int, params url.Values, logicSeries *model.LogicSeries) (*model.Episode, *model.ServiceError) {
	logicSeasonInfo := logicSeries.SeasonInfo(seasonNumber)
	if logicSeasonInfo != nil {
		if episodeMapping, ok := logicSeasonInfo.EpisodesMap[episodeNumber]; ok {
			logger.Info("提供虚拟单集: TMDB ID=%d, 季号=%d, 剧集号=%d", tmdbID, seasonNumber, episodeNumber)

			if episodeMapping.Type == "movie" && episodeMapping.TMDBID != nil {
				logger.Info("虚拟单集: TMDB ID=%d, 季号=%d, 剧集号=%d, 重定向至电影: TMDB ID=%d", tmdbID, seasonNumber, episodeNumber, *episodeMapping.TMDBID)
			}

			sourceID := tmdbID
			if episodeMapping.TMDBID != nil {
				sourceID = *episodeMapping.TMDBID
			}
			upstreamEpisode, err := s.getUpstreamEpisodeDetail(ctx, sourceID, episodeMapping.SeasonNum(), episodeMapping.EpisodeNum(), params)
			if err != nil {
				return nil, err
			}
			upstreamEpisode.SeasonNumber = seasonNumber
			upstreamEpisode.EpisodeNumber = episodeNumber
			return upstreamEpisode, nil
		}
	}
	return nil, nil // 未找到自定义逻辑
}

// 从上游 TMDb 获取剧集详情
func (s *TVService) getUpstreamEpisodeDetail(ctx context.Context, tmdbID int, seasonNumber int, episodeNumber int, params url.Values) (*model.Episode, *model.ServiceError) {
	var upstreamData map[string]any
	var err *model.ServiceError

	if seasonNumber < 0 && episodeNumber > 0 {
		upstreamData, err = s.upstream.GetMovieDetail(ctx, episodeNumber, params)
	} else {
		upstreamData, err = s.upstream.GetEpisodeDetail(ctx, tmdbID, seasonNumber, episodeNumber, params)
	}
	if err != nil {
		logger.Error("获取上游剧集详情失败: TMDB ID=%d, 季号=%d, 剧集号=%d, 错误=%v", tmdbID, seasonNumber, episodeNumber, err)
		return nil, err
	}
	if upstreamData == nil {
		return nil, model.NewServiceError(http.StatusNotFound, fmt.Sprintf("未找到 TMDB ID %d, 季号 %d, 剧集号 %d 的剧集详情", tmdbID, seasonNumber, episodeNumber), nil)
	}

	var episode model.Episode
	if err := episode.Decode(upstreamData); err != nil {
		return nil, model.NewServiceError(http.StatusInternalServerError, "解码上游剧集信息到 model.Episode 失败", err)
	}
	return &episode, nil
}

// 重映射电视剧详情中的剧集引用字段
// 根据自定义逻辑映射表，更新季号和集号
func (s *TVService) remapTVDetailEpisodeReferences(tmdbID int, other map[string]any, logic *model.LogicSeries) {
	if len(other) == 0 {
		return
	}

	// 定义需要重映射的字段列表
	fieldsToRemap := []string{
		"last_episode_to_air",
		"next_episode_to_air",
	}

	for _, field := range fieldsToRemap {
		remapSingleEpisodeField(tmdbID, other, field, logic)
	}
}

// 重映射单个剧集引用字段
// 如果字段存在且其原始季号/集号在映射表中，则更新为逻辑季号/集号
// 返回是否成功进行了重映射
func remapSingleEpisodeField(tmdbID int, other map[string]any, key string, logic *model.LogicSeries) bool {
	rawEpisode, exists := other[key]
	if !exists {
		logger.Debug("字段 %s 不存在", key)
		return false
	}

	episodeMap, ok := rawEpisode.(map[string]any)
	if !ok {
		logger.Debug("%s 字段类型异常，期望 map[string]any，实际=%T", key, rawEpisode)
		return false
	}

	seasonNumber := collection.GetInt(episodeMap, "season_number")
	episodeNumber := collection.GetInt(episodeMap, "episode_number")
	if seasonNumber < 0 || episodeNumber < 0 {
		return false
	}

	if mapped, found := logic.MappedEpisode(tmdbID, model.IntPair{Season: seasonNumber, Episode: episodeNumber}); found {
		episodeMap["season_number"] = mapped.Season
		episodeMap["episode_number"] = mapped.Episode
		if mapped.Season != seasonNumber || mapped.Episode != episodeNumber {
			logger.Debug("更新剧集引用: tmdbID=%d, 字段=%s, 原值=S%02dE%02d, 新值=S%02dE%02d", tmdbID, key, seasonNumber, episodeNumber, mapped.Season, mapped.Episode)
		}
		return true
	}

	return false
}

// 在 Season 切片中按季号查找季
func (s *TVService) findSeasonByNumber(seasons []model.Season, number int) *model.Season {
	for i := range seasons {
		if seasons[i].SeasonNumber == number {
			return &seasons[i]
		}
	}
	return nil
}
