package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"curetmdbanime/internal/logger"
)

// MetadataSource 标识上游来源，不依赖其配置的主机名。
type MetadataSource string

const (
	TMDBMetadataConcurrency                   = 4
	BangumiMetadataConcurrency                = 2
	MetadataSourceTMDB         MetadataSource = "tmdb"
	MetadataSourceTVDB         MetadataSource = "tvdb"
	MetadataSourceBangumi      MetadataSource = "bangumi"
)

var (
	ErrMetadataBusy    = errors.New("metadata source busy")
	ErrMetadataTimeout = errors.New("metadata budget timed out")
)

// IsMetadataBusy 判断本地配额准入是否失败，包括排队等待超时。
func IsMetadataBusy(err error) bool {
	return errors.Is(err, ErrMetadataBusy) || errors.Is(err, ErrMetadataTimeout)
}

type metadataBudgetKey struct{}

// WithMetadataBudget 将额外元数据请求纳入进程共享的配额限制。
// 调用方负责取消和构建总超时，通常为 30 秒。
func WithMetadataBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataBudgetKey{}, true)
}

// HasMetadataBudget 区分需要独立配额和超时的构建请求与普通请求。
func HasMetadataBudget(ctx context.Context) bool {
	enabled, _ := ctx.Value(metadataBudgetKey{}).(bool)
	return enabled
}

type seasonBatchKey struct{}

// WithSeasonBatch 让同一部剧的原始季抓取共用一个排队位置。
// 每次获得执行位就允许下一季排队，已获准的 HTTP 请求仍可并发。
func WithSeasonBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, seasonBatchKey{}, make(chan struct{}, 1))
}

type supplementBudgetKey struct{}

// WithSupplementBudget 限制可选补充查询的总耗时和跨来源的 HTTP 请求数。
// 子查询共用同一份预算，包括登录、翻页和重定向。
func WithSupplementBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Value(supplementBudgetKey{}) == nil {
		ctx = context.WithValue(ctx, supplementBudgetKey{}, make(chan struct{}, 2))
	}
	return context.WithTimeout(ctx, 3*time.Second)
}

// SupplementExhausted 判断补充查询是否已取消、超时或用尽请求次数。
func SupplementExhausted(ctx context.Context) bool {
	budget, _ := ctx.Value(supplementBudgetKey{}).(chan struct{})
	return ctx.Err() != nil || budget != nil && len(budget) == cap(budget)
}

var metadataSources = map[MetadataSource]*metadataGate{
	MetadataSourceTMDB:    newMetadataGate(TMDBMetadataConcurrency),
	MetadataSourceTVDB:    newMetadataGate(2),
	MetadataSourceBangumi: newMetadataGate(BangumiMetadataConcurrency),
}

type metadataGate struct {
	mu            sync.Mutex
	limit, active int
	queue         []uint64
	nextTicket    uint64
	changed       chan struct{}
	cooldown      time.Time
	maxWait       time.Duration
}

func newMetadataGate(limit int) *metadataGate {
	return &metadataGate{limit: limit, changed: make(chan struct{}), maxWait: 2 * time.Second}
}

func metadataContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrMetadataTimeout, err)
	}
	return err
}

func (g *metadataGate) checkAdmission(ctx context.Context, waitUntil time.Time) error {
	if err := ctx.Err(); err != nil {
		return metadataContextError(err)
	}
	now := time.Now()
	if !now.Before(waitUntil) {
		return ErrMetadataTimeout
	}
	if now.Before(g.cooldown) {
		return fmt.Errorf("%w: 冷却期内", ErrMetadataBusy)
	}
	return nil
}

func (g *metadataGate) acquire(ctx context.Context) (func(), error) {
	// 批次内等待与来源队列共用同一截止时间。
	waitUntil := time.Now().Add(g.maxWait)
	var timeout <-chan time.Time
	if batch, ok := ctx.Value(seasonBatchKey{}).(chan struct{}); ok {
		timeout = time.After(g.maxWait)
		select {
		case batch <- struct{}{}:
			defer func() { <-batch }()
		case <-ctx.Done():
			return nil, metadataContextError(ctx.Err())
		case <-timeout:
			return nil, ErrMetadataTimeout
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkAdmission(ctx, waitUntil); err != nil {
		return nil, err
	}
	if g.active < g.limit && len(g.queue) == 0 {
		g.active++
		return g.release, nil
	}
	// 执行位释放后，队首可能尚未重新持锁。按执行和等待的总容量判断，避免误拒新请求。
	if g.active+len(g.queue) >= 2*g.limit {
		return nil, fmt.Errorf("%w: 等待队列已满", ErrMetadataBusy)
	}
	// FIFO 保证已排队的其他剧集先于同一剧集的下一季获得空位。
	ticket := g.nextTicket
	g.nextTicket++
	g.queue = append(g.queue, ticket)
	defer func() {
		i := slices.Index(g.queue, ticket)
		g.queue = slices.Delete(g.queue, i, i+1)
		if i == 0 && g.active < g.limit {
			g.notify()
		}
	}()
	if timeout == nil {
		timeout = time.After(time.Until(waitUntil))
	}
	for {
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-timeout:
		case <-changed:
		}
		g.mu.Lock()
		if err := g.checkAdmission(ctx, waitUntil); err != nil {
			return nil, err
		}
		if g.active < g.limit && g.queue[0] == ticket {
			g.active++
			return g.release, nil
		}
	}
}

func (g *metadataGate) notify() {
	if len(g.queue) == 0 {
		return
	}
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *metadataGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active--
	g.notify()
}

func retryAfterDuration(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	var duration time.Duration
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		if seconds >= 30 {
			return 30 * time.Second
		}
		duration = time.Duration(seconds) * time.Second
	} else if date, err := http.ParseTime(value); err == nil {
		duration = date.Sub(now)
	}
	if duration < 0 {
		return 0
	}
	if duration > 30*time.Second {
		return 30 * time.Second
	}
	return duration
}

func (g *metadataGate) observe(resp *http.Response) {
	if resp.StatusCode != http.StatusTooManyRequests {
		return
	}
	now := time.Now()
	duration := retryAfterDuration(resp.Header.Get("Retry-After"), now)
	if duration <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	until := now.Add(duration)
	if until.After(g.cooldown) {
		g.cooldown = until
		g.notify()
	}
}

type metadataTransport struct {
	base   http.RoundTripper
	source MetadataSource
}

func (t *metadataTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	budget, _ := ctx.Value(supplementBudgetKey{}).(chan struct{})
	if budget != nil {
		select {
		case budget <- struct{}{}:
		default:
			if req.Body != nil {
				req.Body.Close()
			}
			return nil, fmt.Errorf("%w: 补充查询请求次数已用尽", ErrMetadataBusy)
		}
	}
	gate := metadataSources[t.source]
	if gate == nil || budget == nil && !HasMetadataBudget(ctx) {
		return t.base.RoundTrip(req)
	}
	started := time.Now()
	release, err := gate.acquire(ctx)
	if err != nil {
		if budget != nil {
			<-budget // 未通过共享配额准入，没有发起 HTTP 请求。
		}
		if req.Body != nil {
			req.Body.Close()
		}
		if req.Context().Err() == nil {
			reason := "冷却期内"
			if errors.Is(err, ErrMetadataTimeout) {
				reason = "排队超时"
			} else if strings.Contains(err.Error(), "等待队列已满") {
				reason = "等待队列已满"
			}
			logger.WarnThrottled("元数据准入:"+string(t.source)+":"+reason, 30*time.Second, "元数据配额繁忙，停止本次增强: 来源=%s, 原因=%s, 等待上限=%s", t.source, reason, gate.maxWait)
		}
		return nil, fmt.Errorf("%s: %w", t.source, err)
	}
	if waited := time.Since(started); waited >= time.Millisecond {
		logger.Debug("元数据配额等待结束: 来源=%s, 等待时长=%s", t.source, waited.Round(time.Millisecond))
	}
	var once sync.Once
	done := func() { once.Do(release) }
	stop := context.AfterFunc(req.Context(), done)
	finish := func() { stop(); done() }
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		finish()
		return resp, metadataContextError(err)
	}
	gate.observe(resp)
	if resp.StatusCode == http.StatusTooManyRequests {
		if duration := retryAfterDuration(resp.Header.Get("Retry-After"), time.Now()); duration > 0 {
			logger.WarnThrottled("元数据冷却:"+string(t.source), 30*time.Second, "上游请求受限，进入元数据冷却期: 来源=%s, 状态码=429, 冷却时长=%s", t.source, duration.Round(time.Millisecond))
		}
	}
	if resp.Body == nil {
		finish()
	} else {
		resp.Body = &metadataBody{ReadCloser: resp.Body, finish: finish, ctx: req.Context()}
	}
	return resp, nil
}

type metadataBody struct {
	io.ReadCloser
	ctx    context.Context
	finish func()
}

func (b *metadataBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.finish()
		if contextErr := b.ctx.Err(); contextErr != nil {
			return n, metadataContextError(contextErr)
		}
	}
	return n, err
}
func (b *metadataBody) Close() error {
	defer b.finish()
	return b.ReadCloser.Close()
}
