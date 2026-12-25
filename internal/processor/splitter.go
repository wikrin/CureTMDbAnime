package processor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/patrickmn/go-cache"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/config"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
	"curetmdbanime/internal/references"
)

// 逻辑缓存默认过期时间
const (
	logicCacheTTL     = 5 * time.Hour
	logicBuildTimeout = 30 * time.Second
	// 将最近一次完整修正映射额外保留一个缓存周期。
	logicLastGoodTTL = 2 * logicCacheTTL
)

var (
	seasonSplitterInstance *SeasonSplitter
	seasonSplitterOnce     sync.Once
)

// 获取 SeasonSplitter 单例
func GetSeasonSplitterInstance() *SeasonSplitter {
	seasonSplitterOnce.Do(func() {
		seasonSplitterInstance = &SeasonSplitter{
			cureTMDb:     references.NewCureTMDb(),
			bangumiAPI:   references.NewBangumiAPIClient(),
			tvdbAPI:      references.NewTVDBClient(),
			upstreamTMDB: GetUpstreamTMDBInstance(),
			logicCache:   cache.New(logicCacheTTL, 10*time.Minute), // 缓存共享于所有请求
		}
	})
	return seasonSplitterInstance
}

// 处理剧集季分割逻辑
type SeasonSplitter struct {
	cureTMDb      *references.CureTMDb
	bangumiAPI    *references.BangumiAPIClient
	tvdbAPI       *references.TVDBClient
	upstreamTMDB  *UpstreamTMDB
	logicCache    *cache.Cache
	lastGoodCache *cache.Cache
	buildMu       sync.Mutex
	builds        map[int]*logicBuild
}

// 构建由分季器持有，不属于首个调用方。关闭 done 通道后，
// 不可变结果对所有等待者可见，各调用方可以独立取消等待。
type logicBuild struct {
	done  chan struct{}
	logic *model.LogicSeries
	err   *model.ServiceError
}

// 结构，去重时追踪剧集信息及其在可修改结构中的引用
type augmentedEpisode struct {
	Episode           map[string]any // 剧集数据（引用原始 map）
	OriginalSeasonIdx int            // 原始 seasons 列表索引
	OriginalEpIdx     int            // 原始 episodes 列表索引
	SeasonNumber      int            // 剧集所属 season_number
}

// 返回剧集在原始 seasons/episodes 中的槽位索引
func (ae augmentedEpisode) slot() struct{ SeasonIdx, EpIdx int } {
	return struct{ SeasonIdx, EpIdx int }{ae.OriginalSeasonIdx, ae.OriginalEpIdx}
}

// 是否比另一个剧集占据更早的原始槽位
// 规则: 先比较 SeasonIdx，再比较 EpIdx
func (ae augmentedEpisode) isEarlierThan(other augmentedEpisode) bool {
	if ae.OriginalSeasonIdx != other.OriginalSeasonIdx {
		return ae.OriginalSeasonIdx < other.OriginalSeasonIdx
	}
	return ae.OriginalEpIdx < other.OriginalEpIdx
}

// 是否拥有更好的内容完整度
// 规则: 完整度分更高者优先；分数相同时，保留更早槽位，确保行为稳定
func (ae augmentedEpisode) isBetterContentThan(other augmentedEpisode) bool {
	score := completenessScore(ae.Episode)
	otherScore := completenessScore(other.Episode)
	if score != otherScore {
		return score > otherScore
	}
	return ae.isEarlierThan(other)
}

// 获取内部逻辑缓存实例
func (ss *SeasonSplitter) GetLogicCache() *cache.Cache {
	ss.buildMu.Lock()
	defer ss.buildMu.Unlock()
	ss.initLogicCacheLocked()
	return ss.logicCache
}

func (ss *SeasonSplitter) initLogicCacheLocked() {
	if ss.logicCache == nil {
		ss.logicCache = cache.New(logicCacheTTL, 10*time.Minute)
	}
	if ss.lastGoodCache == nil {
		ss.lastGoodCache = cache.New(logicLastGoodTTL, 10*time.Minute)
	}
	if ss.builds == nil {
		ss.builds = make(map[int]*logicBuild)
	}
}

// checkedUnmodified 区分已完成且无需修正的检查与缓存未命中；
// 检查失败时不保存该标记，以便后续重试。
type checkedUnmodified struct{}

// CachedLogicSeries 返回完整检查的结果；当 found 为 true 且剧集为空时，
// 表示参照检查已完成，并决定保留上游结构。
func (ss *SeasonSplitter) CachedLogicSeries(tmdbID int) (*model.LogicSeries, bool) {
	entry, found := ss.GetLogicCache().Get(fmt.Sprintf("logic_series_%d", tmdbID))
	if !found {
		return nil, false
	}
	switch result := entry.(type) {
	case *model.LogicSeries:
		return result, true
	case checkedUnmodified:
		return nil, true
	default:
		return nil, false
	}
}

// MappingSnapshot 返回当前映射，或刷新失败时使用的有期限的备用快照；
// 读取快照不会发起来源查询。
func (ss *SeasonSplitter) MappingSnapshot(tmdbID int) *model.LogicSeries {
	if logic, found := ss.CachedLogicSeries(tmdbID); found {
		return logic
	}
	ss.buildMu.Lock()
	defer ss.buildMu.Unlock()
	ss.initLogicCacheLocked()
	entry, _ := ss.lastGoodCache.Get(fmt.Sprintf("logic_series_%d", tmdbID))
	logic, _ := entry.(*model.LogicSeries)
	if logic != nil {
		logger.Debug("读取备用分季映射: tmdbID=%d", tmdbID)
	}
	return logic
}

// GetLogicSeries 按 ID 合并构建；调用方只控制自己的等待，
// 共享任务保留请求上下文值，并使用独立且有上限的执行时间。
func (ss *SeasonSplitter) GetLogicSeries(ctx context.Context, tmdbID int, originalInfo map[string]any, params url.Values) (*model.LogicSeries, *model.ServiceError) {
	if err := ctx.Err(); err != nil {
		return nil, model.NewServiceError(http.StatusRequestTimeout, "等待剧集逻辑取消", err)
	}
	cacheKey := fmt.Sprintf("logic_series_%d", tmdbID)
	ss.buildMu.Lock()
	ss.initLogicCacheLocked()
	if cachedLogic, found := ss.logicCache.Get(cacheKey); found {
		switch logic := cachedLogic.(type) {
		case *model.LogicSeries:
			logger.Debug("分季缓存命中: tmdbID=%d, 结果=已修正", tmdbID)
			ss.buildMu.Unlock()
			return logic, nil
		case checkedUnmodified:
			logger.Debug("分季缓存命中: tmdbID=%d, 结果=无需修正", tmdbID)
			ss.buildMu.Unlock()
			return nil, nil
		}
	}
	build := ss.builds[tmdbID]
	if build == nil {
		build = &logicBuild{done: make(chan struct{})}
		ss.builds[tmdbID] = build
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logicBuildTimeout)
		buildParams := make(url.Values, len(params))
		for key, values := range params {
			if key == "append_to_response" {
				continue
			}
			buildParams[key] = slices.Clone(values)
		}
		go func() {
			defer cancel()
			started := time.Now()
			logger.Debug("开始共享分季构建: tmdbID=%d, 构建超时=%s", tmdbID, logicBuildTimeout)
			logic, err := ss.processTV(buildCtx, tmdbID, originalInfo, buildParams)
			if buildCtx.Err() != nil {
				logic, err = nil, buildCtx.Err()
			}
			ss.buildMu.Lock()
			defer ss.buildMu.Unlock()
			build.logic = logic
			if err != nil {
				build.err = model.NewServiceError(http.StatusInternalServerError, "构建剧集逻辑失败", err)
				if previous, found := ss.lastGoodCache.Get(cacheKey); found {
					build.logic, _ = previous.(*model.LogicSeries)
				}
			} else if logic != nil {
				ss.logicCache.Set(cacheKey, logic, cache.DefaultExpiration)
				ss.lastGoodCache.Set(cacheKey, logic, cache.DefaultExpiration)
			} else if originalInfo != nil {
				ss.logicCache.Set(cacheKey, checkedUnmodified{}, cache.DefaultExpiration)
				ss.lastGoodCache.Delete(cacheKey)
			}
			outcome := "未检查"
			outputCounts := make(map[int]int)
			if build.logic != nil {
				for _, season := range build.logic.Seasons {
					outputCounts[season.SeasonNumber] = len(season.EpisodesMap)
				}
			}
			if build.logic == nil && originalInfo != nil {
				var originalShow model.TVShow
				if originalShow.Decode(originalInfo) == nil {
					outputCounts = originalShow.SeasonEpisodeCounts()
				}
			}
			if err != nil {
				outcome = "失败"
				if build.logic != nil {
					_, expires, _ := ss.lastGoodCache.GetWithExpiration(cacheKey)
					if net.IsMetadataBusy(err) {
						logger.WarnThrottled("分季备用映射", 30*time.Second, "分季刷新失败，沿用最近完整映射: tmdbID=%d, 原因=%v, 备用映射剩余有效期=%s", tmdbID, err, time.Until(expires).Round(time.Second))
					} else {
						logger.Warn("分季刷新失败，沿用最近完整映射: tmdbID=%d, 原因=%v, 备用映射剩余有效期=%s", tmdbID, err, time.Until(expires).Round(time.Second))
					}
				} else {
					if net.IsMetadataBusy(err) {
						logger.WarnThrottled("分季构建失败", 30*time.Second, "分季构建失败，保留原始结构且不缓存失败结果: tmdbID=%d, 原因=%v", tmdbID, err)
					} else {
						logger.Warn("分季构建失败，保留原始结构且不缓存失败结果: tmdbID=%d, 原因=%v", tmdbID, err)
					}
				}
			} else if logic != nil {
				outcome = "已修正"
			} else if originalInfo != nil {
				outcome = "保留原始结构"
			}
			logger.Info("分季构建完成: tmdbID=%d, 结果=%s, 输出结构=%v, 耗时=%s", tmdbID, outcome, outputCounts, time.Since(started).Round(time.Millisecond))
			delete(ss.builds, tmdbID)
			close(build.done)
		}()
	} else {
		logger.Debug("复用进行中的分季构建: tmdbID=%d", tmdbID)
	}
	ss.buildMu.Unlock()
	select {
	case <-ctx.Done():
		logger.Debug("调用方取消等待，共享构建继续: tmdbID=%d", tmdbID)
		return nil, model.NewServiceError(http.StatusRequestTimeout, "等待剧集逻辑取消", ctx.Err())
	case <-build.done:
		return build.logic, build.err
	}
}

func metadataBuildAborted(err error) bool {
	return net.IsMetadataBusy(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// 从 CureTMDb 获取剧集信息
func (ss *SeasonSplitter) fetchCureTMDbEntry(ctx context.Context, tvShow model.TVShow) (*model.SeriesEntry, error) {
	res, err := ss.cureTMDb.GetSeasonInfo(ctx, tvShow.ID)
	if err != nil {
		return nil, err
	}
	if len(res) == 0 {
		return nil, nil
	}
	var entry model.SeriesEntry
	if err := entry.Decode(res); err != nil {
		return nil, err
	}
	return &entry, nil
}

// 处理季数为2时的特殊逻辑
// 返回: shouldSkip (是否跳过后续处理), err (错误信息)
func (ss *SeasonSplitter) handleTwoSeasonsCheck(ctx context.Context, tvShow model.TVShow) (bool, error) {
	airDate := tvShow.AirdateByValidOrder(2)
	if airDate == nil {
		airDate = tvShow.FindAirdateBySeasonNumber(2)
	}
	if airDate == nil {
		airDate = tvShow.FirstAirDate
	}
	if airDate == nil {
		return false, nil
	}

	bangumiItems, err := ss.bangumiAPI.Search(ctx, *tvShow.OriginalName, airDate)
	if err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("Bangumi API 搜索 seasonCount=2 失败: %v", err)
		} else {
			logger.Error("Bangumi API 搜索 seasonCount=2 失败: %v", err)
		}
		return false, err
	}

	if len(bangumiItems) == 0 {
		return false, nil
	}

	item := bangumiItems[0]
	if item == nil {
		return false, nil
	}

	// 提取季号
	nameCN, okCN := item[references.BangumiNameCN].(string)
	name, okName := item[references.BangumiName].(string)
	if !okCN || !okName {
		return false, nil
	}

	seasonNum := ss.bangumiAPI.ExtractSeasonNumber(nameCN, name)
	if seasonNum != 1 {
		return false, nil
	}

	// 检查 ID 类型并验证序列性
	idVal, ok := item[references.BangumiResponseID].(float64)
	if !ok {
		return false, nil
	}

	isSequential, err := ss.bangumiAPI.IsFirstEpisodeSequential(ctx, int(idVal))
	if err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("Bangumi API GetSortAndEp 失败: %v", err)
		} else {
			logger.Error("Bangumi API GetSortAndEp 失败: %v", err)
		}
		return false, err
	}

	return !isSequential, nil
}

// 执行通用的 Bangumi 搜索并获取季信息
func (ss *SeasonSplitter) fetchBangumiEntry(ctx context.Context, tvShow model.TVShow) (*model.SeriesEntry, error) {
	bangumiItems, err := ss.bangumiAPI.Search(ctx, *tvShow.OriginalName, tvShow.FirstAirDate)
	if err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("Bangumi API 通用搜索季信息 (seasonCount < 3) 失败: %v", err)
		} else {
			logger.Error("Bangumi API 通用搜索季信息 (seasonCount < 3) 失败: %v", err)
		}
		return nil, err
	}

	if len(bangumiItems) == 0 {
		return nil, nil
	}

	seriesEntry, err := ss.bangumiAPI.SeasonInfo(ctx, bangumiItems[0])
	if err != nil {
		return nil, fmt.Errorf("Bangumi API SeasonInfo 通用搜索后失败: %w", err)
	}

	return seriesEntry, nil
}

type seriesReference struct {
	*model.SeriesEntry
	source string
}

// 自动参照返回 stop 时，跳过后续来源并保留原始分季。
type referenceSource func(context.Context, model.TVShow) (entry *model.SeriesEntry, stop bool, err error)

type bangumiReferenceSource struct {
	checkTwoSeasons func(context.Context, model.TVShow) (bool, error)
	fetch           func(context.Context, model.TVShow) (*model.SeriesEntry, error)
}

func (source bangumiReferenceSource) lookup(ctx context.Context, tvShow model.TVShow) (*model.SeriesEntry, bool, error) {
	var checkErr error
	if tvShow.ValidSeasonCount() == 2 {
		shouldSkip, err := source.checkTwoSeasons(ctx, tvShow)
		if err != nil {
			if metadataBuildAborted(err) {
				return nil, false, err
			}
			checkErr = err
			logger.Warn("分季依据 bangumi 2季特殊检查失败，继续通用查询: %v", err)
		} else if shouldSkip {
			return nil, true, nil
		}
	}
	entry, fetchErr := source.fetch(ctx, tvShow)
	if checkErr != nil {
		if entry != nil && fetchErr == nil {
			return entry, false, nil
		}
		return nil, false, errors.Join(checkErr, fetchErr)
	}
	return entry, false, fetchErr
}

// 按固定的 CureTMDb 和用户配置顺序获取剧集信息
func (ss *SeasonSplitter) fetchSeriesEntriesSequentially(ctx context.Context, tvShow model.TVShow) (*seriesReference, error) {
	return resolveSeriesReference(
		ctx,
		tvShow,
		config.AppSettings.ReferencePriority,
		ss.fetchCureTMDbEntry,
		map[string]referenceSource{
			"bangumi": bangumiReferenceSource{checkTwoSeasons: ss.handleTwoSeasonsCheck, fetch: ss.fetchBangumiEntry}.lookup,
			"tvdb":    ss.lookupTVDBReference,
		},
	)
}

func resolveSeriesReference(ctx context.Context, tvShow model.TVShow, priority []string,
	cureTMDb func(context.Context, model.TVShow) (*model.SeriesEntry, error), sources map[string]referenceSource,
) (*seriesReference, error) {
	seriesEntry, err := cureTMDb(ctx, tvShow)
	if metadataBuildAborted(err) {
		return nil, err
	}
	if seriesEntry != nil && err == nil {
		logger.Info("分季依据选中: tmdbID=%d, 依据=curetmdb", tvShow.ID)
		return &seriesReference{seriesEntry, "curetmdb"}, nil
	}

	var failures []error
	if err != nil {
		failures = append(failures, err)
	}

	// 仅处理日本动漫且季数较少 (<3) 的情况
	isAnime := slices.Contains(tvShow.GenreIds(), 16)
	if !isAnime || !slices.Contains(tvShow.OriginCountry, "JP") {
		return nil, errors.Join(failures...)
	}

	seasonCount := tvShow.ValidSeasonCount()
	if seasonCount <= 0 || seasonCount >= 3 {
		return nil, errors.Join(failures...)
	}

	for _, referenceName := range priority {
		source := sources[referenceName]
		if source == nil {
			logger.Info("分季依据返回空结果: tmdbID=%d, 依据=%s", tvShow.ID, referenceName)
			continue
		}
		logger.Info("分季依据尝试: tmdbID=%d, 依据=%s", tvShow.ID, referenceName)
		entry, stop, err := source(ctx, tvShow)
		if err != nil {
			if metadataBuildAborted(err) {
				return nil, err
			}
			failures = append(failures, err)
			logger.Warn("分季依据 %s 获取信息失败: %v", referenceName, err)
			continue
		}
		if stop {
			return nil, errors.Join(failures...)
		}
		if entry != nil {
			logger.Info("分季依据选中: tmdbID=%d, 依据=%s", tvShow.ID, referenceName)
			return &seriesReference{entry, referenceName}, nil
		}
		logger.Info("分季依据返回空结果: tmdbID=%d, 依据=%s", tvShow.ID, referenceName)
	}
	logger.Info("分季依据均未返回结果: tmdbID=%d", tvShow.ID)
	return nil, errors.Join(failures...)
}

func (ss *SeasonSplitter) lookupTVDBReference(ctx context.Context, tvShow model.TVShow) (*model.SeriesEntry, bool, error) {
	tvdbID := collection.GetInt(tvShow.ExternalIDs, "tvdb_id")
	if tvdbID <= 0 {
		return nil, false, nil
	}
	entry, err := ss.fetchTVDBEntry(ctx, tvdbID)
	return entry, false, err
}

func (ss *SeasonSplitter) fetchTVDBEntry(ctx context.Context, tvdbID int) (*model.SeriesEntry, error) {
	return ss.tvdbAPI.GetSeriesEpisodes(ctx, tvdbID)
}

// 处理电视剧信息并构建 LogicSeries
func (ss *SeasonSplitter) processTV(ctx context.Context, tmdbID int, originalInfo map[string]any, params url.Values) (*model.LogicSeries, error) {
	if originalInfo == nil {
		return nil, nil
	}

	buildCtx, cancel := context.WithTimeout(ctx, logicBuildTimeout)
	defer cancel()
	ctx = net.WithMetadataBudget(buildCtx)

	// 将原始数据转换为 model.TVShow
	var tvShow model.TVShow
	if err := tvShow.Decode(originalInfo); err != nil {
		return nil, fmt.Errorf("解码原始电视剧数据到 model.TVShow 失败: %w", err)
	}

	seriesEntry, err := ss.fetchSeriesEntriesSequentially(ctx, tvShow)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("获取剧集信息失败: %v", err)
		} else {
			logger.Error("获取剧集信息失败: %v", err)
		}
		return nil, err
	}
	if seriesEntry == nil {
		logger.Info("保留原始分季结构: tmdbID=%d, 原因=未找到可用参照", tmdbID)
		return nil, nil
	}
	seasonEpisodeCounts := tvShow.SeasonEpisodeCounts()
	referenceCounts := make(map[int]int, len(seriesEntry.Seasons))
	for _, season := range seriesEntry.Seasons {
		referenceCounts[season.SeasonNumber] = season.EpisodeCount
	}
	logger.Debug("分季集数比较: tmdbID=%d, 原始结构=%v, 参照结构=%v", tmdbID, seasonEpisodeCounts, referenceCounts)
	needsOverride := false
	if seriesEntry.source == "curetmdb" {
		needsOverride = seriesEntry.Name != nil && (tvShow.Name == nil || *seriesEntry.Name != *tvShow.Name)
		for _, season := range seriesEntry.Seasons {
			if len(season.Include) > 0 {
				needsOverride = true
				break
			}
			if season.Name == nil {
				continue
			}
			for _, original := range tvShow.Seasons {
				if original.SeasonNumber == season.SeasonNumber && (original.Name == nil || *original.Name != *season.Name) {
					needsOverride = true
					break
				}
			}
		}
	}
	if !needsOverride && !seriesEntry.HasInconsistent(seasonEpisodeCounts) {
		logger.Info("保留原始分季结构: tmdbID=%d, 原因=集数未超出参照且无显式映射", tmdbID)
		return nil, nil
	}

	return ss.buildLogicSeries(ctx, tmdbID, tvShow, seriesEntry, params)
}

// 并发从 TMDb 获取指定剧集季详情
func (ss *SeasonSplitter) fetchRawSeasonsConcurrently(ctx context.Context, tmdbID int, maxSeason int, params url.Values) ([]map[string]any, error) {
	var mu sync.Mutex
	rawSeasons := make([]map[string]any, maxSeason)
	var failures []error
	var wg sync.WaitGroup
	for number := 1; number <= maxSeason; number++ {
		wg.Add(1)
		go func(number int) {
			defer wg.Done()
			season, err := ss.upstreamTMDB.GetSeasonDetail(ctx, tmdbID, number, params)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if net.IsMetadataBusy(err) {
					logger.Debug("分季构建因本地配额繁忙中止: tmdbID=%d, 原始季=%d", tmdbID, number)
				} else {
					logger.Warn("分季构建数据不完整，放弃本次映射: tmdbID=%d, 原始季=%d, 原因=%v", tmdbID, number, err)
				}
				failures = append(failures, fmt.Errorf("season %d: %w", number, err))
			} else if season == nil || getEpisodesAsMapSlice(season["episodes"]) == nil {
				logger.Warn("分季构建数据不完整，放弃本次映射: tmdbID=%d, 原始季=%d, 原因=季度详情缺少剧集数据", tmdbID, number)
				failures = append(failures, fmt.Errorf("season %d: missing episode data", number))
			} else {
				rawSeasons[number-1] = season
			}
		}(number)
	}
	wg.Wait()
	if err := errors.Join(failures...); err != nil {
		return nil, err
	}
	return rawSeasons, nil
}

type seasonBuildInput struct {
	seasonCount int
	seasons     []map[string]any
	episodeByID map[string]map[string]any
}

type preparedEpisodeTimeline struct {
	episodes    []map[string]any
	episodeByID map[string]map[string]any
}

type seasonMappingResult struct {
	episodesBySeason map[int]map[int]*model.EpisodeMap
	seasonNumbers    []int
	seasonNames      map[int]string
	supplement       supplementResult
}

// 从原始信息和 SeriesEntry 构建 LogicSeries
func (ss *SeasonSplitter) buildLogicSeries(ctx context.Context, tmdbID int, tvShow model.TVShow, series *seriesReference, params url.Values) (*model.LogicSeries, error) {
	voteAverage := 0.0
	if tvShow.VoteAverage != nil {
		voteAverage = *tvShow.VoteAverage
	}
	logicSeries := &model.LogicSeries{
		Name:        series.Name,
		VoteAverage: voteAverage,
		PosterPath:  tvShow.PosterPath,
		Overview:    tvShow.Overview,
		Seasons:     []*model.LogicSeason{},
	}

	buildInput, err := ss.loadSeasonBuildInput(ctx, tmdbID, tvShow, series, params)
	if err != nil {
		return nil, err
	}
	timeline, err := ss.prepareEpisodeTimeline(buildInput)
	if err != nil {
		return nil, err
	}
	mapping, err := ss.assignEpisodesToSeasons(ctx, tmdbID, tvShow, series, timeline)
	if err != nil {
		return nil, err
	}
	if err := ss.addMappedSeasons(ctx, tmdbID, logicSeries, mapping, timeline.episodeByID, params); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if mapping.supplement.history != nil {
		ss.saveBoundaries(tmdbID, *mapping.supplement.history)
	}
	return logicSeries, nil
}

// 获取各季原始数据，并为显式引用的特别集建立索引。
func (ss *SeasonSplitter) loadSeasonBuildInput(ctx context.Context, tmdbID int, tvShow model.TVShow, series *seriesReference, params url.Values) (seasonBuildInput, error) {
	maxSeason := max(0, tvShow.NumberOfSeasons)
	seasons, err := ss.fetchRawSeasonsConcurrently(ctx, tmdbID, maxSeason, params)
	if err != nil {
		return seasonBuildInput{}, err
	}

	episodeByID := make(map[string]map[string]any)
	if series.HasAnySpecialSeason() {
		seasonDetail, err := ss.upstreamTMDB.GetSeasonDetail(ctx, tmdbID, 0, params)
		if err != nil {
			return seasonBuildInput{}, fmt.Errorf("special season: %w", err)
		}
		if seasonDetail == nil {
			return seasonBuildInput{}, fmt.Errorf("special season: missing episode data")
		}
		episodesData := getEpisodesAsMapSlice(seasonDetail["episodes"])
		if episodesData == nil {
			return seasonBuildInput{}, fmt.Errorf("special season: missing episode data")
		}
		for _, episode := range episodesData {
			seasonNum := collection.GetInt(episode, "season_number")
			episodeNum := collection.GetInt(episode, "episode_number")
			if seasonNum >= 0 {
				key := fmt.Sprintf("S%dE%d", seasonNum, episodeNum)
				episodeByID[key] = episode
			}
		}
	}
	return seasonBuildInput{seasonCount: maxSeason, seasons: seasons, episodeByID: episodeByID}, nil
}

// 统一去重、展开和排序，让后续映射只处理一条集数时间线。
func (ss *SeasonSplitter) prepareEpisodeTimeline(input seasonBuildInput) (preparedEpisodeTimeline, error) {
	if input.seasonCount > 1 {
		input.seasons = RemoveDuplicateEpisodes(input.seasons)
	}

	episodes, err := ss.flattenAndSortEpisodes(input.seasons)
	if err != nil {
		return preparedEpisodeTimeline{}, err
	}
	return preparedEpisodeTimeline{episodes: episodes, episodeByID: input.episodeByID}, nil
}

// 按参照集数填充显式映射，并将多出的 TMDb 集数分配到后续季。
func (ss *SeasonSplitter) assignEpisodesToSeasons(ctx context.Context, tmdbID int, tvShow model.TVShow, series *seriesReference, timelineData preparedEpisodeTimeline) (seasonMappingResult, error) {
	// 显式引用先占位，包括完全没有自动填充位置的季。
	mapping := series.EpisodeMapping()
	missingEps := series.MissingEpisodesBySeason()
	seasonNumbers := make([]int, 0, len(missingEps))
	for number := range missingEps {
		seasonNumbers = append(seasonNumbers, number)
		if mapping[number] == nil {
			mapping[number] = make(map[int]*model.EpisodeMap)
		}
	}
	sort.Ints(seasonNumbers)
	if len(seasonNumbers) == 0 {
		return seasonMappingResult{}, fmt.Errorf("reference has no seasons")
	}
	included := make(map[model.IntPair]bool)
	for _, episodes := range mapping {
		for _, ep := range episodes {
			if ep.Type == "tv" && (ep.TMDBID == nil || *ep.TMDBID == tmdbID) {
				included[ep.MappingKey()] = true
			}
		}
	}
	last := seasonNumbers[len(seasonNumbers)-1]
	timeline := seasonTimeline{episodes: timelineData.episodes, excluded: included, lastSeason: last}
	seasonNames := series.SeasonNames()
	var cuts []seasonCut
	var supplement supplementResult
	seasonIdx, overflowCount, tailOrder := 0, 0, 0
	for i, ep := range timelineData.episodes {
		key := originalKey(ep)
		timelineData.episodeByID[fmt.Sprintf("S%dE%d", key.Season, key.Episode)] = ep
		if included[key] {
			continue
		}
		for seasonIdx < len(seasonNumbers)-1 && len(missingEps[seasonNumbers[seasonIdx]]) == 0 {
			seasonIdx++
			if len(missingEps[seasonNumbers[seasonIdx]]) > 0 {
				timeline.priorStarts = append(timeline.priorStarts, i)
			}
		}
		number := seasonNumbers[seasonIdx]
		var order int
		if missing := missingEps[number]; len(missing) > 0 {
			order = missing[0]
			missingEps[number] = missing[1:]
		} else {
			if overflowCount == 0 {
				timeline.start = i
				timeline.cadence = analyzeEpisodeCadence(timelineData.episodes)
				c := timeline.cadence
				logger.Debug("溢出播出周期: tmdbID=%d, 依据=%s, 有效日期=%d, 缺失日期=%d, 间隔中位数=%.1f天, 连续比例=%.0f%%, 长休播=%d, 异常间隔=%d, 同日间隔=%d", tmdbID, series.source, c.dated, c.missing, c.medianDays, c.continuity*100, c.hiatus, c.irregular, c.sameDay)
				supplement = ss.supplement(ctx, tvShow, series, &timeline)
				cuts = supplement.cuts
				tailOrder = series.Season(last).EpisodeCount
				for existing := range mapping[last] {
					tailOrder = max(tailOrder, existing)
				}
			}
			overflowCount++
			if len(cuts) > 0 && cuts[0].index == i {
				number++
				seasonIdx++
				seasonNumbers = append(seasonNumbers, number)
				mapping[number] = make(map[int]*model.EpisodeMap)
				seasonNames[number] = fmt.Sprintf("第 %d 季", number)
				tailOrder = 0
				logger.Info("补充分季: tmdbID=%d, 依据=%s, 新增季=%d, 首集=S%dE%d, 间隔=%d天, 预期集数=%d", tmdbID, cuts[0].source, number, key.Season, key.Episode, timeline.cadence.gaps[i], cuts[0].expected)
				cuts = cuts[1:]
			}
			tailOrder++
			order = tailOrder
		}
		mapping[number][order] = &model.EpisodeMap{Order: order, EpisodeNumber: &key.Episode, SeasonNumber: &key.Season, Type: "tv", TMDBID: &tmdbID}
	}
	if overflowCount > 0 {
		logger.Info("溢出分配完成: tmdbID=%d, 主依据=%s, 溢出集数=%d, 原末季=%d, 最终末季=%d", tmdbID, series.source, overflowCount, last, seasonNumbers[seasonIdx])
	}
	return seasonMappingResult{
		episodesBySeason: mapping,
		seasonNumbers:    seasonNumbers,
		seasonNames:      seasonNames,
		supplement:       supplement,
	}, nil
}

// 组装 LogicSeason 元数据；持久化边界由主流程在上下文检查后执行。
func (ss *SeasonSplitter) addMappedSeasons(ctx context.Context, tmdbID int, logicSeries *model.LogicSeries, mapping seasonMappingResult, episodeByID map[string]map[string]any, params url.Values) error {
	for _, number := range mapping.seasonNumbers {
		episodes := mapping.episodesBySeason[number]
		if len(episodes) == 0 {
			continue
		}
		airDate, posterPath, err := ss.getFirstEpisodeMetadata(ctx, tmdbID, episodeByID, episodes, params)
		if err != nil {
			return err
		}
		name := mapping.seasonNames[number]
		meta := map[string]any{}
		if posterPath != nil {
			meta["poster_path"] = *posterPath
		}
		logicSeries.AddSeason(&name, &airDate, number, episodes, meta)
	}
	return nil
}

// 计算集完整性评分
func completenessScore(episode map[string]any) int {
	score := 0
	if val, ok := episode["name"]; ok && val != nil && val != "" {
		score += 10
	}
	if val, ok := episode["overview"]; ok && val != nil && val != "" {
		score += 8
	}
	if val, ok := episode["still_path"]; ok && val != nil && val != "" {
		score += 5
	}
	// vote_average (float64), 非零表示存在
	if val, ok := episode["vote_average"].(float64); ok && val != 0 {
		score += 3
	} else if val, ok := episode["vote_average"].(int); ok && val != 0 { // 检查 int 类型
		score += 3
	}

	for k, v := range episode {
		// 排除已评分或不计入通用完整度的键
		// season_number, episode_number, id 是合并时特殊处理字段，不参与通用完整度评分
		if k == "name" || k == "overview" || k == "still_path" || k == "vote_average" || k == "air_date" || k == "season_number" || k == "episode_number" || k == "id" {
			continue
		}

		if v != nil {
			if s, isString := v.(string); isString && s == "" {
				// 空字符串不计分
			} else if _, isBool := v.(bool); isBool {
				// 布尔值不计分 (除非特殊需求)
			} else {
				score++
			}
		}
	}
	return score
}

// 跨季按播出日期去重。同季一天播出多集时，按各季当天的原始顺序逐一配对。
func RemoveDuplicateEpisodes(seasons []map[string]any) []map[string]any {
	type airSlot struct {
		date  string
		order int
	}
	groups := make(map[airSlot][]augmentedEpisode)
	orders := make(map[string]int)
	for seasonIdx, season := range seasons {
		clear(orders)
		seasonNum := collection.GetInt(season, "season_number")
		for epIdx, episode := range getEpisodesAsMapSlice(season["episodes"]) {
			date := validEpisodeDate(episode)
			if date == "" {
				continue
			}
			key := airSlot{date, orders[date]}
			orders[date]++
			groups[key] = append(groups[key], augmentedEpisode{
				Episode:           episode,
				OriginalSeasonIdx: seasonIdx,
				OriginalEpIdx:     epIdx,
				SeasonNumber:      seasonNum,
			})
		}
	}

	// 存储需移除的原始槽位索引
	slotsToRemove := make(map[struct{ SeasonIdx, EpIdx int }]bool)

	for _, group := range groups {
		if len(group) <= 1 {
			continue // 单个剧集，无需去重
		}

		keeper := group[0]      // 最早原始槽位，负责保留顺序
		bestContent := group[0] // 内容最完整的剧集，负责提供合并内容
		hasCrossSeasonDuplicate := false

		for _, candidate := range group[1:] {
			if candidate.SeasonNumber != keeper.SeasonNumber {
				hasCrossSeasonDuplicate = true
			}
			if candidate.isEarlierThan(keeper) {
				keeper = candidate
			}
			if candidate.isBetterContentThan(bestContent) {
				bestContent = candidate
			}
		}
		if !hasCrossSeasonDuplicate {
			continue // 同一 season_number 内的同日剧集不做去重
		}

		// 原始映射和 ID 始终属于最早的槽位，其他字段取更完整的记录。
		if bestContent.slot() != keeper.slot() {
			for field, value := range bestContent.Episode {
				if field != "season_number" && field != "episode_number" && field != "id" {
					keeper.Episode[field] = value
				}
			}
		}

		// 标记除 keeper 外所有剧集为移除
		for _, candidate := range group {
			if candidate.slot() == keeper.slot() {
				continue
			}
			logger.Debug("标记剧集S%dE%d为移除: %v", candidate.OriginalSeasonIdx, candidate.OriginalEpIdx, candidate)
			slotsToRemove[candidate.slot()] = true
		}
	}

	// 根据 slotsToRemove 过滤剧集，并原地压缩 seasons
	writeIdx := 0
	for seasonIdx, season := range seasons {
		filteredEpisodes := make([]map[string]any, 0)
		for epIdx, episode := range getEpisodesAsMapSlice(season["episodes"]) {
			if slotsToRemove[struct{ SeasonIdx, EpIdx int }{seasonIdx, epIdx}] {
				continue
			}
			filteredEpisodes = append(filteredEpisodes, episode)
		}
		if len(filteredEpisodes) == 0 {
			continue // 空季直接跳过
		}

		season["episodes"] = filteredEpisodes
		seasons[writeIdx] = season
		writeIdx++
	}

	return seasons[:writeIdx]
}

func getEpisodesAsMapSlice(episodesField any) []map[string]any {
	// 优先尝试直接断言为 []map[string]any，这是最理想的情况
	if episodesMapSlice, ok := episodesField.([]map[string]any); ok {
		return episodesMapSlice
	}

	// 如果不是，尝试断言为 []any，然后逐个元素转换为 map[string]any
	if episodesAny, ok := episodesField.([]any); ok {
		result := make([]map[string]any, 0, len(episodesAny))
		for _, ep := range episodesAny {
			if epMap, ok := ep.(map[string]any); ok {
				result = append(result, epMap)
			}
			// 如果 []any 中有非 map[string]any 的元素，这里会跳过
			// 根据实际需求，也可以在此处记录日志或返回错误
		}
		return result
	}

	// 如果都不是期望的切片类型，返回 nil
	return nil
}

// 展平并按播出日期排序所有季剧集
func (ss *SeasonSplitter) flattenAndSortEpisodes(rawSeasons []map[string]any) ([]map[string]any, error) {
	var allEpisodes []map[string]any

	for _, season := range rawSeasons {
		seasonNumber := collection.GetInt(season, "season_number")
		for _, ep := range getEpisodesAsMapSlice(season["episodes"]) {
			ep["season_number"] = seasonNumber
			allEpisodes = append(allEpisodes, ep)
		}
	}

	// 并发抓取的完成顺序不能决定同日剧集或无日期剧集的排序。
	// 位置完全相同时，稳定排序保留原始来源顺序。
	sort.SliceStable(allEpisodes, func(i, j int) bool {
		left, right := allEpisodes[i], allEpisodes[j]
		dateI, dateJ := validEpisodeDate(left), validEpisodeDate(right)
		if dateI != dateJ {
			if dateI == "" {
				return false
			}
			if dateJ == "" {
				return true
			}
			return dateI < dateJ
		}
		for _, key := range []string{"season_number", "episode_number", "id"} {
			if a, b := collection.GetInt(left, key), collection.GetInt(right, key); a != b {
				return a < b
			}
		}
		return false
	})

	return allEpisodes, nil
}

func (ss *SeasonSplitter) getFirstEpisodeMetadata(ctx context.Context, tmdbID int, rawEpLookup map[string]map[string]any,
	epMap map[int]*model.EpisodeMap, params url.Values) (airDate string, posterPath *string, err error) {
	if len(epMap) == 0 {
		return "", nil, nil
	}

	// 获取 map 的所有键
	keys := make([]int, 0, len(epMap))
	for k := range epMap {
		keys = append(keys, k)
	}
	minKey := slices.Min(keys)
	if minKey == -1 {
		return "", nil, nil
	}

	firstEpMap := epMap[minKey]

	// 根据剧集类型获取元数据
	if firstEpMap.SeasonNum() < 0 && firstEpMap.TMDBID != nil {
		// 处理电影类型
		return ss.getMovieMetadata(ctx, *firstEpMap.TMDBID, params)
	}

	// 索引只包含本剧。跨剧季首沿用剧级海报，避免借用同编号集的日期和剧照。
	if firstEpMap.TMDBID != nil && *firstEpMap.TMDBID != tmdbID {
		return "", nil, nil
	}
	airDate, posterPath = ss.getEpisodeMetadata(rawEpLookup, firstEpMap)
	return airDate, posterPath, nil
}

// 获取电影类型的元数据
func (ss *SeasonSplitter) getMovieMetadata(ctx context.Context, tmdbID int, params url.Values) (airDate string, posterPath *string, err error) {
	upstreamMovie, serviceErr := ss.upstreamTMDB.GetMovieDetail(ctx, tmdbID, params)
	if serviceErr != nil {
		return "", nil, serviceErr
	}
	if upstreamMovie == nil {
		return "", nil, fmt.Errorf("movie %d: missing metadata", tmdbID)
	}
	return collection.GetString(upstreamMovie, "air_date"),
		collection.GetStringPtr(upstreamMovie, "still_path"), nil
}

// 获取剧集类型的元数据
func (ss *SeasonSplitter) getEpisodeMetadata(rawEpLookup map[string]map[string]any,
	firstEpMap *model.EpisodeMap,
) (airDate string, posterPath *string) {
	lookupKey := fmt.Sprintf("S%dE%d", *firstEpMap.SeasonNumber, *firstEpMap.EpisodeNumber)

	if foundEp, ok := rawEpLookup[lookupKey]; ok {
		return collection.GetString(foundEp, "air_date"),
			collection.GetStringPtr(foundEp, "still_path")
	}

	return "", nil
}
