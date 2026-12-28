// SPDX-License-Identifier: GPL-3.0-or-later

package imagecache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetFresh(t *testing.T) {
	t.Parallel()
	c := New(t.TempDir())
	ctx := context.Background()
	calls := 0
	body := []byte("png-1")
	fail := false
	fetch := func(context.Context) (string, io.Reader, error) {
		calls++
		if fail {
			return "", nil, errors.New("down")
		}
		return "image/png", bytes.NewReader(body), nil
	}
	read := func(img Image) string {
		b, err := os.ReadFile(img.Path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	img, err := c.GetFresh(ctx, "k", time.Hour, fetch)
	if err != nil || read(img) != "png-1" || calls != 1 {
		t.Fatalf("first %v %q %d", err, read(img), calls)
	}
	if _, err := c.GetFresh(ctx, "k", time.Hour, fetch); err != nil || calls != 1 {
		t.Fatalf("fresh refetched: %v %d", err, calls)
	}

	// Older than maxAge: fetched again.
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(img.Path, old, old); err != nil {
		t.Fatal(err)
	}
	body = []byte("png-2")
	img, err = c.GetFresh(ctx, "k", time.Hour, fetch)
	if err != nil || read(img) != "png-2" || calls != 2 {
		t.Fatalf("stale %v %q %d", err, read(img), calls)
	}

	// A failed refresh keeps the old image.
	if err := os.Chtimes(img.Path, old, old); err != nil {
		t.Fatal(err)
	}
	fail = true
	img, err = c.GetFresh(ctx, "k", time.Hour, fetch)
	if err != nil || read(img) != "png-2" || calls != 3 {
		t.Fatalf("failed refresh %v %d", err, calls)
	}
	// Nothing cached and the fetch fails: the error.
	if _, err := c.GetFresh(ctx, "other", time.Hour, fetch); err == nil {
		t.Fatal("no error without an image")
	}

	// SVG is never stored.
	fail = false
	svg := func(context.Context) (string, io.Reader, error) {
		return "image/svg+xml", bytes.NewReader([]byte("<svg/>")), nil
	}
	if _, err := c.GetFresh(ctx, "svg", time.Hour, svg); !errors.Is(err, ErrNotImage) {
		t.Fatalf("svg %v", err)
	}
}

// An image that waits for its turn is fetched as long as somebody wants it,
// and not once everyone has left. A fetch that began goes on.
func TestGetInTurn(t *testing.T) {
	t.Parallel()
	c := New(t.TempDir())
	inLine, turns := make(chan context.Context), make(chan struct{})
	var given atomic.Int32
	turn := func(ctx context.Context) (func(), error) {
		inLine <- ctx
		select {
		case <-turns:
			given.Add(1)
			return func() { given.Add(-1) }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fetching, answer := make(chan struct{}), make(chan struct{})
	fetch := func(ctx context.Context) (string, io.Reader, error) {
		fetching <- struct{}{}
		select {
		case <-answer:
		case <-ctx.Done():
		}
		return "image/png", bytes.NewReader([]byte("png")), ctx.Err()
	}
	get := func(ctx context.Context) <-chan error {
		got := make(chan error, 1)
		go func() { _, err := c.GetInTurn(ctx, "k", turn, fetch); got <- err }()
		return got
	}
	callers := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			n := 0
			c.mu.Lock()
			for _, f := range c.flights {
				n += f.callers
			}
			c.mu.Unlock()
			if n == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d callers, want %d", n, want)
			}
		}
	}
	ctx := context.Background()

	// The only one leaves: out of the line, nothing fetched.
	one, leave := context.WithCancel(ctx)
	got := get(one)
	wait := <-inLine
	leave()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-wait.Done()

	// One of two leaves: still fetched, once, for the other.
	one, leave = context.WithCancel(ctx)
	got = get(one)
	<-inLine
	other := get(ctx)
	callers(2)
	leave()
	<-got
	turns <- struct{}{}
	<-fetching
	answer <- struct{}{}
	if err := <-other; err != nil || given.Load() != 0 {
		t.Fatalf("%v, %d turns kept", err, given.Load())
	}

	// Everyone leaves while it is fetched: it is there for the next.
	data, _ := c.paths("k")
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	one, leave = context.WithCancel(ctx)
	got = get(one)
	<-inLine
	turns <- struct{}{}
	<-fetching
	leave()
	<-got
	again := get(ctx)
	callers(1)
	answer <- struct{}{}
	if err := <-again; err != nil {
		t.Fatal(err)
	}
}

// A fetch that panics fails like any other, and the next one starts anew.
func TestFetchPanics(t *testing.T) {
	t.Parallel()
	c := New(t.TempDir())
	ctx := context.Background()
	if _, err := c.GetWith(ctx, "k", func(context.Context) (string, io.Reader, error) { panic("boom") }); err == nil {
		t.Fatal("no error")
	}
	if _, err := c.GetWith(ctx, "k", func(context.Context) (string, io.Reader, error) {
		return "image/png", bytes.NewReader([]byte("png")), nil
	}); err != nil {
		t.Fatal(err)
	}
}
