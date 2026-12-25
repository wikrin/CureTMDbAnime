package model

import (
	"encoding/json"
	"sort"
	"strings"

	"curetmdbanime/internal/logger"
)

// 它定义了剧集的详细属性, 用于在应用程序中表示和传输单个剧集数据
type Episode struct {
	ID            int            `json:"id" mapstructure:"id"`                                     // 唯一标识符
	Name          *string        `json:"name,omitempty" mapstructure:"name,omitempty"`             // 名称
	Overview      *string        `json:"overview,omitempty" mapstructure:"overview,omitempty"`     // 概要描述
	AirDate       *string        `json:"air_date,omitempty" mapstructure:"air_date,omitempty"`     // 首播日期
	EpisodeNumber int            `json:"episode_number" mapstructure:"episode_number"`             // 集号
	SeasonNumber  int            `json:"season_number" mapstructure:"season_number"`               // 季号
	StillPath     *string        `json:"still_path,omitempty" mapstructure:"still_path,omitempty"` // 剧集静态图片（如剧照）的相对路径
	Runtime       *int           `json:"runtime,omitempty" mapstructure:"runtime,omitempty"`       // 时长, 单位为分钟
	Other         map[string]any `mapstructure:",remain"`                                          // 额外字段
}

func (e *Episode) keyPart1() int {
	return e.SeasonNumber
}

func (e *Episode) keyPart2() int {
	return e.EpisodeNumber
}

// 返回 Episode 的 MappingKey 等效值
func (e *Episode) MappingKey() IntPair {
	return IntPair{e.keyPart1(), e.keyPart2()}
}

func (e Episode) MarshalJSON() ([]byte, error) {
	return json.Marshal(e.jsonFields())
}

func (e Episode) jsonFields() map[string]any {
	fields := tmdbFields(e.Other)
	fields["id"] = e.ID
	fields["episode_number"] = e.EpisodeNumber
	fields["season_number"] = e.SeasonNumber
	setOptional(fields, "name", e.Name)
	setOptional(fields, "overview", e.Overview)
	setOptional(fields, "air_date", e.AirDate)
	setOptional(fields, "still_path", e.StillPath)
	setOptional(fields, "runtime", e.Runtime)
	return fields
}

func (e *Episode) Decode(data map[string]any) error {
	err := decodeWithMapstructure(data, e)
	if err != nil {
		return err
	}
	return nil
}

// Season 结构体对应于外部服务（如 TMDb API）中的剧集季信息
// 它定义了剧集季的详细属性, 包括该季包含的剧集列表
type Season struct {
	ID           int            `json:"id" mapstructure:"id"`                                           // 唯一标识符
	Name         *string        `json:"name,omitempty" mapstructure:"name,omitempty"`                   // 季名称
	Overview     *string        `json:"overview,omitempty" mapstructure:"overview,omitempty"`           // 概要描述
	PosterPath   *string        `json:"poster_path,omitempty" mapstructure:"poster_path,omitempty"`     // 季海报
	SeasonNumber int            `json:"season_number" mapstructure:"season_number"`                     // 季号
	VoteAverage  *float64       `json:"vote_average,omitempty" mapstructure:"vote_average,omitempty"`   // 评分
	AirDate      *string        `json:"air_date,omitempty" mapstructure:"air_date,omitempty"`           // 季的首播日期
	EpisodeCount *int           `json:"episode_count,omitempty" mapstructure:"episode_count,omitempty"` // 季总集数
	Episodes     []Episode      `json:"episodes,omitempty" mapstructure:"episodes,omitempty"`           // 季包含的剧集列表
	Other        map[string]any `mapstructure:",remain"`                                                // 额外字段
}

func (s *Season) Decode(data map[string]any) error {
	err := decodeWithMapstructure(data, s)
	if err != nil {
		return err
	}
	return nil
}

func (s Season) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.jsonFields())
}

func (s Season) jsonFields() map[string]any {
	fields := tmdbFields(s.Other)
	fields["id"] = s.ID
	fields["season_number"] = s.SeasonNumber
	setOptional(fields, "name", s.Name)
	setOptional(fields, "overview", s.Overview)
	setOptional(fields, "poster_path", s.PosterPath)
	setOptional(fields, "vote_average", s.VoteAverage)
	setOptional(fields, "air_date", s.AirDate)
	setOptional(fields, "episode_count", s.EpisodeCount)
	if len(s.Episodes) != 0 {
		episodes := make([]map[string]any, len(s.Episodes))
		for i, episode := range s.Episodes {
			episodes[i] = episode.jsonFields()
		}
		fields["episodes"] = episodes
	}
	return fields
}

// TMDb API 中的电视节目信息
type TVShow struct {
	ID               int              `json:"id" mapstructure:"id"`                                             // 唯一标识符
	Name             *string          `json:"name,omitempty" mapstructure:"name,omitempty"`                     // 节目名称
	OriginalName     *string          `json:"original_name,omitempty" mapstructure:"original_name,omitempty"`   // 节目原始名称
	Overview         *string          `json:"overview,omitempty" mapstructure:"overview,omitempty"`             // 概要描述
	PosterPath       *string          `json:"poster_path,omitempty" mapstructure:"poster_path,omitempty"`       // 海报图片
	BackdropPath     *string          `json:"backdrop_path,omitempty" mapstructure:"backdrop_path,omitempty"`   // 背景图片
	Seasons          []Season         `json:"seasons" mapstructure:"seasons"`                                   // 节目包含的所有季的列表
	NumberOfSeasons  int              `json:"number_of_seasons" mapstructure:"number_of_seasons"`               // 目包含的总季数
	NumberOfEpisodes int              `json:"number_of_episodes" mapstructure:"number_of_episodes"`             // 节目包含的总集数
	VoteAverage      *float64         `json:"vote_average,omitempty" mapstructure:"vote_average,omitempty"`     // 评分
	FirstAirDate     *string          `json:"first_air_date,omitempty" mapstructure:"first_air_date,omitempty"` // 节目的首播日期
	Genres           []map[string]any `json:"genres,omitempty" mapstructure:"genres,omitempty"`                 // 类型列表
	OriginCountry    []string         `json:"origin_country,omitempty" mapstructure:"origin_country,omitempty"` // 原产国
	ExternalIDs      map[string]any   `json:"external_ids,omitempty" mapstructure:"external_ids,omitempty"`     // 外部 ID
	Other            map[string]any   `mapstructure:",remain"`                                                  // 额外字段
}

// 返回各季集数（episode_count）的映射，键为季编号，值为该季集数
func (t *TVShow) SeasonEpisodeCounts() map[int]int {
	counts := make(map[int]int, len(t.Seasons))
	for _, item := range t.Seasons {
		if item.EpisodeCount != nil {
			counts[item.SeasonNumber] = *item.EpisodeCount
		}
	}
	return counts
}

// 返回指定季的 air_date
func (t *TVShow) FindAirdateBySeasonNumber(seasonNumber int) *string {
	for _, item := range t.Seasons {
		if item.SeasonNumber == seasonNumber {
			return item.AirDate
		}
	}
	return nil
}

// 返回通过有效性与时间顺序规则筛选后的季列表
func (t *TVShow) ValidSeasons() []Season {
	seasons := make([]Season, 0, len(t.Seasons))
	for _, season := range t.Seasons {
		if season.SeasonNumber <= 0 {
			logger.Debug("Ignoring season %d due to invalid season number", season.SeasonNumber)
			continue
		}
		if season.EpisodeCount == nil || *season.EpisodeCount <= 0 {
			logger.Debug("Ignoring season %d due to missing episode count", season.SeasonNumber)
			continue
		}
		if season.AirDate == nil || strings.TrimSpace(*season.AirDate) == "" {
			logger.Debug("Ignoring season %d due to missing air date", season.SeasonNumber)
			continue
		}
		seasons = append(seasons, season)
	}

	sort.Slice(seasons, func(i, j int) bool {
		return seasons[i].SeasonNumber < seasons[j].SeasonNumber
	})

	valid := seasons[:0]
	prevAirDate := ""
	for _, season := range seasons {
		airDate := strings.TrimSpace(*season.AirDate)
		if prevAirDate != "" && airDate <= prevAirDate {
			logger.Debug("Ignoring season %d due to invalid air date", season.SeasonNumber)
			continue
		}
		valid = append(valid, season)
		prevAirDate = airDate
	}

	return valid
}

// 返回有效季数量
func (t *TVShow) ValidSeasonCount() int {
	return len(t.ValidSeasons())
}

// 按有效季顺序返回指定位置的 air_date（从 1 开始）
func (t *TVShow) AirdateByValidOrder(order int) *string {
	if order <= 0 {
		return nil
	}

	meaningful := t.ValidSeasons()
	if len(meaningful) < order {
		return nil
	}

	return meaningful[order-1].AirDate
}

func (t *TVShow) GenreIds() []int {
	ids := make([]int, len(t.Genres))
	for i, item := range t.Genres {
		if id, idOk := item["id"].(float64); idOk {
			ids[i] = int(id)
		}
	}
	return ids
}

func (t *TVShow) Decode(data map[string]any) error {
	err := decodeWithMapstructure(data, t)
	if err != nil {
		return err
	}
	return nil
}

func (t TVShow) MarshalJSON() ([]byte, error) {
	fields := tmdbFields(t.Other)
	fields["id"] = t.ID
	var seasons []map[string]any
	if t.Seasons != nil {
		seasons = make([]map[string]any, len(t.Seasons))
		for i, season := range t.Seasons {
			seasons[i] = season.jsonFields()
		}
	}
	fields["seasons"] = seasons
	fields["number_of_seasons"] = t.NumberOfSeasons
	fields["number_of_episodes"] = t.NumberOfEpisodes
	setOptional(fields, "name", t.Name)
	setOptional(fields, "original_name", t.OriginalName)
	setOptional(fields, "overview", t.Overview)
	setOptional(fields, "poster_path", t.PosterPath)
	setOptional(fields, "backdrop_path", t.BackdropPath)
	setOptional(fields, "vote_average", t.VoteAverage)
	setOptional(fields, "first_air_date", t.FirstAirDate)
	if len(t.Genres) != 0 {
		fields["genres"] = t.Genres
	}
	if len(t.OriginCountry) != 0 {
		fields["origin_country"] = t.OriginCountry
	}
	if len(t.ExternalIDs) != 0 {
		fields["external_ids"] = t.ExternalIDs
	}
	return json.Marshal(fields)
}

func (t *TVShow) UpdateSeasonStats() {
	count := 0
	for _, season := range t.Seasons {
		if season.SeasonNumber != 0 { // 不计算第0季
			count++
		}
	}
	t.NumberOfSeasons = count

	total := 0
	for _, season := range t.Seasons {
		if season.SeasonNumber != 0 && season.EpisodeCount != nil { // 不计算第0季
			total += *season.EpisodeCount
		}
	}
	t.NumberOfEpisodes = total
}

// 当 Seasons 被修改时, 提供一个方法来更新统计
func (t *TVShow) SetSeasons(seasons []Season) {
	t.Seasons = seasons
	t.UpdateSeasonStats()
}
