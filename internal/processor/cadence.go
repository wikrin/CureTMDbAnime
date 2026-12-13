package processor

import (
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

func validEpisodeDate(episode map[string]any) string {
	date := collection.GetString(episode, "air_date")
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return ""
	}
	return date
}

func (c episodeCadence) longGap(days int) bool {
	return c.medianDays > 0 && float64(days) > max(28, 4*c.medianDays)
}

func analyzeEpisodeCadence(episodes []map[string]any) episodeCadence {
	result := episodeCadence{gaps: make([]int, len(episodes))}
	var last time.Time
	sorted := make([]int, 0, len(episodes))
	for i, episode := range episodes {
		d, err := time.Parse(time.DateOnly, collection.GetString(episode, "air_date"))
		if err != nil {
			result.missing++
			last = time.Time{}
			continue
		}
		result.dated++
		if !last.IsZero() {
			days := int(d.Sub(last).Hours() / 24)
			if days == 0 {
				result.sameDay++
			} else if days > 0 {
				result.gaps[i] = days
				sorted = append(sorted, days)
			}
		}
		last = d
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
