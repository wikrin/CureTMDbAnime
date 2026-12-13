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
	cuts      []seasonCut
	signature [32]byte
	confirmed int
}

func (ss *SeasonSplitter) supplement(ctx context.Context, show model.TVShow, primary *seriesReference, t *seasonTimeline) supplementResult {
	if !slices.Contains(show.GenreIds(), 16) || !slices.Contains(show.OriginCountry, "JP") {
		return supplementResult{cuts: t.localCuts(primary, nil, nil)}
	}
	sig := ruleSignature(primary, show)
	previous, expires := ss.loadBoundaries(show.ID, sig, t)
	// 每天最多主动复核一次已覆盖区间；新剧集超出预期范围仍可触发补查。
	if len(previous) > 0 && time.Until(expires) > boundaryTTL-24*time.Hour && !t.needsLookup(previous) {
		return supplementResult{cuts: t.localCuts(primary, previous, nil), signature: sig}
	}
	fresh, continued := ss.lookupStarts(ctx, show, primary, t)
	confirmed := len(fresh)
	if len(previous) > 0 {
		// 只有再次确认原边界，才用本次数据延长其有效期。首集改变以新证据为准。
		if len(fresh) == 0 && !continued[previous[0].index] {
			fresh = previous
		} else if len(fresh) > 0 && len(fresh) < len(previous) && fresh[0].index == previous[0].index {
			fresh = extendCuts(fresh, previous, continued)
			if len(fresh) > confirmed {
				confirmed = 0
			}
		}
	}
	return supplementResult{cuts: t.localCuts(primary, fresh, continued), signature: sig, confirmed: confirmed}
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
