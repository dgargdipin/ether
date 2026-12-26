package frontend

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// onProcessors runs a test as on a server with so many processors.
func onProcessors(t *testing.T, n int) {
	t.Helper()
	before := runtime.GOMAXPROCS(n)
	t.Cleanup(func() { runtime.GOMAXPROCS(before) })
}

type homeLine struct {
	*testing.T
	order []string
}

// build queues one build; finish ends it.
func (l *homeLine) build(ctx context.Context, name string, turn *HomeTurn, body func(context.Context)) (finish func()) {
	l.Helper()
	end := make(chan struct{})
	go func() {
		ctx, leave, ok := StartHomeBuild(ctx, turn, func(string) {})
		if !ok {
			return
		}
		defer leave()
		l.order = append(l.order, name)
		if body != nil {
			body(ctx)
		}
		<-end
	}()
	synctest.Wait()
	return func() { close(end); synctest.Wait() }
}

func (l *homeLine) expect(when string, want ...string) {
	l.Helper()
	if len(l.order) != len(want) {
		l.Fatalf("%s: started %v, want %v", when, l.order, want)
	}
	for i := range want {
		if l.order[i] != want[i] {
			l.Fatalf("%s: started %v, want %v", when, l.order, want)
		}
	}
}

func (l *homeLine) empty() {
	l.Helper()
	homeTurns.mu.Lock()
	defer homeTurns.mu.Unlock()
	if homeTurns.building != 0 || homeTurns.refreshing != 0 || len(homeTurns.people)+len(homeTurns.refreshes) != 0 {
		l.Errorf("left behind: %d building, %d refreshing, %d in line", homeTurns.building, homeTurns.refreshing, len(homeTurns.people)+len(homeTurns.refreshes))
	}
}

func awaitedTurn() *HomeTurn {
	turn := &HomeTurn{}
	_ = turn.Awaited()
	return turn
}

// People and refreshes have places of their own: neither waits for the other.
func TestPeopleAndHomeRefreshesBuildApart(t *testing.T) {
	for processors, refreshes := range map[int]int{1: 1, 2: 1, 4: 2, 16: 2} {
		t.Run(fmt.Sprint(processors, " processors"), func(t *testing.T) {
			onProcessors(t, processors)
			synctest.Test(t, func(t *testing.T) {
				l := &homeLine{T: t}
				var want []string
				var ends []func()
				start := func(name string, turn *HomeTurn, starts bool) {
					t.Helper()
					ends = append(ends, l.build(t.Context(), name, turn, nil))
					if starts {
						want = append(want, name)
					}
					l.expect(name, want...)
				}
				for n := range refreshes + 1 {
					start(fmt.Sprint("refresh ", n+1), &HomeTurn{}, n < refreshes)
				}
				for n := range 4 {
					start(fmt.Sprint("person ", n+1), awaitedTurn(), n < 3)
				}
				ends[0]() // a refresh ends, and the next one starts
				want = append(want, fmt.Sprint("refresh ", refreshes+1))
				l.expect("a refresh's place goes to a refresh", want...)
				ends[refreshes+1]()
				want = append(want, "person 4")
				l.expect("a person's place goes to a person", want...)
				for n, end := range ends {
					if n != 0 && n != refreshes+1 {
						end()
					}
				}
				l.empty()
			})
		})
	}
}

// A refresh that somebody starts to wait for is theirs, whether it queues or
// runs, and so is a build that it waits for itself.
func TestAwaitedHomeRefreshIsThePersons(t *testing.T) {
	onProcessors(t, 4)
	synctest.Test(t, func(t *testing.T) {
		l := &homeLine{T: t}
		var running, wanted HomeTurn
		one := l.build(t.Context(), "refresh 1", &running, nil)
		two := l.build(t.Context(), "refresh 2", &HomeTurn{}, nil)
		three := l.build(t.Context(), "refresh 3", &HomeTurn{}, nil)
		four := l.build(t.Context(), "wanted", &wanted, nil)
		_ = wanted.Awaited()
		synctest.Wait()
		l.expect("it leaves the refreshes' line", "refresh 1", "refresh 2", "wanted")
		var people []func()
		for _, name := range []string{"person 1", "person 2"} {
			people = append(people, l.build(t.Context(), name, awaitedTurn(), nil))
		}
		_ = running.Awaited() // a fourth build for people
		synctest.Wait()
		l.expect("a running one frees a refresh's place", "refresh 1", "refresh 2", "wanted", "person 1", "person 2", "refresh 3")
		for _, end := range append(people, one, two, three, four) {
			end()
		}
		l.empty()
	})
	synctest.Test(t, func(t *testing.T) {
		l := &homeLine{T: t}
		var shelves, page HomeTurn
		built := make(chan struct{})
		// The page hands its place over while it waits for the shelves.
		endPage := l.build(t.Context(), "page", &page, func(ctx context.Context) {
			WaitForHomeBuild(ctx, &shelves, func() { <-built })
		})
		one := l.build(t.Context(), "refresh 1", &HomeTurn{}, nil)
		two := l.build(t.Context(), "refresh 2", &HomeTurn{}, nil)
		endShelves := l.build(t.Context(), "shelves", &shelves, nil)
		l.expect("the shelves queue as a refresh", "page", "refresh 1", "refresh 2")
		_ = page.Awaited()
		synctest.Wait()
		l.expect("somebody opens the page", "page", "refresh 1", "refresh 2", "shelves")
		close(built)
		for _, end := range []func(){endShelves, endPage, one, two} {
			end()
		}
		l.empty()
	})
}

// Somebody whose answer ran into a time limit still waits in front of a screen
// without it. Only a closed connection is somebody who left.
func TestHomeBuildKeepsItsPlaceUntilPeopleLeave(t *testing.T) {
	onProcessors(t, 4)
	for _, tc := range []struct {
		name  string
		leave func(context.Context) (context.Context, context.CancelFunc)
		stays bool
	}{
		{"time limit", func(ctx context.Context) (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, 0) }, true},
		{"closed connection", func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx, cancel
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &homeLine{T: t}
				var ends []func()
				for _, name := range []string{"person 1", "person 2", "person 3"} {
					ends = append(ends, l.build(t.Context(), name, awaitedTurn(), nil))
				}
				var turn HomeTurn
				first, second := turn.Awaited(), turn.Awaited()
				ends = append(ends, l.build(t.Context(), "asked", &turn, nil), l.build(t.Context(), "next", awaitedTurn(), nil))
				ctx, cancel := tc.leave(t.Context())
				defer cancel()
				first(ctx)
				first(ctx) // leaving twice is leaving once
				second(t.Context())
				synctest.Wait()
				l.expect("one of two still waits", "person 1", "person 2", "person 3")
				second(ctx)
				synctest.Wait()
				if tc.stays {
					ends[0]()
					l.expect("it keeps its place", "person 1", "person 2", "person 3", "asked")
				} else {
					l.expect("it is a refresh again", "person 1", "person 2", "person 3", "asked")
					ends[0]()
				}
				ends[1]()
				l.expect("the next person", "person 1", "person 2", "person 3", "asked", "next")
				for _, end := range ends[2:] {
					end()
				}
				l.empty()
			})
		})
	}
}

// Every place comes back: from builds that give up in line, and from one that
// waits for two others at a time.
func TestHomeBuildPlacesComeBack(t *testing.T) {
	onProcessors(t, 4)
	synctest.Test(t, func(t *testing.T) {
		l := &homeLine{T: t}
		one := l.build(t.Context(), "refresh 1", &HomeTurn{}, nil)
		two := l.build(t.Context(), "refresh 2", &HomeTurn{}, func(ctx context.Context) {
			var waits sync.WaitGroup
			for range 2 {
				waits.Go(func() { WaitForHomeBuild(ctx, &HomeTurn{}, func() { time.Sleep(time.Second) }) })
			}
			waits.Wait()
		})
		time.Sleep(2 * time.Second)
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		l.build(ctx, "gone", &HomeTurn{}, nil)
		cancel()
		synctest.Wait()
		one()
		three := l.build(t.Context(), "refresh 3", &HomeTurn{}, nil)
		l.expect("the line moves on", "refresh 1", "refresh 2", "refresh 3")
		two()
		three()
		l.empty()
	})
}
