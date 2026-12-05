package logger

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWarnThrottledCombinesConcurrentWarningsBySourceAndReason(t *testing.T) {
	require.NoError(t, Initialize(t.TempDir(), 1, 1))
	t.Cleanup(func() { require.NoError(t, Close()) })
	const key = "测试:tvdb:队列满"
	warningMu.Lock()
	warningWindows = make(map[string]warningWindow)
	warningMu.Unlock()
	t.Cleanup(func() { warningMu.Lock(); warningWindows = make(map[string]warningWindow); warningMu.Unlock() })
	WarnThrottled(key, 30*time.Second, "元数据繁忙: 来源=%s", "tvdb")
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); WarnThrottled(key, 30*time.Second, "元数据繁忙: 来源=%s", "tvdb") }()
	}
	wg.Wait()
	WarnThrottled("测试:tmdb:队列满", 30*time.Second, "元数据繁忙: 来源=%s", "tmdb")
	warningMu.Lock()
	window := warningWindows[key]
	window.last = time.Now().Add(-31 * time.Second)
	warningWindows[key] = window
	warningMu.Unlock()
	WarnThrottled(key, 30*time.Second, "元数据繁忙: 来源=%s", "tvdb")
	logs, err := Query(context.Background(), QueryOptions{Limit: 100, Filter: Filter{Keyword: "元数据繁忙:"}})
	require.NoError(t, err)
	require.Len(t, logs.Items, 3)
	var summary bool
	for _, entry := range logs.Items {
		require.Equal(t, "warn", entry.Level)
		if entry.Message == "元数据繁忙: 来源=tvdb, 此前合并次数=100" {
			summary = true
		}
	}
	require.True(t, summary, "下一个时间窗口应报告此前合并的警告次数")
}
