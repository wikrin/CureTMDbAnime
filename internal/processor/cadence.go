package processor

import (
	"sort"
	"time"

	"curetmdbanime/internal/collection"
)

// 播出节奏仅用于诊断；无论日期缺失还是出现明显休播，
// 分季边界始终只由参照条目决定。
type episodeCadence struct {
	dated, missing, hiatus, irregular, sameDay int
	medianDays, continuity                     float64
}

func validEpisodeDate(episode map[string]any) string {
	date := collection.GetString(episode, "air_date")
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return ""
	}
	return date
}

func analyzeEpisodeCadence(episodes []map[string]any) episodeCadence {
	result := episodeCadence{}
	dates := make([]time.Time, 0, len(episodes))
	for _, episode := range episodes {
		date := validEpisodeDate(episode)
		if date == "" {
			result.missing++
			continue
		}
		parsed, _ := time.Parse(time.DateOnly, date)
		dates = append(dates, parsed)
	}
	result.dated = len(dates)
	sort.Slice(dates, func(i, j int) bool { return dates[i].Before(dates[j]) })
	gaps := make([]float64, 0, len(dates))
	for i := 1; i < len(dates); i++ {
		days := dates[i].Sub(dates[i-1]).Hours() / 24
		if days == 0 {
			result.sameDay++
			continue
		}
		gaps = append(gaps, days)
	}
	if len(gaps) == 0 {
		return result
	}
	sorted := append([]float64(nil), gaps...)
	sort.Float64s(sorted)
	middle := len(sorted) / 2
	result.medianDays = sorted[middle]
	if len(sorted)%2 == 0 {
		result.medianDays = (sorted[middle-1] + sorted[middle]) / 2
	}
	regular := 0
	for _, gap := range gaps {
		// 间隔同时超过中位数的四倍和四周时视为长休播。
		// 中位数上下 50% 范围内的间隔视为连续，其余间隔视为异常。
		if gap > max(28, 4*result.medianDays) {
			result.hiatus++
		} else if gap >= 0.5*result.medianDays && gap <= 1.5*result.medianDays {
			regular++
		} else {
			result.irregular++
		}
	}
	result.continuity = float64(regular) / float64(len(gaps))
	return result
}
