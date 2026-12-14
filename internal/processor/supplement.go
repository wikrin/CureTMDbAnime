package processor

import (
	"context"
	"slices"
	"time"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/config"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
)

// 只持久化外部确认的边界。原始季和休播推断每次从本次 TMDB 响应计算。
type supplementResult struct {
	cuts    []seasonCut
	history *boundaryHistory
}

func (ss *SeasonSplitter) supplement(ctx context.Context, show model.TVShow, primary *seriesReference, t *seasonTimeline) supplementResult {
	if !slices.Contains(show.GenreIds(), 16) || !slices.Contains(show.OriginCountry, "JP") {
		return supplementResult{cuts: t.localCuts(primary, nil, nil)}
	}
	sig := ruleSignature(primary, show)
	previous, expires := ss.loadBoundaries(show.ID, sig, t)
	// 每天最多主动复核一次已覆盖区间；新剧集超出预期范围仍可触发补查。
	if len(previous) > 0 && time.Until(expires) > boundaryTTL-24*time.Hour && !t.needsLookup(previous) {
		return supplementResult{cuts: t.localCuts(primary, previous, nil)}
	}
	fresh, continued := ss.lookupStarts(ctx, show, primary, t)
	cuts := mergeBoundaryHistory(previous, fresh, continued)
	var history *boundaryHistory
	if len(fresh) > 0 || len(cuts) != len(previous) {
		history = t.boundaryHistory(sig, cuts)
	}
	return supplementResult{cuts: t.localCuts(primary, cuts, continued), history: history}
}

// 新证据优先。历史季首只能填入本次未覆盖的区间，不能恢复已修正或明确续播的位置。
func mergeBoundaryHistory(previous, fresh []seasonCut, continued map[int]bool) []seasonCut {
	if len(previous) == 0 {
		return fresh
	}
	if len(fresh) == 0 {
		return slices.DeleteFunc(previous, func(c seasonCut) bool { return continued[c.index] })
	}
	merged := make([]seasonCut, 0, len(previous)+len(fresh))
	i := 0
	for _, old := range previous {
		if continued[old.index] {
			continue
		}
		for i < len(fresh) && fresh[i].index <= old.index {
			merged = append(merged, fresh[i])
			i++
		}
		if i > 0 && !fresh[i-1].precedes(old) || i < len(fresh) && !old.precedes(fresh[i]) {
			continue
		}
		merged = append(merged, old)
	}
	return append(merged, fresh[i:]...)
}

func (c seasonCut) precedes(next seasonCut) bool {
	if c.index+max(1, c.expected) > next.index {
		return false
	}
	return c.source != next.source || c.sourceSeason < next.sourceSeason
}

// 优先读取其他来源已有的完整缓存，再对未覆盖部分按用户优先级补查。
func (ss *SeasonSplitter) lookupStarts(ctx context.Context, show model.TVShow, primary *seriesReference, t *seasonTimeline) ([]seasonCut, map[int]bool) {
	var cuts []seasonCut
	var continued map[int]bool
	tvdbID := collection.GetInt(show.ExternalIDs, "tvdb_id")
	from, to := t.dateRange()
	budget, cancel := net.WithSupplementBudget(ctx)
	defer cancel()
	var triedTVDB, triedBangumi bool
	for _, cachedOnly := range []bool{true, false} {
		for _, source := range config.AppSettings.ReferencePriority {
			if source == primary.source {
				continue
			}
			if !cachedOnly && (net.SupplementExhausted(budget) || !t.needsLookup(cuts)) {
				break
			}
			var extra []seasonCut
			var err error
			switch source {
			case "tvdb":
				if triedTVDB || tvdbID <= 0 || ss.tvdbAPI == nil {
					continue
				}
				entry := ss.tvdbAPI.CachedSeriesEpisodes(tvdbID)
				if entry == nil && !cachedOnly {
					entry, err = ss.fetchTVDBEntry(budget, tvdbID)
				}
				if entry != nil {
					triedTVDB = true
					extra = t.tvdbCuts(entry)
				}
			case "bangumi":
				if triedBangumi || ss.bangumiAPI == nil || show.OriginalName == nil || from == "" {
					continue
				}
				hints, searchErr := ss.bangumiAPI.SeasonHints(budget, *show.OriginalName, from, to, cachedOnly)
				err = searchErr
				if hints != nil {
					triedBangumi = true
					extra, continued = t.bangumiCuts(hints)
				}
			}
			if err != nil {
				logger.Warn("补充分季查询失败，保留已有依据: tmdbID=%d, 来源=%s, 原因=%v", show.ID, source, err)
				if metadataBuildAborted(err) || net.SupplementExhausted(budget) {
					return cuts, continued
				}
				continue
			}
			cuts = extendCuts(cuts, extra, continued)
		}
	}
	return cuts, continued
}
