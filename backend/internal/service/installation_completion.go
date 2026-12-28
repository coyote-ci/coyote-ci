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
	if completion.Confirmed() {
		return true
	}
	if ctx.Err() != nil || completion.read == nil {
		return false
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	completedAt, err := completion.read(readCtx)
	if err == nil && readCtx.Err() == nil && completedAt != nil && !completedAt.IsZero() {
		completion.confirmed.Store(true)
	}
	return completion.Confirmed()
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
