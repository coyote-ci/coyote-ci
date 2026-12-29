package service

import (
	"context"
	"sync/atomic"
	"time"
)

type InstallationCompletion struct {
	read      func(context.Context) (*time.Time, error)
	confirmed atomic.Bool
}

func NewInstallationCompletion(read func(context.Context) (*time.Time, error)) *InstallationCompletion {
	return &InstallationCompletion{read: read}
}

func (completion *InstallationCompletion) Confirmed() bool {
	return completion.confirmed.Load()
}

func (completion *InstallationCompletion) Check(ctx context.Context) bool {
	confirmed, _ := completion.Observe(ctx)
	return confirmed
}

func (completion *InstallationCompletion) Observe(ctx context.Context) (bool, error) {
	if completion.Confirmed() {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if completion.read == nil {
		return false, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	completedAt, err := completion.read(readCtx)
	if err != nil {
		return completion.Confirmed(), err
	}
	if err = readCtx.Err(); err != nil {
		return completion.Confirmed(), err
	}
	if completedAt != nil && !completedAt.IsZero() {
		completion.confirmed.Store(true)
	}
	return completion.Confirmed(), nil
}

func (completion *InstallationCompletion) Wait(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil && !completion.Check(ctx) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return ctx.Err()
}
