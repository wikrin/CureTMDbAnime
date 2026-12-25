package processor

import (
	"container/list"
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"curetmdbanime/internal/model"
)

const (
	seasonTTL          = 30 * time.Second
	seasonCacheEntries = 128
	seasonCacheBytes   = 16 << 20
)

// 原始字节只读。构建时的去重、重映射和调用方的字段修改均发生在独立副本上。
type seasonResponse struct {
	key     string
	body    []byte
	expires time.Time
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
	c.bytes -= len(r.body)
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
	if len(r.body) > seasonCacheBytes || !time.Now().Before(r.expires) {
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
	c.bytes += len(r.body)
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
	episodes := getEpisodesAsMapSlice(season["episodes"])
	if episodes == nil {
		return nil, fmt.Errorf("missing episode data")
	}
	season["episodes"] = episodes
	if len(episodes) > 0 {
		pending.put(&seasonResponse{key, body, time.Now().Add(seasonTTL)})
	}
	return season, nil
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := seasonURL(id, number, params)
	if cached := u.seasons.get(key); cached != nil {
		episodes, err := decodeSeasonEpisodes(cached.body, wanted)
		if err == nil {
			return episodes, nil
		}
		u.seasons.discard(cached)
	}
	body, fetchErr := u.fetchShared(ctx, key)
	if fetchErr != nil {
		return nil, fetchErr
	}
	episodes, err := decodeSeasonEpisodes(body, wanted)
	if err != nil {
		return nil, fmt.Errorf("tv %d season %d: %w", id, number, err)
	}
	u.seasons.put(&seasonResponse{key, body, time.Now().Add(seasonTTL)})
	return episodes, nil
}

func decodeSeasonEpisodes(body []byte, wanted map[int]struct{}) (map[int]model.Episode, error) {
	data, err := decodeTMDB(body, nil)
	if err != nil {
		return nil, err
	}
	if data["episodes"] == nil {
		return nil, fmt.Errorf("missing source episodes")
	}
	var season model.Season
	if err := season.Decode(data); err != nil {
		return nil, err
	}
	episodes := make(map[int]model.Episode, len(wanted))
	for _, episode := range season.Episodes {
		if _, ok := wanted[episode.EpisodeNumber]; ok {
			episodes[episode.EpisodeNumber] = episode
		}
	}
	for number := range wanted {
		if _, ok := episodes[number]; !ok {
			return nil, fmt.Errorf("missing mapped episode: episode=%d", number)
		}
	}
	return episodes, nil
}
