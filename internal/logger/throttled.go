package logger

import (
	"fmt"
	"sync"
	"time"
)

type warningWindow struct {
	last       time.Time
	suppressed int
}

var warningMu sync.Mutex
var warningWindows = make(map[string]warningWindow)

// WarnThrottled 按固定来源和原因合并警告；下一次输出时附带此前合并次数。
// key 必须来自有限的调用位置或来源，不能包含剧集 ID 等无界值。
func WarnThrottled(key string, interval time.Duration, message string, args ...any) {
	warningMu.Lock()
	window := warningWindows[key]
	now := time.Now()
	if !window.last.IsZero() && now.Sub(window.last) < interval {
		window.suppressed++
		warningWindows[key] = window
		warningMu.Unlock()
		return
	}
	suppressed := window.suppressed
	warningWindows[key] = warningWindow{last: now}
	warningMu.Unlock()
	if suppressed > 0 {
		message = fmt.Sprintf(message, args...) + fmt.Sprintf(", 此前合并次数=%d", suppressed)
		args = nil
	}
	Warn(message, args...)
}
