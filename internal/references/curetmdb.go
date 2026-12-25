package references

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/patrickmn/go-cache"
	"golang.org/x/sync/singleflight"

	"curetmdbanime/internal/config"
	"curetmdbanime/internal/logger"
	"curetmdbanime/internal/model"
	"curetmdbanime/internal/net"
)

// CureTMDb 缓存键和过期时间
const (
	cureTMDbCacheKey = "curetmdb_data"
	cureTMDbCacheTTL = 2 * time.Hour
)

type CureTMDb struct {
	sourceURL     string
	localFilePath string
	apiClient     *net.APIClient
	cache         *cache.Cache
	loads         singleflight.Group
}

// 创建一个新的 CureTMDb 实例
func NewCureTMDb() *CureTMDb {
	source := config.AppSettings.CureSource
	// 使用配置的数据目录和文件名
	localPath := filepath.Join(config.AppSettings.DataDir, "curetmdb.json")
	var sourceURL string
	// 检查配置的源 URL
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		sourceURL = source
	}

	c := &CureTMDb{
		sourceURL:     sourceURL,
		localFilePath: localPath,
		apiClient:     net.NewAPIClient(net.ClientOptions{UseProxy: true}),
		cache:         cache.New(cureTMDbCacheTTL, 10*time.Minute),
	}

	// 如果配置了本地文件路径，则启动后台任务定期从 URL 下载数据并更新本地文件
	if c.sourceURL != "" && c.localFilePath != "" {
		go c.startPeriodicUpdate()
	}

	return c
}

// 根据给定的 TMDB ID 获取季度信息
func (c *CureTMDb) GetSeasonInfo(ctx context.Context, tmdbID int) (map[string]any, error) {
	// 优先从缓存加载 CureTMDb 数据
	data, err := c.loadData(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetSeasonInfo: 加载 CureTMDb 数据失败: %w", err)
	}
	value, found := data[strconv.Itoa(tmdbID)]
	if !found {
		return map[string]any{}, nil
	}
	entry, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("CureTMDb 规则 %d 不是对象", tmdbID)
	}
	return entry, nil
}

// 同一份规则由所有剧集共享。调用方取消时仅停止自己的等待。
func (c *CureTMDb) loadData(ctx context.Context) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if data, ok := c.cache.Get(cureTMDbCacheKey); ok {
		return data.(map[string]any), nil
	}
	loaded := c.loads.DoChan("load", c.loadRules)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-loaded:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(map[string]any), nil
	}
}

func (c *CureTMDb) loadRules() (any, error) {
	if data, ok := c.cache.Get(cureTMDbCacheKey); ok {
		return data, nil
	}
	if c.localFilePath != "" {
		data, err := readRules(c.localFilePath)
		if err == nil {
			// 读取文件期间定时刷新可能已发布更新的规则。
			if c.cache.Add(cureTMDbCacheKey, data, cache.DefaultExpiration) != nil {
				if current, ok := c.cache.Get(cureTMDbCacheKey); ok {
					return current, nil
				}
			}
			return data, nil
		}
		if !os.IsNotExist(err) {
			// 离线读取失败时无法确认无需修正，保留已有分季快照供重试。
			if c.sourceURL == "" {
				return nil, fmt.Errorf("读取本地 CureTMDb 规则失败: %w", err)
			}
			logger.Warn("读取本地 CureTMDb 规则失败: %v", err)
		}
	}
	if c.sourceURL == "" {
		return map[string]any{}, nil
	}
	return c.download(false)
}

func readRules(path string) (map[string]any, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return decodeRules(body, false)
}

func validateRule(value any) error {
	fields, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("规则不是对象")
	}
	var entry model.SeriesEntry
	return entry.Decode(fields)
}

func decodeRules(body []byte, requireAll bool) (map[string]any, error) {
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("解码 CureTMDb 规则失败: %w", err)
	}
	if data != nil && len(data) == 0 {
		return data, nil
	}
	// 新下载的规则必须全部有效才能替换快照。已有文件只需确认存在可用规则，
	// 分季时再按剧解析，单条错误只影响对应的剧集。
	hasRules := false
	for key, value := range data {
		if _, err := strconv.Atoi(key); err != nil {
			continue
		}
		if err := validateRule(value); err != nil {
			if requireAll {
				return nil, fmt.Errorf("解码 CureTMDb 规则 %s 失败: %w", key, err)
			}
			continue
		}
		hasRules = true
		if !requireAll {
			break
		}
	}
	if !hasRules {
		return nil, fmt.Errorf("CureTMDb 响应缺少有效规则")
	}
	return data, nil
}

// 下载独立于首个请求，使用共享 HTTP 客户端的超时。定时刷新跳过缓存检查。
func (c *CureTMDb) download(force bool) (any, error) {
	data, err, _ := c.loads.Do("download", func() (any, error) {
		if !force {
			if current, ok := c.cache.Get(cureTMDbCacheKey); ok {
				return current, nil
			}
		}
		body, err := c.apiClient.DoRequest(context.Background(), http.MethodGet, c.sourceURL, "", nil, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("下载 CureTMDb 规则失败: %w", err)
		}
		rules, err := decodeRules(body, true)
		if err != nil {
			return nil, err
		}
		c.cache.SetDefault(cureTMDbCacheKey, rules)
		if c.localFilePath != "" {
			if err := writeRules(c.localFilePath, body); err != nil {
				// 写入失败时仍可用最新规则，直到下次成功刷新。
				c.cache.Set(cureTMDbCacheKey, rules, cache.NoExpiration)
				logger.Warn("保存 CureTMDb 规则失败，继续使用内存缓存: %v", err)
			}
		}
		return rules, nil
	})
	return data, err
}

func writeRules(path string, body []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	// 首次下载沿用 0644 和进程 umask，替换已有文件时保留原权限。
	mode := os.FileMode(0644)
	info, err := os.Stat(path)
	if err == nil {
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	temp := filepath.Join(dir, ".curetmdb-"+rand.Text())
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	_, err = f.Write(body)
	if err == nil && info != nil {
		err = f.Chmod(mode)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp, path)
}

func (c *CureTMDb) startPeriodicUpdate() {
	if _, err := os.Stat(c.localFilePath); os.IsNotExist(err) {
		if _, err := c.loadData(context.Background()); err != nil {
			logger.Error("首次加载 CureTMDb 规则失败: %v", err)
		}
	} else if err != nil {
		logger.Error("检查本地文件 %s 状态失败: %v", c.localFilePath, err)
	}

	ticker := time.NewTicker(cureTMDbCacheTTL)
	defer ticker.Stop()
	for range ticker.C {
		c.updateLocalDataFromURL()
	}
}

func (c *CureTMDb) updateLocalDataFromURL() {
	if c.sourceURL == "" {
		return
	}
	if _, err := c.download(true); err != nil {
		logger.Error("刷新 CureTMDb 规则失败: %v", err)
	}
}
