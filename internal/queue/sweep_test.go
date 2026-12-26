// SPDX-License-Identifier: GPL-3.0-or-later

package queue

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"
)

// After a failed database or a stand-still, expired tasks are taken back only
// once other servers had time to renew their leases.
func TestSweeperWaitsAfterAnOutage(t *testing.T) {
	t.Parallel()
	start := time.Now()
	s := sweeper{every: time.Second, next: start}
	var down bool
	var taken []int
	at := 0
	ping := func(context.Context) error {
		if down {
			return errors.New("down")
		}
		return nil
	}
	take := func(ctx context.Context) error {
		if err := ping(ctx); err != nil {
			return err
		}
		taken = append(taken, at)
		return nil
	}
	for at = 0; at <= 30; at++ {
		down = at >= 3 && at < 8
		if at > 14 && at < 25 {
			continue // the machine sleeps
		}
		s.run(context.Background(), start.Add(time.Duration(at)*time.Second), ping, take, slog.New(slog.DiscardHandler))
	}
	// Down from 3 to 7: back at 8, taking from 10. Asleep until 25: from 27.
	want := []int{0, 1, 2, 10, 11, 12, 13, 14, 27, 28, 29, 30}
	if !slices.Equal(taken, want) {
		t.Fatalf("took back at %v, want %v", taken, want)
	}
}
