// SPDX-License-Identifier: GPL-3.0-or-later

package limits

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

var alice, bob, carol = uuid.New(), uuid.New(), uuid.New()

// visit is a request at People, which tells when it is let in.
type visit struct {
	name string
	done chan struct{}
}

// visitors sends requests one after the other and notes the order they are let
// in. It runs in a synctest bubble.
type visitors struct {
	t  *testing.T
	p  *People
	in []string
	at map[string]visit
}

func (v *visitors) ask(name string, who uuid.UUID) { v.askUntil(v.t.Context(), name, who) }

// askUntil sends a request that gives up when ctx ends.
func (v *visitors) askUntil(ctx context.Context, name string, who uuid.UUID) {
	w := visit{name, make(chan struct{})}
	v.at[name] = w
	go func() {
		leave, err := v.p.Enter(ctx, who)
		if err != nil {
			if ctx.Err() == nil {
				v.t.Errorf("%s: %v", name, err)
			}
			return
		}
		v.in = append(v.in, name)
		<-w.done
		leave()
		leave() // once more changes nothing
	}()
	synctest.Wait()
}

func (v *visitors) end(name string) {
	close(v.at[name].done)
	synctest.Wait()
}

func (v *visitors) want(names ...string) {
	v.t.Helper()
	if !slices.Equal(v.in, names) {
		v.t.Errorf("in: %v, want %v", v.in, names)
	}
}

// TestPeopleTakeTurns: one person has one place, and however many requests they
// have sent, those of others wait for one of them at most.
func TestPeopleTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := &visitors{t: t, p: NewPeople(2, 4, time.Hour), at: map[string]visit{}}
		for _, n := range []string{"a1", "a2", "a3", "a4"} {
			v.ask(n, alice)
		}
		v.want("a1")
		v.ask("b1", bob)
		v.want("a1", "b1")
		v.ask("b2", bob)
		v.ask("c1", carol)
		v.want("a1", "b1")
		v.end("a1")
		v.want("a1", "b1", "c1") // a2 was there before
		v.end("c1")
		v.want("a1", "b1", "c1", "a2")
		v.end("b1")
		v.want("a1", "b1", "c1", "a2", "b2")
		v.ask("c2", carol)
		v.end("a2")
		v.want("a1", "b1", "c1", "a2", "b2", "c2")
		for _, n := range []string{"b2", "c2", "a3", "a4"} {
			v.end(n)
		}
		v.want("a1", "b1", "c1", "a2", "b2", "c2", "a3", "a4")
		if v.p.free != 2 || len(v.p.people) != 0 || len(v.p.waiting) != 0 {
			t.Errorf("left behind: %+v", v.p)
		}
	})
}

// TestPeopleTurnsKept: people who ask one request after the other don't keep
// getting in ahead of another's second request.
func TestPeopleTurnsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := &visitors{t: t, p: NewPeople(1, 2, time.Hour), at: map[string]visit{}}
		v.ask("a1", alice)
		v.ask("a2", alice)
		v.ask("b1", bob)
		v.ask("c1", carol)
		v.end("a1")
		v.end("b1")
		v.ask("b2", bob) // bob has had this round's turn
		v.end("c1")
		v.want("a1", "b1", "c1", "a2")
		// Carol is gone, and their turn was in a round that is over.
		if _, ok := v.p.people[carol]; ok {
			t.Error("carol is remembered")
		}
		v.end("a2")
		v.end("b2")
		v.want("a1", "b1", "c1", "a2", "b2")
		if v.p.free != 1 || len(v.p.people) != 0 || len(v.p.waiting) != 0 {
			t.Errorf("left behind: %+v", v.p)
		}
	})
}

// TestPeopleGaveUp: requests that gave up took no turns, so they don't put
// their sender behind.
func TestPeopleGaveUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := &visitors{t: t, p: NewPeople(1, 2, time.Hour), at: map[string]visit{}}
		v.ask("c1", carol)
		v.ask("b1", bob)
		v.ask("b2", bob)
		for range 3 {
			ctx, cancel := context.WithCancel(t.Context())
			gone := make(chan error)
			go func() {
				_, err := v.p.Enter(ctx, alice)
				gone <- err
			}()
			synctest.Wait()
			cancel()
			if err := <-gone; !errors.Is(err, context.Canceled) {
				t.Errorf("gave up: %v", err)
			}
		}
		v.ask("a1", alice)
		v.end("c1")
		v.end("b1")
		v.want("c1", "b1", "a1")
		v.end("a1")
		v.end("b2")
		if v.p.free != 1 || len(v.p.people) != 0 || len(v.p.waiting) != 0 {
			t.Errorf("left behind: %+v", v.p)
		}
	})
}

// TestPeopleReplaced: a person who gives up one request after the other for a
// new one, while another of theirs waits, waits no longer for the last one than
// had they sent only that.
func TestPeopleReplaced(t *testing.T) {
	order := func(t *testing.T, replaced int) (in []string) {
		synctest.Test(t, func(t *testing.T) {
			v := &visitors{t: t, p: NewPeople(1, 3, time.Hour), at: map[string]visit{}}
			v.ask("b1", bob)
			v.ask("stays", alice)
			v.ask("c1", carol)
			var giveUp context.CancelFunc
			send := func(name string) {
				ctx, cancel := context.WithCancel(t.Context())
				v.askUntil(ctx, name, alice)
				if giveUp != nil {
					giveUp() // the one before, once the new one is there
					synctest.Wait()
				}
				giveUp = cancel
			}
			for i := range replaced {
				send(fmt.Sprint("replaced", i))
			}
			send("last")
			defer giveUp()
			v.ask("b2", bob)
			v.ask("c2", carol)
			for i := 0; i < len(v.in); i++ {
				v.end(v.in[i])
			}
			if v.p.free != 1 || len(v.p.people) != 0 || len(v.p.waiting) != 0 {
				t.Errorf("left behind: %+v", v.p)
			}
			in = v.in
		})
		return in
	}
	want := order(t, 0)
	if len(want) != 6 {
		t.Fatalf("in: %v", want)
	}
	if got := order(t, 10); !slices.Equal(got, want) {
		t.Errorf("in: %v, want %v", got, want)
	}
}

// TestPeopleCrowded: what is over a person's number is refused at once, and
// nobody waits for longer than the limit or after they have left.
func TestPeopleCrowded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := &visitors{t: t, p: NewPeople(1, 2, time.Minute), at: map[string]visit{}}
		v.ask("a1", alice)
		begin := time.Now()
		if _, err := v.p.Enter(t.Context(), bob); !errors.Is(err, ErrCrowded) || time.Since(begin) != time.Minute {
			t.Errorf("waited %v: %v", time.Since(begin), err)
		}
		v.ask("a2", alice)
		begin = time.Now()
		if _, err := v.p.Enter(t.Context(), alice); !errors.Is(err, ErrCrowded) || time.Since(begin) != 0 {
			t.Errorf("one too many, after %v: %v", time.Since(begin), err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		for range 2 { // the second has left before it came
			if _, err := v.p.Enter(ctx, bob); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("left: %v", err)
			}
		}
		// Whoever gave up isn't in the way.
		v.end("a1")
		v.want("a1", "a2")
		v.end("a2")
		v.ask("b1", bob)
		v.ask("b2", bob)
		v.end("b1")
		v.end("b2")
		v.want("a1", "a2", "b1", "b2")
		if v.p.free != 1 || len(v.p.people) != 0 || len(v.p.waiting) != 0 {
			t.Errorf("left behind: %+v", v.p)
		}
	})
}
