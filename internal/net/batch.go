package net

import (
	"context"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
)

// FetchBatch 限制一批必要请求的并发，按下标返回结果，任一请求失败则取消整批。
func FetchBatch[T any](ctx context.Context, count, limit int, fetch func(context.Context, int) (T, error)) ([]T, error) {
	results := make([]T, count)
	var next atomic.Int64
	worker := func(ctx context.Context) error {
		for ctx.Err() == nil {
			i := int(next.Add(1)) - 1
			if i >= count {
				return nil
			}
			value, err := fetch(ctx, i)
			if err != nil {
				return err
			}
			results[i] = value
		}
		return ctx.Err()
	}
	if count <= 1 || limit <= 1 {
		if err := worker(ctx); err != nil {
			return nil, err
		}
		return results, nil
	}
	group, workerCtx := errgroup.WithContext(ctx)
	for range min(count, limit) {
		group.Go(func() error { return worker(workerCtx) })
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return results, nil
}
