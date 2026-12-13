package processor

import (
	"context"
	"slices"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/config"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
)

// 补充来源只贡献季首，不改变主参照或共享缓存中的季条目。
func (ss *SeasonSplitter) supplement(ctx context.Context, show model.TVShow, primary *seriesReference, t *seasonTimeline) []seasonCut {
	var cuts []seasonCut
	var continued map[int]bool
	if !slices.Contains(show.GenreIds(), 16) || !slices.Contains(show.OriginCountry, "JP") {
		return t.localCuts(primary, nil, nil)
	}
	tvdbID := collection.GetInt(show.ExternalIDs, "tvdb_id")
	from, to := t.dateRange()
	budget, cancel := net.WithSupplementBudget(ctx)
	defer cancel()
	// 先利用已完成的结果。在缓存无法覆盖时才按配置顺序消耗网络配额。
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
					return t.localCuts(primary, cuts, continued)
				}
				continue
			}
			cuts = extendCuts(cuts, extra, continued)
		}
	}
	return t.localCuts(primary, cuts, continued)
}
