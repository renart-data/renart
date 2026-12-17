package service

import (
	"context"
	"sync/atomic"
)

type targetWriteStartCallbackContextKey struct{}

func withTargetWriteStartCallback(ctx context.Context, callback func(string) error) context.Context {
	if callback == nil {
		return ctx
	}
	return context.WithValue(ctx, targetWriteStartCallbackContextKey{}, callback)
}

// trackTargetWriteStart wraps the write-start callback so a caller can learn
// whether an operator reached its write. The flag is set before the original
// callback runs, so a failing claim still counts as "may have written".
func trackTargetWriteStart(ctx context.Context) (context.Context, func() bool) {
	var started atomic.Bool
	parent, _ := ctx.Value(targetWriteStartCallbackContextKey{}).(func(string) error)
	tracked := func(assetName string) error {
		started.Store(true)
		if parent == nil {
			return nil
		}
		return parent(assetName)
	}
	return context.WithValue(ctx, targetWriteStartCallbackContextKey{}, tracked), started.Load
}

func reportTargetWriteStarting(ctx context.Context, assetName string) error {
	if ctx == nil {
		return nil
	}
	callback, _ := ctx.Value(targetWriteStartCallbackContextKey{}).(func(string) error)
	if callback == nil {
		return nil
	}
	return callback(assetName)
}
