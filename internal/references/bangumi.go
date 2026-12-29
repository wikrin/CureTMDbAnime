package references

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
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
	BangumiAPISearchEndpoint   = "v0/search/subjects"
	BangumiAPIDetailEndpoint   = "v0/subjects/%d"
	BangumiAPISubjectsEndpoint = "v0/subjects/%d/subjects"
	BangumiAPIEpisodesEndpoint = "v0/episodes?subject_id=%d"

	BangumiSearchKeyword    = "keyword"
	BangumiSearchSort       = "sort"
	BangumiSearchSortMatch  = "match"
	BangumiSearchFilter     = "filter"
	BangumiSearchType       = "type"
	BangumiSearchTypeAnime  = 2
	BangumiSearchAirDate    = "air_date"
	BangumiResponseDataKey  = "data"
	BangumiResponseRelation = "relation"
	BangumiResponseID       = "id"
	BangumiRelationSequel   = "续集"
	BangumiPlatform         = "platform"
	BangumiNameCN           = "name_cn"
	BangumiName             = "name"
	BangumiEpisodes         = "eps"
	BangumiTotalEpisodes    = "total_episodes"
	BangumiSortKey          = "sort"
	BangumiEpKey            = "ep"
)

var BangumiAPIBaseURL = config.DefaultSettings.BangumiAPIURL

const (
	DefaultEpisodeCount   = 12
	DefaultSeasonNumber   = 1
	SearchDateRangeOffset = 10
)

const (
	BangumiCacheTTL             = 6 * time.Hour
	BangumiCacheCleanupInterval = 10 * time.Minute
)

const (
	ContentTypeHeader = "Content-Type"
	ApplicationJSON   = "application/json"
)

const (
	DateFormat = "2006-01-02"
)

const (
	RegexPatternPunctuationsSpaces   = `[\p{P}\p{S}\s]`
	RegexPatternChineseSeason        = `[第\s]*([一二三四五六七八九十壹贰叁肆伍陆柒捌玖拾0-9]+)\s*(?:季|期)`
	RegexPatternEnglishSeason        = `(?:Season|S)\s*([0-9]+)`
	RegexPatternEnglishOrdinalSeason = `([0-9]{1,2})(?:st|nd|rd|th)\s+season`
	RegexPatternRomanSeason          = `(?i)(?:Season|S)\s*([IVXLCDM]+)`
)

var ForbiddenBangumiPlatforms = collection.NewSet("剧场版", "OVA")

var (
	bangumiPunctuation   = regexp.MustCompile(RegexPatternPunctuationsSpaces)
	bangumiChineseNumber = regexp.MustCompile(`^[零一二三四五六七八九十壹贰叁肆伍陆柒捌玖拾]+$`)
	bangumiRomanNumber   = regexp.MustCompile(`^[IVXLCDM]+$`)
)

// 将各种数字字符串转换为整数
func numberConverter(s string) int {
	if num, err := strconv.Atoi(s); err == nil {
		return num
	}

	chineseNumberMap := map[rune]int{
		'零': 0, '一': 1, '二': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
		'壹': 1, '贰': 2, '叁': 3, '肆': 4, '伍': 5,
		'陆': 6, '柒': 7, '捌': 8, '玖': 9,
	}
	chineseUnitMap := map[rune]int{
		'十': 10, '拾': 10,
	}

	// 尝试解析中文数字
	// 扩展正则表达式以匹配“几十几”的模式，例如“二十三”
	if bangumiChineseNumber.MatchString(s) {
		runes := []rune(s)
		result := 0
		temp := 0 // 存储当前数字值

		for i := range runes {
			r := runes[i]
			if val, ok := chineseNumberMap[r]; ok {
				temp = val
			} else if unit, ok := chineseUnitMap[r]; ok {
				if temp == 0 { // 处理“十”或“拾”单独出现的情况，例如“十一”中的“十”
					temp = 1
				}
				result += temp * unit
				temp = 0 // 重置temp，以便处理下一个数字
			} else {
				return 0 // 遇到无法识别的中文数字字符
			}
		}
		result += temp // 加上最后一个数字（例如“二十三”中的“三”）

		if result != 0 {
			return result
		}
	}

	romanNumerals := map[rune]int{
		'I': 1,
		'V': 5,
		'X': 10,
		'L': 50,
		'C': 100,
		'D': 500,
		'M': 1000,
	}

	// 尝试解析罗马数字
	sUpper := strings.ToUpper(s)
	// 使用 RegexPatternRomanSeason 的字符集来判断是否为罗马数字
	if bangumiRomanNumber.MatchString(sUpper) {
		total := 0
		prev := 0
		for i := len(sUpper) - 1; i >= 0; i-- {
			curr := romanNumerals[rune(sUpper[i])]
			if curr == 0 { // 非法罗马数字字符
				return 0
			}
			if curr < prev {
				total -= curr
			} else {
				total += curr
			}
			prev = curr
		}
		if total != 0 { // 只有在有效解析到罗马数字时才返回
			return total
		}
	}

	return 0
}

// 提供了与 Bangumi API 交互的方法
type BangumiAPIClient struct {
	apiClient           *net.APIClient
	cache               *cache.Cache
	baseURL             string
	urls                map[string]string
	userAgent           string
	seasonNumberRegexes []*regexp.Regexp
}

// 创建一个新的 BangumiAPIClient 实例
func NewBangumiAPIClient() *BangumiAPIClient {
	return &BangumiAPIClient{
		apiClient: net.NewAPIClient(net.ClientOptions{UseProxy: config.AppSettings.BangumiUseProxy, MetadataSource: net.MetadataSourceBangumi}),
		cache:     cache.New(BangumiCacheTTL, BangumiCacheCleanupInterval),
		baseURL:   normalizeBangumiAPIBaseURL(config.AppSettings.BangumiAPIURL),
		urls: map[string]string{
			"search":   BangumiAPISearchEndpoint,
			"detail":   BangumiAPIDetailEndpoint,
			"subjects": BangumiAPISubjectsEndpoint,
			"episodes": BangumiAPIEpisodesEndpoint,
		},
		userAgent: "wikrin/CureTMDbAnime (https://github.com/wikrin/CureTMDbAnime)",
		seasonNumberRegexes: []*regexp.Regexp{
			regexp.MustCompile(RegexPatternChineseSeason),
			regexp.MustCompile(RegexPatternRomanSeason),
			regexp.MustCompile(RegexPatternEnglishSeason),
			regexp.MustCompile(RegexPatternEnglishOrdinalSeason),
		},
	}
}

func normalizeBangumiAPIBaseURL(baseURL string) string {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = BangumiAPIBaseURL
	}

	return strings.TrimRight(baseURL, "/") + "/"
}

// 向 Bangumi API 发送请求
func (b *BangumiAPIClient) invoke(ctx context.Context, method, endpoint string, body any, params url.Values) (any, error) {
	cacheKeyBuilder := strings.Builder{}
	cacheKeyBuilder.WriteString(method)
	cacheKeyBuilder.WriteString(":")
	cacheKeyBuilder.WriteString(b.baseURL)
	cacheKeyBuilder.WriteString(endpoint)
	if params != nil {
		cacheKeyBuilder.WriteString("?")
		cacheKeyBuilder.WriteString(params.Encode())
	}
	cacheKey := cacheKeyBuilder.String()

	if method == http.MethodGet {
		if cachedData, found := b.cache.Get(cacheKey); found {
			return cachedData, nil
		}
	}

	headers := make(map[string]string)
	headers["User-Agent"] = b.userAgent

	bodyBytes, err := b.apiClient.DoRequest(ctx, method, b.baseURL, endpoint, body, params, headers)
	if err != nil {
		return nil, fmt.Errorf("Bangumi API 请求错误: %w", err)
	}

	result, err := net.UnmarshalResponse[any](bodyBytes)
	if err != nil {
		return nil, fmt.Errorf("JSON 响应体解码错误: %w", err)
	}

	if method == http.MethodGet && result != nil {
		b.cache.Set(cacheKey, result, b.responseCacheTTL(endpoint, result))
	}

	return result, nil
}

// 不完整详情和集序响应只短暂缓存；缓存命中不续期，保证后续能重新检查资料。
func (b *BangumiAPIClient) responseCacheTTL(endpoint string, result any) time.Duration {
	data, ok := result.(map[string]any)
	if !ok {
		return cache.DefaultExpiration
	}
	path, _, _ := strings.Cut(endpoint, "?")
	episodesPath, _, _ := strings.Cut(b.urls["episodes"], "?")
	if path == episodesPath {
		episodes, ok := data[BangumiResponseDataKey].([]any)
		if !ok || len(episodes) == 0 {
			return IncompleteReferenceRetryInterval
		}
		first, _ := episodes[0].(map[string]any)
		if _, _, ok := bangumiEpisodeOrder(first); !ok {
			return IncompleteReferenceRetryInterval
		}
	} else if strings.HasPrefix(endpoint, strings.TrimSuffix(b.urls["detail"], "%d")) && !strings.HasSuffix(path, "/subjects") {
		if _, estimated := bangumiEpisodeCount(data); estimated {
			return IncompleteReferenceRetryInterval
		}
	}
	return cache.DefaultExpiration
}

// 在 Bangumi 上搜索条目
func (b *BangumiAPIClient) Search(ctx context.Context, title string, airDate *string) ([]map[string]any, error) {
	if title == "" || airDate == nil || *airDate == "" {
		return nil, nil
	}

	parsedAirDate, err := time.Parse(DateFormat, *airDate)
	if err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("解析播出日期 %s 错误: %v", *airDate, err)
		} else {
			logger.Error("解析播出日期 %s 错误: %v", *airDate, err)
		}
		return nil, fmt.Errorf("搜索: 解析播出日期 '%s' 失败: %w", *airDate, err)
	}

	start := parsedAirDate.AddDate(0, 0, -SearchDateRangeOffset)
	end := parsedAirDate.AddDate(0, 0, SearchDateRangeOffset)
	results, _, err := b.searchSubjects(ctx, title, start, end)
	return results, err
}

// searchSubjects 只查询一页。未覆盖全部结果时，不能把未命中缓存为确定的空结果。
func (b *BangumiAPIClient) searchSubjects(ctx context.Context, title string, start, end time.Time) ([]map[string]any, bool, error) {
	cleanedTitle := bangumiPunctuation.ReplaceAllString(title, "")

	jsonBody := map[string]any{
		BangumiSearchKeyword: cleanedTitle,
		BangumiSearchSort:    BangumiSearchSortMatch,
		BangumiSearchFilter: map[string]any{
			BangumiSearchType:    []int{BangumiSearchTypeAnime},
			BangumiSearchAirDate: []string{fmt.Sprintf(">=%s", start.Format(DateFormat)), fmt.Sprintf("<=%s", end.Format(DateFormat))},
		},
	}

	resp, err := b.invoke(ctx, http.MethodPost, b.urls["search"], jsonBody, nil)
	if err != nil {
		if net.IsMetadataBusy(err) {
			logger.Debug("Bangumi API 请求错误: %v", err)
		} else {
			logger.Error("Bangumi API 请求错误: %v", err)
		}
		return nil, false, fmt.Errorf("搜索: 调用 Bangumi API 搜索 '%s' 失败: %w", title, err)
	}

	if resp == nil {
		return nil, false, nil
	}

	respMap, ok := resp.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("搜索响应格式错误: 预期为 map[string]any, 实际为 %T", resp)
	}

	data, ok := respMap[BangumiResponseDataKey].([]any)
	if !ok {
		return nil, false, fmt.Errorf("搜索响应中 'data' 字段格式错误: 预期为 []any, 实际为 %T", respMap[BangumiResponseDataKey])
	}

	var results []map[string]any
	for _, item := range data {
		if m, isMap := item.(map[string]any); isMap {
			results = append(results, m)
		} else {
			return nil, false, fmt.Errorf("搜索响应中的数据项格式错误: 预期为 map[string]any, 实际为 %T", item)
		}
	}
	return results, collection.GetInt(respMap, "total") <= len(results), nil
}

// 获取条目的详细信息
func (b *BangumiAPIClient) Detail(ctx context.Context, bid int) (map[string]any, error) {
	endpoint := fmt.Sprintf(b.urls["detail"], bid)
	resp, err := b.invoke(ctx, http.MethodGet, endpoint, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("详情: 获取 Bangumi ID '%d' 详情失败: %w", bid, err)
	}
	if resp == nil {
		return nil, nil
	}

	detailMap, ok := resp.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("详情响应格式错误: 预期为 map[string]any, 实际为 %T", resp)
	}
	return detailMap, nil
}

// 获取相关条目
func (b *BangumiAPIClient) Subjects(ctx context.Context, bid int) ([]map[string]any, error) {
	endpoint := fmt.Sprintf(b.urls["subjects"], bid)
	resp, err := b.invoke(ctx, http.MethodGet, endpoint, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("获取 Bangumi ID '%d' 相关条目失败: %w", bid, err)
	}
	if resp == nil {
		return nil, nil
	}

	var data []any
	var ok bool

	data, ok = resp.([]any)
	if !ok {
		respMap, isMap := resp.(map[string]any)
		if isMap {
			data, ok = respMap[""].([]any)
			if !ok {
				return nil, fmt.Errorf("相关条目响应格式错误: 预期为 []any 或 {\"\": []any}, 实际为 %T", resp)
			}
		} else {
			return nil, fmt.Errorf("相关条目响应格式错误: 预期为 []any 或 {\"\": []any}, 实际为 %T", resp)
		}
	}

	var results []map[string]any
	for _, item := range data {
		if m, isMap := item.(map[string]any); isMap {
			results = append(results, m)
		} else {
			return nil, fmt.Errorf("相关条目数据项格式错误: 预期为 map[string]any, 实际为 %T", item)
		}
	}
	return results, nil
}

// 获取条目的剧集列表
func (b *BangumiAPIClient) Episodes(ctx context.Context, bid int) ([]map[string]any, error) {
	return b.episodes(ctx, bid, 0)
}

func (b *BangumiAPIClient) episodes(ctx context.Context, bid, limit int) ([]map[string]any, error) {
	endpoint := fmt.Sprintf(b.urls["episodes"], bid)
	if limit > 0 {
		endpoint += "&limit=" + strconv.Itoa(limit)
	}
	resp, err := b.invoke(ctx, http.MethodGet, endpoint, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("剧集: 获取 Bangumi ID '%d' 剧集列表失败: %w", bid, err)
	}
	if resp == nil {
		return nil, nil
	}

	respMap, ok := resp.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("剧集列表响应格式错误: 预期为 map[string]any, 实际为 %T", resp)
	}

	data, ok := respMap[BangumiResponseDataKey].([]any)
	if !ok {
		return nil, fmt.Errorf("剧集列表响应中 'data' 字段格式错误: 预期为 []any, 实际为 %T", respMap[BangumiResponseDataKey])
	}

	var results []map[string]any
	for _, item := range data {
		if m, isMap := item.(map[string]any); isMap {
			results = append(results, m)
		} else {
			return nil, fmt.Errorf("剧集列表数据项格式错误: 预期为 map[string]any, 实际为 %T", item)
		}
	}
	return results, nil
}

// 递归获取所有续集条目 ID
func (b *BangumiAPIClient) GetAllSequels(ctx context.Context, bid int) ([]int, error) {
	result := make(map[int]struct{})
	var sequence []int
	var lookupErr error

	var recursiveFetch func(currentBID int)
	recursiveFetch = func(currentBID int) {
		if lookupErr != nil {
			return
		}
		if _, exists := result[currentBID]; exists {
			return
		}
		result[currentBID] = struct{}{}
		sequence = append(sequence, currentBID)

		related, err := b.Subjects(ctx, currentBID)
		if err != nil {
			lookupErr = fmt.Errorf("Bangumi ID %d 续集关系查询失败: %w", currentBID, err)
			if net.IsMetadataBusy(err) {
				logger.Debug("错误=%v", err)
			} else {
				logger.Error("错误=%v", err)
			}
			return
		}
		if related == nil {
			return
		}
		for _, item := range related {
			if relation, ok := item[BangumiResponseRelation].(string); ok && relation == BangumiRelationSequel {
				if id, ok := item[BangumiResponseID].(float64); ok {
					recursiveFetch(int(id))
				}
			}
		}
	}

	recursiveFetch(bid)
	logger.Info("Bangumi ID %d 续集条目: %d", bid, sequence)
	if lookupErr != nil {
		return nil, lookupErr
	}
	return sequence, nil
}

// 从 Bangumi 详情读取明确集数；eps 和 total_episodes 均不可用时使用默认估计值。
func bangumiEpisodeCount(detail map[string]any) (count int, estimated bool) {
	for _, key := range []string{BangumiEpisodes, BangumiTotalEpisodes} {
		if value := collection.GetInt(detail, key); value > 0 {
			return value, false
		}
	}
	return DefaultEpisodeCount, true
}

// 构建时同一部剧串行查详情，避免占满共享队列。普通查询可并发两条，结果均按续集顺序返回。
func (b *BangumiAPIClient) sequelDetails(ctx context.Context, ids []int) ([]map[string]any, error) {
	limit := net.BangumiMetadataConcurrency
	if net.HasMetadataBudget(ctx) {
		limit = 1
	}
	return net.FetchBatch(ctx, len(ids), limit, func(ctx context.Context, i int) (map[string]any, error) {
		detail, err := b.Detail(ctx, ids[i])
		if err != nil {
			return nil, fmt.Errorf("Bangumi ID %d 详情查询失败: %w", ids[i], err)
		}
		if detail == nil {
			return nil, fmt.Errorf("Bangumi ID %d 详情为空", ids[i])
		}
		return detail, nil
	})
}

// 处理 Bangumi 条目以创建 SeriesEntry
func (b *BangumiAPIClient) SeasonInfo(ctx context.Context, item map[string]any) (*model.SeriesEntry, error) {
	if item == nil {
		return nil, nil
	}

	sids, err := b.GetAllSequels(ctx, int(item[BangumiResponseID].(float64)))
	if err != nil {
		return nil, fmt.Errorf("季信息: 获取所有续集 ID 失败: %w", err)
	}

	// Bangumi系列条目仅一个时，返回 nil 不进行拆分处理
	if len(sids) < 2 {
		return nil, nil
	}

	details, err := b.sequelDetails(ctx, sids)
	if err != nil {
		return nil, err
	}
	bgmSeasons := make(map[int]*model.SeasonEntry)
	for i, detail := range details {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sid := sids[i]
		if ForbiddenBangumiPlatforms.Contains(collection.GetString(detail, BangumiPlatform)) {
			logger.Info("%s ID=%d, %s in %s, 跳过处理", detail[BangumiNameCN], sid, detail[BangumiPlatform], ForbiddenBangumiPlatforms.ToSlice())
			continue
		}

		nameCN := collection.GetString(detail, BangumiNameCN)
		name := collection.GetString(detail, BangumiName)
		logger.Debug("处理 Bangumi 条目: ID=%d, 中文名=%s, 原名=%s, 字段数=%d", sid, nameCN, name, len(detail))

		num := b.ExtractSeasonNumber(name, nameCN)

		eps, estimated := bangumiEpisodeCount(detail)
		if estimated {
			logger.Warn("Bangumi 集数未知，使用默认估计值: bangumiID=%d, 季号=%d, 估计集数=%d", sid, num, eps)
		} else {
			countSource := BangumiEpisodes
			if collection.GetInt(detail, BangumiEpisodes) <= 0 {
				countSource = BangumiTotalEpisodes
			}
			logger.Debug("Bangumi 集数依据: bangumiID=%d, 季号=%d, 集数=%d, 来源=%s", sid, num, eps, countSource)
		}

		if _, ok := bgmSeasons[num]; !ok {
			bgmSeasons[num] = &model.SeasonEntry{
				EpisodeCount:          eps,
				EpisodeCountEstimated: estimated,
				Name:                  &nameCN,
				SeasonNumber:          num,
			}
		} else {
			isSortEqualEp, err := b.IsFirstEpisodeSequential(ctx, sid)
			if err != nil {
				return nil, fmt.Errorf("Bangumi ID %d 集序查询失败: %w", sid, err)
			}

			if isSortEqualEp {
				maxSeasonNum := 0
				for k := range bgmSeasons {
					if k > maxSeasonNum {
						maxSeasonNum = k
					}
				}
				newNum := maxSeasonNum + 1
				bgmSeasons[newNum] = &model.SeasonEntry{
					EpisodeCount:          eps,
					EpisodeCountEstimated: estimated,
					Name:                  &nameCN,
					SeasonNumber:          newNum,
				}
			} else {
				bgmSeasons[num].EpisodeCount += eps
				bgmSeasons[num].EpisodeCountEstimated = bgmSeasons[num].EpisodeCountEstimated || estimated
			}
		}
	}

	var seasons []*model.SeasonEntry
	for _, s := range bgmSeasons {
		seasons = append(seasons, s)
	}
	sort.Slice(seasons, func(i, j int) bool {
		return seasons[i].SeasonNumber < seasons[j].SeasonNumber
	})

	return &model.SeriesEntry{Seasons: seasons}, nil
}

// 判断首集的 sort 和 ep 值是否相等
func (b *BangumiAPIClient) IsFirstEpisodeSequential(ctx context.Context, sid int) (bool, error) {
	episodes, err := b.episodes(ctx, sid, 1)
	if err != nil {
		return false, fmt.Errorf("Bangumi ID '%d' 比较顺序号序与剧集号失败: 获取剧集失败: %w", sid, err)
	}
	if len(episodes) == 0 {
		return false, fmt.Errorf("%w: Bangumi ID '%d' 剧集列表为空，无法判断集序", ErrIncompleteReference, sid)
	}

	sortData, epData, ok := bangumiEpisodeOrder(episodes[0])
	if !ok {
		return false, fmt.Errorf("%w: Bangumi ID '%d' 首集缺少有效 sort 或 ep，无法判断集序", ErrIncompleteReference, sid)
	}

	return int(sortData) == int(epData), nil
}

func bangumiEpisodeOrder(episode map[string]any) (float64, float64, bool) {
	sortData, sortOK := episode[BangumiSortKey].(float64)
	epData, epOK := episode[BangumiEpKey].(float64)
	return sortData, epData, sortOK && epOK
}

// 从名称中提取季度号
func (b *BangumiAPIClient) ExtractSeasonNumber(name, nameCN string) int {
	parse := func(text string) int {
		if text == "" {
			return 0 // 未找到时返回 0
		}
		patterns := b.seasonNumberRegexes
		for _, re := range patterns {
			logger.Debug("尝试匹配: %s Pattern=`%s`", text, re.String())
			m := re.FindStringSubmatch(text)
			if len(m) > 1 {
				if num := numberConverter(m[1]); num != 0 {
					logger.Info("%s 匹配成功 Season=%d", text, num)
					return num
				}
				logger.Warn("匹配成功但转换失败: Pattern=`%s`, Captured=`%s`, Text=`%s`", re.String(), m[1], text)
				return DefaultSeasonNumber
			}
		}
		return 0
	}

	// 优先从 nameCN 提取
	if seasonNum := parse(nameCN); seasonNum != 0 {
		return seasonNum
	}

	// 如果 nameCN 没找到，尝试从 name 提取
	if seasonNum := parse(name); seasonNum != 0 {
		return seasonNum
	}

	// 如果两个都未能提取到有效季号，则返回 DefaultSeasonNumber (1)
	return DefaultSeasonNumber
}
