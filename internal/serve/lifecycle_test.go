package serve_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/wardtest"
)

type recorder struct {
	mu     sync.Mutex
	starts []string
	stops  []string
}

func (s *recorder) observe(inject func(name string) error) func(event, name string) error {
	return func(event, name string) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if event == "stop" {
			s.stops = append(s.stops, name)
			return nil
		}
		s.starts = append(s.starts, name)
		return inject(name)
	}
}

func TestEveryStartStepThatFailsOrIsCancelledStopsWhatStartedInReverse(t *testing.T) {
	t.Parallel()
	errInjected := errors.New("injected")
	for _, mirror := range []bool{false, true} {
		names := []string{"traces", "store", "outputs", "keys", "mirrors", "prune", "checks", "lands", "http"}
		if mirror {
			names = []string{"traces", "store", "outputs", "keys", "engine", "prune", "checks", "lands", "http"}
		}
		for i, name := range names {
			for _, mode := range []string{"error", "cancel"} {
				if mirror && name != "engine" {
					continue
				}
				t.Run(name+"/"+mode, func(t *testing.T) {
					var h *harness
					if mirror {
						h = newHarness(t)
					} else {
						t.Parallel()
						h = &harness{wardtest.NewLand(t)}
					}
					parent, cancel := context.WithCancel(t.Context())
					defer cancel()
					var rec recorder
					p := h.StartWard(wardtest.Opts{NoMirror: !mirror, NoWait: true, Failing: true, Parent: parent, Observe: rec.observe(func(n string) error {
						if n != name {
							return nil
						}
						if mode == "cancel" {
							cancel()
							return nil
						}
						return errInjected
					})})
					select {
					case <-p.Ended:
					case <-time.After(20 * time.Second): //lint:allow wallclock a wait on a goroutine that no bubble holds
						t.Fatal("ward did not end")
					}
					p.Stop()
					rec.mu.Lock()
					defer rec.mu.Unlock()
					if mode == "error" && !errors.Is(p.Err, errInjected) {
						t.Fatalf("ward ended with %v, want the injected error", p.Err)
					}
					if mode == "cancel" && p.Err != nil {
						t.Fatalf("ward ended with %v after a cancel", p.Err)
					}
					reverse := func(n []string) []string { n = slices.Clone(n); slices.Reverse(n); return n }
					failed := reverse(rec.starts[:len(rec.starts)-1])
					if mode == "error" && (len(failed) != i || !slices.Equal(rec.stops, failed)) ||
						mode == "cancel" && !slices.Equal(rec.stops, failed) && !slices.Equal(rec.stops, reverse(rec.starts)) {
						t.Fatalf("starts %v, stops %v: every component that started must stop, last first", rec.starts, rec.stops)
					}
					if !h.View.Closed.Load() {
						t.Fatal("the listener is still open")
					}
				})
			}
		}
	}
}
