// SPDX-License-Identifier: GPL-3.0-or-later

package meta

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
)

// Only calls a person waits for are limited; background work keeps what its
// own context says.
func TestPersonLimit(t *testing.T) {
	t.Parallel()
	var deadline time.Time
	var limited bool
	call := limitPersons(personBound)(func(ctx context.Context, _ connect.AnyRequest) (connect.AnyResponse, error) {
		deadline, limited = ctx.Deadline()
		return nil, errors.New("refused")
	})

	_, err := call(context.Background(), nil)
	if limited || errors.Is(err, ErrSlow) {
		t.Errorf("background work: limited %v, err %v", limited, err)
	}

	before := time.Now()
	_, err = call(PersonWaits(context.Background()), nil)
	if !limited || deadline.Before(before.Add(personWait)) || deadline.After(time.Now().Add(personWait)) {
		t.Errorf("a person's call: limited %v, deadline %v", limited, deadline)
	}
	if errors.Is(err, ErrSlow) {
		t.Errorf("an error that came in time: %v", err)
	}
}
