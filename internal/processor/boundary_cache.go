package processor

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/config"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
)

const boundaryTTL = 7 * 24 * time.Hour

type boundaryRecord struct {
	Episode  model.IntPair `json:"episode"`
	ID       int           `json:"id"`
	Date     string        `json:"date"`
	Source   string        `json:"source"`
	Expected int           `json:"expected"`
}

type boundaryHistory struct {
	Rules   [32]byte         `json:"rules"`
	Expires time.Time        `json:"expires"`
	Starts  []boundaryRecord `json:"starts"`
}

func ruleSignature(ref *seriesReference, show model.TVShow) [32]byte {
	// 不把逐周增长的 TMDB 实际集数放入规则签名。
	data, _ := json.Marshal([]any{ref.source, ref.SeriesEntry, config.AppSettings.ReferencePriority, collection.GetInt(show.ExternalIDs, "tvdb_id"), show.OriginalName})
	return sha256.Sum256(data)
}

func boundaryPath(id int) string {
	return filepath.Join(config.AppSettings.DataDir, "boundaries", fmt.Sprintf("%d.json", id))
}

func (ss *SeasonSplitter) loadBoundaries(id int, signature [32]byte, t *seasonTimeline) ([]seasonCut, time.Time) {
	var h boundaryHistory
	key := fmt.Sprintf("season_starts_%d", id)
	if cached, ok := ss.GetLogicCache().Get(key); ok {
		h = cached.(boundaryHistory)
	} else if config.AppSettings.DataDir != "" {
		buf, err := os.ReadFile(boundaryPath(id))
		if errors.Is(err, os.ErrNotExist) {
			return nil, time.Time{}
		}
		if err == nil {
			err = json.Unmarshal(buf, &h)
		}
		if err != nil {
			logger.Warn("读取季首记录失败: tmdbID=%d, 原因=%v", id, err)
			return nil, time.Time{}
		}
	}
	if h.Rules != signature || !time.Now().Before(h.Expires) {
		return nil, time.Time{}
	}
	var cuts []seasonCut
	next := t.start
	for _, record := range h.Starts {
		i := slices.IndexFunc(t.episodes[next:], func(ep map[string]any) bool { return originalKey(ep) == record.Episode })
		if i < 0 {
			break
		}
		i += next
		current := t.episodes[i]
		if t.excluded[record.Episode] || record.ID != collection.GetInt(current, "id") || record.Date != validEpisodeDate(current) {
			break
		}
		cuts = append(cuts, seasonCut{i, record.Source, record.Expected})
		next = i + 1
	}
	return cuts, h.Expires
}

func (ss *SeasonSplitter) saveBoundaries(id int, signature [32]byte, t *seasonTimeline, cuts []seasonCut) {
	h := boundaryHistory{Rules: signature, Expires: time.Now().Add(boundaryTTL)}
	for _, cut := range cuts {
		ep := t.episodes[cut.index]
		h.Starts = append(h.Starts, boundaryRecord{originalKey(ep), collection.GetInt(ep, "id"), validEpisodeDate(ep), cut.source, cut.expected})
	}
	ss.GetLogicCache().Set(fmt.Sprintf("season_starts_%d", id), h, boundaryTTL)
	if config.AppSettings.DataDir == "" {
		return
	}
	if err := writeBoundaries(boundaryPath(id), h); err != nil {
		logger.Warn("保存季首记录失败，继续使用内存缓存: tmdbID=%d, 原因=%v", id, err)
	}
}

func writeBoundaries(path string, h boundaryHistory) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".season-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(h)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
