package processor

import (
	"slices"
	"sort"
	"time"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/references"
)

// 下标始终指向去重后的 TMDB 正片。电影、特别篇和跨剧引用不占正片位置。
type seasonTimeline struct {
	episodes          []map[string]any
	cadence           episodeCadence
	start, lastSeason int
	excluded          map[model.IntPair]bool
	// 已知季的实际首集位置，用于比较历史季间、季内休播。
	priorStarts []int
}

func originalKey(ep map[string]any) model.IntPair {
	return model.IntPair{Season: collection.GetInt(ep, "season_number"), Episode: collection.GetInt(ep, "episode_number")}
}

func (t *seasonTimeline) originalStart(i int) bool {
	if i == 0 {
		return false
	}
	current, previous := originalKey(t.episodes[i]), originalKey(t.episodes[i-1])
	return current.Season > previous.Season && current.Episode == 1
}

type seasonCut struct {
	index        int
	source       string
	sourceSeason int // 仅比较同一来源的季首，不能直接作为输出季号。
	expected     int
	expires      time.Time // 复用的历史记录保留原到期时间。
}

// 只把唯一对应的首播日（允许跨时区相差一天）当成外部边界。
// 同日批量上线时仅 TVDB 已对齐的累计集数可以消歧。
func (t *seasonTimeline) matchDate(date string, offset int) int {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return -1
	}
	from, to := day.AddDate(0, 0, -1).Format(time.DateOnly), day.AddDate(0, 0, 1).Format(time.DateOnly)
	if offset >= 0 && offset < len(t.episodes) && collection.GetString(t.episodes[offset], "air_date") == date {
		return offset
	}
	// 排序时无效日期排在末尾。只查找日期窗口中的候选，无需反复遍历全剧。
	first := sort.Search(len(t.episodes), func(i int) bool {
		d := validEpisodeDate(t.episodes[i])
		return d == "" || d >= from
	})
	if first == len(t.episodes) {
		return -1
	}
	if d := validEpisodeDate(t.episodes[first]); d == "" || d > to {
		return -1
	}
	if first+1 < len(t.episodes) {
		if d := validEpisodeDate(t.episodes[first+1]); d != "" && d <= to {
			return -1
		}
	}
	return first
}

// 季号可能因两边分割方式不同而错位。TVDB 只提供分界位置，输出季号由主参照连续递增。
func (t *seasonTimeline) tvdbCuts(entry *model.SeriesEntry) []seasonCut {
	var result []seasonCut
	offset, previous := 0, 0
	aligned := true
	for _, season := range entry.Seasons {
		n, count := season.SeasonNumber, season.EpisodeCount
		if n != previous+1 {
			aligned = false
		}
		previous = n
		index := -1
		if season.HasFirstEpisode && n > 1 {
			if season.FirstAirDate != "" {
				pos := -1
				if aligned {
					pos = offset
				}
				index = t.matchDate(season.FirstAirDate, pos)
				// 缺失的前序季不能用一个孤立的远期日期跳过。
				if index >= t.start && (!aligned || index != offset) && n != t.lastSeason+len(result)+1 && !t.originalStart(index) && !t.cadence.longGap(t.cadence.gaps[index]) {
					index = -1
				}
			} else if aligned && offset < len(t.episodes) && (offset == t.start || len(result) > 0 || t.originalStart(offset)) {
				index = offset
			}
		}
		if index >= t.start && index > 0 && !t.excluded[originalKey(t.episodes[index])] {
			if len(result) > 0 && index <= result[len(result)-1].index {
				break
			}
			result = append(result, seasonCut{index: index, source: "tvdb", sourceSeason: n, expected: count})
		}
		if index >= 0 {
			offset = index
			aligned = true
		} else if n > 1 && season.FirstAirDate != "" {
			aligned = false
		}
		aligned = aligned && season.HasFirstEpisode && count > 0 && !season.EpisodeCountEstimated
		offset += count
	}
	return result
}

// 不把“第 N 季 后半”当成下一季。显式的续播证据同时禁止在此处按日期拆分。
func (t *seasonTimeline) bangumiCuts(hints []references.SeasonHint) ([]seasonCut, map[int]bool) {
	var result []seasonCut
	continued := make(map[int]bool)
	// 多个命中都按原始位置依序验证，不能将后续季号直接复制到本剧。
	positions := make(map[int]references.SeasonHint)
	for _, hint := range hints {
		i := t.matchDate(hint.Date, -1)
		if i < t.start || i <= 0 || t.excluded[originalKey(t.episodes[i])] {
			continue
		}
		if hint.Continuation || hint.Number == t.lastSeason {
			continued[i] = true
			continue
		}
		positions[i] = hint
	}
	for i := t.start; i < len(t.episodes); i++ {
		if hint, ok := positions[i]; ok && !continued[i] {
			if hint.Number == t.lastSeason+len(result) {
				continued[i] = true
			}
			if hint.Number == t.lastSeason+len(result)+1 {
				result = append(result, seasonCut{index: i, source: "bangumi", sourceSeason: hint.Number, expected: hint.Count})
			}
		}
	}
	return result, continued
}

// 已确认的区间不可被较低优先级来源再次拆分。仅补充尚未覆盖的尾部。
func extendCuts(cuts, extra []seasonCut, continued map[int]bool) []seasonCut {
	for _, cut := range extra {
		if continued[cut.index] {
			continue
		}
		if len(cuts) > 0 {
			last := cuts[len(cuts)-1]
			if cut.index < last.index+max(1, last.expected) {
				continue
			}
		}
		cuts = append(cuts, cut)
	}
	return cuts
}

func (t *seasonTimeline) strongHiatus(i int, primary *seriesReference) bool {
	if primary.source != "curetmdb" || i == 0 || t.cadence.missing > 0 || t.cadence.dated < 5 || t.cadence.continuity < 0.5 || !t.cadence.longGap(t.cadence.gaps[i]) {
		return false
	}
	gap := t.cadence.gaps[i]
	if gap < 180 {
		return false
	}
	// 连续编号的正片才可推断，避免被显式引用、缺集或批量上线误导。
	a, b := originalKey(t.episodes[i-1]), originalKey(t.episodes[i])
	if a.Season != b.Season || a.Episode+1 != b.Episode || t.excluded[a] {
		return false
	}
	if i+1 < len(t.episodes) && t.cadence.gaps[i+1] == 0 {
		return false
	}
	if i+2 < len(t.episodes) {
		for _, days := range t.cadence.gaps[i+1 : i+3] {
			if float64(days) < 0.5*t.cadence.medianDays || float64(days) > 1.5*t.cadence.medianDays {
				return false
			}
		}
	}
	kind := collection.GetString(t.episodes[i-1], "episode_type")
	if kind == "mid_season_finale" || kind == "mid-season finale" {
		return false
	}
	supported := kind == "finale" || kind == "season_finale"
	for j, days := range t.cadence.gaps[:i] {
		if !t.cadence.longGap(days) {
			continue
		}
		if slices.Contains(t.priorStarts, j) {
			if days >= 90 && gap*2 >= days {
				supported = true
			}
		} else if days*2 >= gap {
			return false
		}
	}
	return supported
}

func (t *seasonTimeline) localCuts(ref *seriesReference, cuts []seasonCut, continued map[int]bool) []seasonCut {
	// 原始季和历史规律只在外部未覆盖的部分生效。时间推断至多一次。
	from := t.start
	if len(cuts) > 0 {
		last := cuts[len(cuts)-1]
		from = last.index + max(1, last.expected)
	}
	for i := from; i < len(t.episodes); i++ {
		if continued[i] || t.excluded[originalKey(t.episodes[i])] {
			continue
		}
		switch {
		case t.originalStart(i):
			cuts = append(cuts, seasonCut{index: i, source: "tmdb"})
		case len(cuts) == 0 && t.strongHiatus(i, ref):
			cuts = append(cuts, seasonCut{index: i, source: "cadence"})
		}
	}
	return cuts
}

func (t *seasonTimeline) needsLookup(cuts []seasonCut) bool {
	from := t.start
	if len(cuts) > 0 {
		last := cuts[len(cuts)-1]
		from = last.index + max(1, last.expected)
	}
	remaining := 0
	for i := from; i < len(t.episodes); i++ {
		if t.excluded[originalKey(t.episodes[i])] {
			continue
		}
		remaining++
		if remaining >= 6 || t.originalStart(i) || t.cadence.longGap(t.cadence.gaps[i]) {
			return true
		}
	}
	return false
}

func (t *seasonTimeline) dateRange() (string, string) {
	first := validEpisodeDate(t.episodes[t.start])
	if first == "" {
		return "", ""
	}
	end := sort.Search(len(t.episodes)-t.start, func(i int) bool { return validEpisodeDate(t.episodes[t.start+i]) == "" })
	return first, validEpisodeDate(t.episodes[t.start+end-1])
}
