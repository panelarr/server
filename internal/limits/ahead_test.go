// SPDX-License-Identifier: GPL-3.0-or-later

package limits_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/panelarr/server/internal/limits"
)

// TooLate counts those before a request: who waits for the rate and the ones
// the caller names.
func TestTooLate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r := limits.NewRegistry()
	r.Set("a", limits.Limit{Concurrency: 1, Every: 12 * time.Second, Burst: 1})
	key := r.For("a")
	if err := key.Wait(ctx, limits.Background); err != nil {
		t.Fatal(err)
	}
	// The next may go in 12 seconds, the one after it in 24, a third in 36.
	if key.TooLate(ctx, 0) || key.TooLate(ctx, 1) || !key.TooLate(ctx, 2) {
		t.Fatal("wrong with nobody in line")
	}
	waiting, stop := context.WithCancel(ctx)
	done := make(chan error)
	go func() { done <- key.Wait(waiting, limits.Person) }()
	for !key.TooLate(ctx, 1) {
		time.Sleep(time.Millisecond)
		if ctx.Err() != nil {
			t.Fatal("who waits for the rate doesn't count")
		}
	}
	stop()
	<-done
	if key.TooLate(context.Background(), 100) {
		t.Error("too late without a deadline")
	}
	r.Set("b", limits.Limit{Concurrency: 1})
	if r.For("b").TooLate(ctx, 100) {
		t.Error("too late without a rate")
	}
}

// AcquireIf joins the line only when its caller agrees to how long it is.
func TestAcquireIf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := limits.NewRegistry()
	r.Set("a", limits.Limit{Concurrency: 1})
	key := r.For("a")
	short := func(waiting int) bool { return waiting < 1 }
	if err := key.AcquireIf(ctx, limits.Background, short); err != nil {
		t.Fatal(err)
	}
	got := make(chan error)
	go func() { got <- key.AcquireIf(ctx, limits.Background, short) }()
	for key.Waiting() == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := key.AcquireIf(ctx, limits.Background, short); !errors.Is(err, limits.ErrTooLate) || key.Waiting() != 1 {
		t.Fatalf("a second in line: %v, %d waiting", err, key.Waiting())
	}
	key.Release()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	key.Release()
}
