package references

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"curetmdbanime/internal/collection"
)

// SeasonHint 是搜索结果中明确标注的季或分割放送信息。集数未知时 Count 为 0；
// 仅有后半段标记时 Number 为 0，不能据此新增一季。
type SeasonHint struct {
	Number       int
	Date         string
	Count        int
	Continuation bool
}

// SeasonHints 仅搜索一次，返回按首播日期排序的只读结果。
// 只读缓存时，nil 表示未命中，非 nil 的空切片表示已确认没有匹配项。
func (b *BangumiAPIClient) SeasonHints(ctx context.Context, title, from, to string, cachedOnly bool) ([]SeasonHint, error) {
	key := "season-hints:" + from + ":" + to + ":" + title
	if cached, ok := b.cache.Get(key); ok {
		return cached.([]SeasonHint), nil
	}
	if cachedOnly || title == "" || from == "" || to == "" {
		return nil, nil
	}
	start, err := time.Parse(DateFormat, from)
	if err != nil {
		return nil, err
	}
	end, err := time.Parse(DateFormat, to)
	if err != nil {
		return nil, err
	}
	if start.After(end) {
		return nil, fmt.Errorf("Bangumi 搜索起始日期 %s 晚于结束日期 %s", from, to)
	}

	base := normalizeHintTitle(title)
	if base == "" {
		return nil, nil
	}
	start = start.AddDate(0, 0, -SearchDateRangeOffset)
	end = end.AddDate(0, 0, SearchDateRangeOffset)
	items, complete, err := b.searchSubjects(ctx, title, start, end)
	if err != nil {
		return nil, err
	}
	byDate := make(map[string]SeasonHint)
	for _, item := range items {
		hint, ok := bangumiSeasonHint(item, base)
		if !ok {
			continue
		}
		date, err := time.Parse(DateFormat, hint.Date)
		if err != nil || date.Before(start) || date.After(end) {
			continue
		}
		if prev, found := byDate[hint.Date]; found && prev != hint {
			// 同日条目有冲突，后续重复项也不能恢复该日期。
			byDate[hint.Date] = SeasonHint{}
			continue
		}
		byDate[hint.Date] = hint
	}
	hints := make([]SeasonHint, 0, len(byDate))
	for _, hint := range byDate {
		if hint.Date != "" {
			hints = append(hints, hint)
		}
	}
	slices.SortFunc(hints, func(a, b SeasonHint) int { return strings.Compare(a.Date, b.Date) })
	if len(hints) > 0 {
		b.cache.Set(key, hints, 24*time.Hour)
	} else if complete && len(byDate) == 0 {
		b.cache.Set(key, hints, BangumiCacheTTL)
	}
	return hints, nil
}

var (
	hintSeason       = regexp.MustCompile(`(?:` + RegexPatternChineseSeason + `|(?:season|s)([0-9]+|[ivx]+)|([0-9]+)(?:st|nd|rd|th)season)$`)
	hintContinuation = regexp.MustCompile(`(?:part(?:0*2|ii)|第?[2二]クール|[后後]半(?:部|段)?|[后後]篇)$`)
	hintExcluded     = regexp.MustCompile(`剧场版|劇場版|电影|電影|外传|外傳|外伝|番外|特别篇|特別篇|重制|重製|重置版|重启|重啟|ova|oad|movie|spinoff|reboot|remake`)
)

func normalizeHintTitle(title string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsPunct(r), unicode.IsSymbol(r), unicode.IsSpace(r):
			return -1
		case '０' <= r && r <= '９':
			return '0' + r - '０'
		}
		return unicode.ToLower(r)
	}, title)
}

// 仅移除明确的季号和后半段后缀，保留其他副标题以区分同名作品及外传。
func parseHintTitle(name string) (base string, number int, continuation bool) {
	base = name
	if part := hintContinuation.FindStringIndex(base); part != nil {
		base, continuation = base[:part[0]], true
	}
	if match := hintSeason.FindStringSubmatch(base); match != nil {
		base = strings.TrimSuffix(base, match[0])
		for _, digits := range match[1:] {
			if digits != "" {
				number = numberConverter(digits)
				break
			}
		}
	}
	return base, number, continuation
}

func bangumiSeasonHint(item map[string]any, base string) (SeasonHint, bool) {
	if !strings.EqualFold(collection.GetString(item, BangumiPlatform), "TV") ||
		(item[BangumiSearchType] != nil && collection.GetInt(item, BangumiSearchType) != BangumiSearchTypeAnime) {
		return SeasonHint{}, false
	}
	name := normalizeHintTitle(collection.GetString(item, BangumiName))
	if !strings.HasPrefix(name, base) {
		return SeasonHint{}, false
	}
	// 只有原名可以确认作品身份，中文名仅补充季号或否决矛盾的候选。
	rest, number, part := parseHintTitle(name[len(base):])
	if rest != "" {
		return SeasonHint{}, false
	}
	cn := normalizeHintTitle(collection.GetString(item, BangumiNameCN))
	if hintExcluded.MatchString(cn) {
		return SeasonHint{}, false
	}
	cnBase, cnNumber, cnPart := parseHintTitle(cn)
	if hintSeason.MatchString(cnBase) || (number != 0 && cnNumber != 0 && number != cnNumber) {
		return SeasonHint{}, false
	}
	number = max(number, cnNumber)
	if number == 0 && !part && !cnPart {
		return SeasonHint{}, false
	}
	count, estimated := bangumiEpisodeCount(item)
	if estimated {
		count = 0
	}
	return SeasonHint{
		Number:       number,
		Date:         collection.GetString(item, "date"),
		Count:        count,
		Continuation: part || cnPart,
	}, true
}
