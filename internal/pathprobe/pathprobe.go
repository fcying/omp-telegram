// Package pathprobe bounds filesystem probes that may outlive their callers.
package pathprobe

import (
	"context"
	"time"
)

// Capacity is shared by native verification and reference settlement.
const Capacity = 4

// SettlementTimeout bounds the entire probe phase after confirmed deletion.
const SettlementTimeout = 2 * time.Second

var slots = make(chan struct{}, Capacity)

func acquire(ctx context.Context) error {
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-slots
		return err
	}
	return nil
}

// Start launches a probe only after acquiring a process-wide slot. A started
// probe owns its slot until it actually returns, even if the caller stops waiting.
// A successful Start transfers ownership of any resources captured by probe.
func Start[T any](ctx context.Context, probe func() T) (<-chan T, error) {
	if err := acquire(ctx); err != nil {
		return nil, err
	}
	result := make(chan T, 1)
	go func() {
		defer func() { <-slots }()
		result <- probe()
	}()
	return result, nil
}

// Await never accepts a result after cancellation, even when both select arms
// are ready. The probe only publishes to its own buffered result channel.
func Await[T any](ctx context.Context, result <-chan T) (T, error) {
	var zero T
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case value := <-result:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return value, nil
	}
}

// Run starts a probe and awaits its result with the same context.
func Run[T any](ctx context.Context, probe func() T) (T, error) {
	result, err := Start(ctx, probe)
	if err != nil {
		var zero T
		return zero, err
	}
	return Await(ctx, result)
}

// RunOwned transfers the probe's result to the caller only if it is accepted
// before cancellation. Otherwise the worker discards it before freeing its slot.
func RunOwned[T any](ctx context.Context, probe func() T, discard func(T)) (T, error) {
	var zero T
	if err := acquire(ctx); err != nil {
		return zero, err
	}
	result := make(chan T)
	accepted := make(chan bool, 1)
	go func() {
		defer func() { <-slots }()
		value := probe()
		select {
		case result <- value:
			if <-accepted {
				return
			}
		case <-ctx.Done():
		}
		discard(value)
	}()
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case value := <-result:
		err := ctx.Err()
		// A ready result can race cancellation. Always tell the worker
		// whether ownership actually transferred, without waiting on cleanup.
		accepted <- err == nil
		if err != nil {
			return zero, err
		}
		return value, nil
	}
}
