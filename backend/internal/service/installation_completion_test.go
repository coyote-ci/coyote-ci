package service

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestInstallationCompletionRetriesAndLatches(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	reads := 0
	completedAt := time.Now()
	completion := NewInstallationCompletion(func(readCtx context.Context) (*time.Time, error) {
		if _, ok := readCtx.Deadline(); !ok {
			t.Fatal("installation read was unbounded")
		}
		reads++
		switch reads {
		case 1:
			return &completedAt, errors.New("unavailable")
		case 2:
			return nil, nil
		case 3:
			return &time.Time{}, nil
		default:
			return &completedAt, nil
		}
	})
	if completion.Confirmed() || completion.Check(ctx) {
		t.Fatal("completion was confirmed without a successful read")
	}
	if waitErr := completion.Wait(ctx, time.Millisecond); waitErr != nil {
		t.Fatal(waitErr)
	}
	if !completion.Check(ctx) || !completion.Confirmed() || reads != 4 {
		t.Fatalf("completion was not latched: %d reads", reads)
	}
}

func TestInstallationCompletionWaitCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	completedAt := time.Now()
	completion := NewInstallationCompletion(func(context.Context) (*time.Time, error) {
		cancel()
		return &completedAt, nil
	})
	if waitErr := completion.Wait(ctx, time.Hour); !errors.Is(waitErr, context.Canceled) || completion.Confirmed() {
		t.Fatalf("canceled read confirmed completion or failed to stop waiting: %v", waitErr)
	}
}

func TestInstallationCompletionWithoutReaderStaysClosed(t *testing.T) {
	completion := NewInstallationCompletion(nil)
	if completion.Check(t.Context()) {
		t.Fatal("an absent completion reader opened managed access")
	}
}
