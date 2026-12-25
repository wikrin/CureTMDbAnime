package references

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"

	"curetmdbanime/internal/net"
)

func newRulesClient(t *testing.T, handler http.HandlerFunc) *CureTMDb {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &CureTMDb{
		sourceURL:     server.URL,
		localFilePath: filepath.Join(t.TempDir(), "curetmdb.json"),
		apiClient:     net.NewAPIClient(net.ClientOptions{}),
		cache:         cache.New(cureTMDbCacheTTL, 0),
	}
}

func TestCureTMDbSharesRuleDownloadAcrossShows(t *testing.T) {
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background_first=%t", background), func(t *testing.T) {
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			client := newRulesClient(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
					fmt.Fprint(w, `{"1":{"name":"shared"}}`)
				case <-r.Context().Done():
					t.Error("request cancellation interrupted shared download")
				}
			})
			waitForStart := func() {
				t.Helper()
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("rule download did not start")
				}
			}
			var wg sync.WaitGroup
			if background {
				wg.Add(1)
				go func() {
					defer wg.Done()
					client.updateLocalDataFromURL()
				}()
				waitForStart()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := make(chan error, 1)
			go func() {
				_, err := client.GetSeasonInfo(ctx, 1)
				first <- err
			}()
			waitForStart()
			for id := 1; id <= 8; id++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					entry, err := client.GetSeasonInfo(t.Context(), id)
					if err != nil || id == 1 && entry["name"] != "shared" || id > 1 && len(entry) != 0 {
						t.Errorf("show %d got %v, %v", id, entry, err)
					}
				}()
			}
			cancel()
			select {
			case err := <-first:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("canceled caller still waiting for download")
			}
			unblock()
			wg.Wait()
			require.Eventually(t, func() bool {
				_, err := os.Stat(client.localFilePath)
				return err == nil
			}, time.Second, time.Millisecond)
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestCureTMDbRefreshPreservesValidRules(t *testing.T) {
	var calls atomic.Int32
	client := newRulesClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			fmt.Fprint(w, `{"1":`)
		case 3:
			fmt.Fprint(w, "null")
		case 4:
			fmt.Fprint(w, `{"message":"temporary error"}`)
		case 5:
			fmt.Fprint(w, `{"1":{"name":"partial"},"2":{"seasons":false}}`)
		case 6:
			fmt.Fprint(w, `{"1":{"seasons":[null]}}`)
		case 7:
			fmt.Fprint(w, `{"1":{"seasons":[{"include":[null]}]}}`)
		case 8:
			fmt.Fprint(w, `{"1":{"seasons":[{"include":[{"order":1,"episode_number":1}]}]}}`)
		case 9:
			fmt.Fprint(w, `{"1":{"seasons":[{"include":[{"order":1,"type":"movie"}]}]}}`)
		case 10:
			fmt.Fprint(w, `{"1":{"name":"partial"},"2":{"seasons":[{"include":[{"order":1,"type":"special","season_number":0,"episode_number":1}]}]}}`)
		default:
			fmt.Fprint(w, `{"1":{"name":"new","seasons":[{"season_number":1,"episode_count":2,
				"include":[{"order":1,"tmdbid":22},{"order":2,"season_number":0,"episode_number":1}]}]}}`)
		}
	})
	require.NoError(t, os.WriteFile(client.localFilePath, []byte(`{"1":{"name":"old"}}`), 0600))
	require.NoError(t, os.Chmod(client.localFilePath, 0640))
	before, err := os.Stat(client.localFilePath)
	require.NoError(t, err)
	check := func(name string) {
		t.Helper()
		entry, err := client.GetSeasonInfo(t.Context(), 1)
		require.NoError(t, err)
		require.Equal(t, name, entry["name"])
		rules, err := readRules(client.localFilePath)
		require.NoError(t, err)
		require.Equal(t, entry, rules["1"])
	}
	check("old")
	require.Zero(t, calls.Load())
	for range 10 {
		client.updateLocalDataFromURL()
		check("old")
	}
	client.updateLocalDataFromURL()
	check("new")
	after, err := os.Stat(client.localFilePath)
	require.NoError(t, err)
	require.False(t, os.SameFile(before, after), "must replace the file atomically")
	require.Equal(t, before.Mode().Perm(), after.Mode().Perm())
}

func TestWriteRulesRespectsUmaskOnFirstDownload(t *testing.T) {
	dir := t.TempDir()
	// 用同一目录下的普通文件获取当前进程掩码作用后的权限。
	baseline := filepath.Join(dir, "baseline")
	require.NoError(t, os.WriteFile(baseline, nil, 0644))
	want, err := os.Stat(baseline)
	require.NoError(t, err)
	path := filepath.Join(dir, "curetmdb.json")
	require.NoError(t, writeRules(path, []byte(`{}`)))
	got, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, want.Mode().Perm(), got.Mode().Perm())
}

func TestCureTMDbOfflineMissingAndInvalidFile(t *testing.T) {
	client := &CureTMDb{localFilePath: filepath.Join(t.TempDir(), "curetmdb.json"), cache: cache.New(cureTMDbCacheTTL, 0)}
	entry, err := client.GetSeasonInfo(t.Context(), 1)
	require.NoError(t, err)
	require.Empty(t, entry)
	require.NoError(t, os.WriteFile(client.localFilePath, []byte(`{"1":`), 0600))
	_, err = client.GetSeasonInfo(t.Context(), 1)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(client.localFilePath, []byte(`{"1":{"name":"fixed"}}`), 0600))
	entry, err = client.GetSeasonInfo(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, "fixed", entry["name"])
}

func TestCureTMDbLoadsValidShowsFromMixedLocalRules(t *testing.T) {
	for _, offline := range []bool{true, false} {
		t.Run(fmt.Sprintf("offline=%t", offline), func(t *testing.T) {
			client := newRulesClient(t, func(w http.ResponseWriter, r *http.Request) {
				t.Error("a broken entry for another show triggered a download")
				w.WriteHeader(http.StatusServiceUnavailable)
			})
			if offline {
				client.sourceURL = ""
			}
			local := []byte(`{"1":{"seasons":[null]},"2":{"name":"local","seasons":[{"season_number":1,"episode_count":12}]},"3":null}`)
			require.NoError(t, os.WriteFile(client.localFilePath, local, 0600))
			_, err := client.GetSeasonInfo(t.Context(), 3)
			require.Error(t, err)
			entry, err := client.GetSeasonInfo(t.Context(), 2)
			require.NoError(t, err)
			require.Equal(t, "local", entry["name"])
		})
	}
}

func TestCureTMDbRetriesFailedColdLoad(t *testing.T) {
	var calls atomic.Int32
	client := newRulesClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			fmt.Fprint(w, "[]")
			return
		}
		fmt.Fprint(w, `{"1":{"name":"recovered"}}`)
	})
	_, err := client.GetSeasonInfo(t.Context(), 1)
	require.Error(t, err)
	require.NoFileExists(t, client.localFilePath)
	// 用目录阻止文件替换，仍能从内存中读取已校验的响应。
	require.NoError(t, os.Mkdir(client.localFilePath, 0700))
	for range 2 {
		entry, err := client.GetSeasonInfo(t.Context(), 1)
		require.NoError(t, err)
		require.Equal(t, "recovered", entry["name"])
	}
	require.EqualValues(t, 2, calls.Load())
	files, err := os.ReadDir(filepath.Dir(client.localFilePath))
	require.NoError(t, err)
	require.Len(t, files, 1, "temporary rule files must be cleaned up")
}
