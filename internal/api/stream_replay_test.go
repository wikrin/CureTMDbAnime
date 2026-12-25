package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"curetmdbanime/internal/logger"
	"github.com/gin-gonic/gin"
)

type replayRecorder struct {
	*httptest.ResponseRecorder
	batches []string
}

func (*replayRecorder) SetWriteDeadline(time.Time) error { return nil }

func (w *replayRecorder) FlushError() error {
	w.batches = append(w.batches, w.Body.String())
	w.Body.Reset()
	if len(w.batches) == 3 {
		return io.ErrClosedPipe // 最后一批写出后模拟断开，验证流能退出。
	}
	return nil
}

func TestLogStreamReplayFlushBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   int
		message string
	}{
		{"page", 2, "short"},
		{"bytes", 3, strings.Repeat("<", 3000)}, // JSON 转义后两条超过 32 KiB。
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupManagementLogger(t)
			for range 3 {
				logger.Info("%s", tc.message)
			}
			router := gin.New()
			RegisterManagementRoutes(router)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			path := fmt.Sprintf("/management/logs/stream?after=0&limit=%d", tc.limit)
			w := &replayRecorder{ResponseRecorder: httptest.NewRecorder()}
			router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", path, nil))
			if ctx.Err() != nil || logger.Status().StreamCount != 0 || len(w.batches) != 3 {
				t.Fatalf("stream failed to stop after three batches: flushes=%d, err=%v", len(w.batches), ctx.Err())
			}
			start, first, last := w.batches[0], w.batches[1], w.batches[2]
			if !strings.HasPrefix(start, "id: 0\nevent: cursor\n") || strings.Count(start, "event:") != 1 {
				t.Fatal("initial cursor was not sent immediately")
			}
			if strings.Count(first, "event: log\n") != 2 || strings.Contains(first, "event: cursor\n") != (tc.limit == 2) {
				t.Fatal("expected two log events and a cursor only at the page boundary")
			}
			if !strings.HasPrefix(last, "id: 3\nevent: log\n") || !strings.Contains(last, "id: 3\nevent: cursor\n") {
				t.Fatal("final log and page cursor were not flushed together")
			}
		})
	}
}

func TestLogStreamLargeSingleRecordPagesThenLive(t *testing.T) {
	dir := setupManagementLogger(t)
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	const count = 6000
	var data strings.Builder
	for id := 1; id <= count; id++ {
		fmt.Fprintf(&data, "2000-01-01T00:00:00Z [INFO] [id=%d] TMDB 番剧 record %d\n", id, id)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "curetmdb.log"), []byte(data.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := logger.Initialize(dir, 1, 2); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	RegisterManagementRoutes(router)
	server := httptest.NewServer(router)
	t.Cleanup(func() { logger.StopStreams(); server.Close() })
	reader := openTestSSE(t, server.URL+"/management/logs/stream?after=0&limit=1&keyword=tmdb", "")
	if event := nextSSE(t, reader); event.Name != "cursor" || event.ID != 0 {
		t.Fatal(event)
	}
	// 在历史读取期间追加，必须在全部补发记录之后只收到一次。
	logger.Info("TMDB live after replay boundary api_key=must-be-redacted")
	for id := uint64(1); id <= count+1; id++ {
		event := nextLog(t, reader)
		var entry logger.Entry
		if event.ID != id || json.Unmarshal([]byte(event.Data), &entry) != nil || entry.ID != id {
			t.Fatalf("replay/live gap or duplicate: got %+v, want ID %d", event, id)
		}
		if id == count+1 && (strings.Contains(entry.Message, "must-be-redacted") || !strings.Contains(entry.Message, "[REDACTED]")) {
			t.Fatalf("live message lost redaction: %+v", entry)
		}
	}
	_ = reader.body.Close()
}
