package processor

import (
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sync"
	"time"

	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
)

const (
	seasonTTL          = 30 * time.Second
	seasonCacheEntries = 128
	seasonCacheBytes   = 16 << 20
)

// 原始字节只读。构建时的去重、重映射和调用方的字段修改均发生在独立副本上。
type seasonResponse struct {
	key     string
	size    int
	expires time.Time
	index   func() (map[int]json.RawMessage, error)
}

type seasonCache struct {
	mu    sync.Mutex
	items map[string]*list.Element
	lru   list.List
	bytes int
}

func (c *seasonCache) remove(e *list.Element) {
	r := c.lru.Remove(e).(*seasonResponse)
	delete(c.items, r.key)
	c.bytes -= r.size
}

func (c *seasonCache) get(key string) *seasonResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.items[key]
	if e == nil {
		return nil
	}
	r := e.Value.(*seasonResponse)
	if !time.Now().Before(r.expires) {
		c.remove(e)
		return nil
	}
	c.lru.MoveToFront(e)
	return r
}

func (c *seasonCache) discard(r *seasonResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// 另一位调用方可能已重新确认过这份响应。
	if e := c.items[r.key]; e != nil && e.Value == r {
		c.remove(e)
	}
}

func (c *seasonCache) put(r *seasonResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(r)
}

func (c *seasonCache) putLocked(r *seasonResponse) {
	if r.size > seasonCacheBytes || !time.Now().Before(r.expires) {
		return
	}
	if c.items == nil {
		c.items = make(map[string]*list.Element)
	}
	if old := c.items[r.key]; old != nil {
		if old.Value.(*seasonResponse).expires.After(r.expires) {
			return
		}
		c.remove(old)
	}
	c.items[r.key] = c.lru.PushFront(r)
	c.bytes += r.size
	for c.lru.Len() > seasonCacheEntries || c.bytes > seasonCacheBytes {
		c.remove(c.lru.Back())
	}
}

// 构建始终走元数据配额。待发布的响应也有容量上限，构建失败时整批丢弃。
func (u *UpstreamTMDB) buildSeason(ctx context.Context, id, number int, params url.Values, pending *seasonCache) (map[string]any, error) {
	key := seasonURL(id, number, params)
	body, fetchErr := u.fetch(ctx, key)
	season, err := decodeTMDB(body, fetchErr)
	if err != nil {
		return nil, err
	}
	rows, ok := season["episodes"].([]any)
	if !ok {
		return nil, fmt.Errorf("missing episode data")
	}
	if value, found := season["season_number"]; found && value != float64(number) {
		return nil, fmt.Errorf("unexpected season number, expected %d", number)
	}
	season["season_number"] = float64(number)
	// 构建需要完整的来源，不能跳过坏行或把缺失集号写成 -1。
	episodes := make([]map[string]any, len(rows))
	for i, row := range rows {
		episode, _ := row.(map[string]any)
		episodeNumber, ok := episode["episode_number"].(float64)
		if !ok || !validEpisodeNumber(episodeNumber) {
			return nil, fmt.Errorf("invalid episode number at index %d", i)
		}
		episodes[i] = episode
	}
	season["episodes"] = episodes
	if len(episodes) > 0 {
		pending.put(newSeasonResponse(key, number, body))
	}
	return season, nil
}

func validEpisodeNumber(number float64) bool {
	return number >= 0 && float64(int(number)) == number
}

// 所有构建任务退出后再检查时限，整批发布或丢弃，保留下载时间和淘汰顺序。
func (u *UpstreamTMDB) publishSeasons(ctx context.Context, pending *seasonCache) error {
	u.seasons.mu.Lock()
	defer u.seasons.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for e := pending.lru.Back(); e != nil; e = e.Prev() {
		u.seasons.putLocked(e.Value.(*seasonResponse))
	}
	return nil
}

// GetMappedSeasonEpisodes 仅供虚拟季组装使用。缓存缺集时向上游重新确认一次。
func (u *UpstreamTMDB) GetMappedSeasonEpisodes(ctx context.Context, id, number int, params url.Values, wanted map[int]struct{}) (map[int]model.Episode, error) {
	key := seasonURL(id, number, params)
	for attempt := 0; ; attempt++ {
		response, fetchErr := u.fetchShared(ctx, key, &number)
		if fetchErr != nil {
			return nil, fetchErr
		}
		episodes, err := response.season.decode(wanted)
		if err == nil {
			return episodes, nil
		}
		u.seasons.discard(response.season)
		if !response.fromCache || attempt > 0 {
			return nil, fmt.Errorf("tv %d season %d: %w", id, number, err)
		}
	}
}

// 仅在首次组装虚拟季时索引原始 JSON 片段。索引建成后即可释放完整响应。
func newSeasonResponse(key string, number int, body []byte) *seasonResponse {
	return &seasonResponse{
		key:     key,
		size:    len(body),
		expires: time.Now().Add(seasonTTL),
		index: sync.OnceValues(func() (map[int]json.RawMessage, error) {
			return indexSeasonEpisodes(body, number)
		}),
	}
}

func indexSeasonEpisodes(body []byte, expected int) (map[int]json.RawMessage, error) {
	var season struct {
		Number   *float64          `json:"season_number"`
		Episodes []json.RawMessage `json:"episodes"`
	}
	// 与构建路径一致，允许省略季号，显式 null 或错季均拒绝。
	defaultNumber := float64(expected)
	season.Number = &defaultNumber
	if err := net.UnmarshalExactJSON(body, &season); err != nil {
		return nil, err
	}
	if season.Number == nil || *season.Number != float64(expected) {
		return nil, fmt.Errorf("unexpected season number, expected %d", expected)
	}
	if season.Episodes == nil {
		return nil, fmt.Errorf("missing source episodes")
	}
	index := make(map[int]json.RawMessage, len(season.Episodes))
	for _, raw := range season.Episodes {
		var header struct {
			Number *float64 `json:"episode_number"`
		}
		if err := net.UnmarshalExactJSON(raw, &header); err != nil {
			return nil, err
		}
		if header.Number != nil && validEpisodeNumber(*header.Number) {
			// 接受 1.0 和 1e0 等整数写法，避免把 1.5 截断并覆盖第 1 集。
			index[int(*header.Number)] = raw
		}
	}
	return index, nil
}

func (r *seasonResponse) decode(wanted map[int]struct{}) (map[int]model.Episode, error) {
	index, err := r.index()
	if err != nil {
		return nil, err
	}
	episodes := make(map[int]model.Episode, len(wanted))
	for number := range wanted {
		raw, ok := index[number]
		if !ok {
			return nil, fmt.Errorf("missing mapped episode: episode=%d", number)
		}
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, err
		}
		var episode model.Episode
		if err := episode.Decode(data); err != nil {
			return nil, err
		}
		episodes[number] = episode
	}
	return episodes, nil
}
