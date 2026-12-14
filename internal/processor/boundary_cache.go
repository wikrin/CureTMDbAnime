package processor

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"curetmdbanime/internal/collection"
	"curetmdbanime/internal/config"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
)

const boundaryTTL = 7 * 24 * time.Hour

type boundaryRecord struct {
	Episode      model.IntPair `json:"episode"`
	ID           int           `json:"id"`
	Date         string        `json:"date"`
	Source       string        `json:"source"`
	SourceSeason int           `json:"source_season"`
	Expected     int           `json:"expected"`
	Expires      time.Time     `json:"expires,omitzero"` // 未指定时沿用整份记录的到期时间。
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

func boundaryDir() string {
	return filepath.Join(config.AppSettings.DataDir, "boundaries")
}

func boundaryPath(id int) string {
	return filepath.Join(boundaryDir(), strconv.Itoa(id)+".json")
}

// PruneExpiredBoundaries 在服务启动时清理整份已到期的季首缓存。
func PruneExpiredBoundaries() {
	if config.AppSettings.DataDir == "" {
		return
	}
	entries, err := os.ReadDir(boundaryDir())
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Warn("扫描季首缓存目录失败: %v", err)
		}
		return
	}
	now := time.Now()
	for _, entry := range entries {
		stem, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		id, err := strconv.Atoi(stem)
		if err != nil || id <= 0 || strconv.Itoa(id) != stem {
			continue
		}
		expires := readBoundaryFile(id).Expires
		if !expires.IsZero() && !now.Before(expires) {
			removeBoundaryFile(id)
		}
	}
}

func readBoundaryFile(id int) boundaryHistory {
	var h boundaryHistory
	buf, err := os.ReadFile(boundaryPath(id))
	if err == nil {
		err = json.Unmarshal(buf, &h)
	}
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Warn("读取季首记录失败: tmdbID=%d, 原因=%v", id, err)
		}
		return boundaryHistory{}
	}
	return h
}

func removeBoundaryFile(id int) {
	if err := os.Remove(boundaryPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("删除季首记录失败: tmdbID=%d, 原因=%v", id, err)
	}
}

func (ss *SeasonSplitter) loadBoundaries(id int, signature [32]byte, t *seasonTimeline) ([]seasonCut, time.Time) {
	var h boundaryHistory
	key := fmt.Sprintf("season_starts_%d", id)
	if cached, ok := ss.GetLogicCache().Get(key); ok {
		h = cached.(boundaryHistory)
	} else if config.AppSettings.DataDir != "" {
		h = readBoundaryFile(id)
	}
	now := time.Now()
	if h.Rules != signature || !now.Before(h.Expires) {
		return nil, time.Time{}
	}
	var cuts []seasonCut
	earliest := h.Expires
	next := t.start
	for _, record := range h.Starts {
		if record.SourceSeason <= 0 {
			return nil, time.Time{}
		}
		expires := record.Expires
		if expires.IsZero() {
			expires = h.Expires
		}
		if expires.Before(earliest) {
			earliest = expires
		}
		if !now.Before(expires) {
			continue
		}
		i := slices.IndexFunc(t.episodes[next:], func(ep map[string]any) bool { return originalKey(ep) == record.Episode })
		if i < 0 {
			break
		}
		i += next
		current := t.episodes[i]
		if t.excluded[record.Episode] || record.ID != collection.GetInt(current, "id") || record.Date != validEpisodeDate(current) {
			break
		}
		cuts = append(cuts, seasonCut{index: i, source: record.Source, sourceSeason: record.SourceSeason, expected: record.Expected, expires: expires})
		next = i + 1
	}
	return cuts, earliest
}

func (t *seasonTimeline) boundaryHistory(signature [32]byte, cuts []seasonCut) *boundaryHistory {
	h := &boundaryHistory{Rules: signature, Starts: make([]boundaryRecord, len(cuts))}
	renewed := time.Now().Add(boundaryTTL)
	for i, cut := range cuts {
		ep := t.episodes[cut.index]
		expires := cut.expires
		if expires.IsZero() {
			expires = renewed
		}
		if expires.After(h.Expires) {
			h.Expires = expires
		}
		h.Starts[i] = boundaryRecord{
			Episode: originalKey(ep), ID: collection.GetInt(ep, "id"), Date: validEpisodeDate(ep),
			Source: cut.source, SourceSeason: cut.sourceSeason, Expected: cut.expected, Expires: cut.expires,
		}
	}
	return h
}

func (ss *SeasonSplitter) saveBoundaries(id int, h boundaryHistory) {
	key := fmt.Sprintf("season_starts_%d", id)
	if len(h.Starts) == 0 {
		ss.GetLogicCache().Delete(key)
		if config.AppSettings.DataDir != "" {
			removeBoundaryFile(id)
		}
		return
	}
	ss.GetLogicCache().Set(key, h, time.Until(h.Expires))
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
