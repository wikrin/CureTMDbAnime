package processor

import (
	"math"
	"sort"
	"time"

	"curetmdbanime/internal/collection"
)

// 剧集按播出顺序传入。保留原始下标，避免把已知季内的休播当成溢出边界。
type episodeCadence struct {
	dated, missing, hiatus, irregular, sameDay int
	medianDays, continuity                     float64
	gaps                                       []int // gaps[i] 是第 i 集与其直接前一集的间隔，日期缺失时为零
}

// 统一使用 UTC 日序；无效日期排在所有有效日期之后。
const missingAirDay = math.MaxInt

type timelineEpisode struct {
	raw map[string]any
	day int
}

func airDay(date string) int {
	parsed, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return missingAirDay
	}
	return int(parsed.Unix() / (24 * 60 * 60))
}

func datedEpisodes(episodes []map[string]any) []timelineEpisode {
	result := make([]timelineEpisode, len(episodes))
	for i, episode := range episodes {
		result[i] = timelineEpisode{raw: episode, day: airDay(collection.GetString(episode, "air_date"))}
	}
	return result
}

func (e timelineEpisode) date() string {
	if e.day == missingAirDay {
		return ""
	}
	return collection.GetString(e.raw, "air_date")
}

func (c episodeCadence) longGap(days int) bool {
	return c.medianDays > 0 && float64(days) > max(28, 4*c.medianDays)
}

func analyzeEpisodeCadence(episodes []timelineEpisode) episodeCadence {
	result := episodeCadence{gaps: make([]int, len(episodes))}
	last := missingAirDay
	sorted := make([]int, 0, len(episodes))
	for i, episode := range episodes {
		if episode.day == missingAirDay {
			result.missing++
			last = missingAirDay
			continue
		}
		result.dated++
		if last != missingAirDay {
			days := episode.day - last
			if days == 0 {
				result.sameDay++
			} else if days > 0 {
				result.gaps[i] = days
				sorted = append(sorted, days)
			}
		}
		last = episode.day
	}
	if len(sorted) == 0 {
		return result
	}
	sort.Ints(sorted)
	middle := len(sorted) / 2
	result.medianDays = float64(sorted[middle])
	if len(sorted)%2 == 0 {
		result.medianDays = float64(sorted[middle-1]+sorted[middle]) / 2
	}
	regular := 0
	for _, gap := range sorted {
		// 间隔同时超过中位数的四倍和四周时视为长休播。
		// 中位数上下 50% 范围内的间隔视为连续，其余间隔视为异常。
		if result.longGap(gap) {
			result.hiatus++
		} else if float64(gap) >= 0.5*result.medianDays && float64(gap) <= 1.5*result.medianDays {
			regular++
		} else {
			result.irregular++
		}
	}
	result.continuity = float64(regular) / float64(len(sorted))
	return result
}
