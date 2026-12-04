package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu     sync.Mutex
	starts []string
	stops  []string
}

func (s *recorder) observe(inject func(name string) error) hook {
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
		names := []string{"traces", "store", "prune", "checks", "lands", "http"}
		if mirror {
			names = []string{"traces", "store", "engine", "prune", "checks", "lands", "http"}
		}
		for i, name := range names {
			for _, mode := range []string{"error", "cancel"} {
				if mirror && name != "engine" || !mirror && name == "engine" {
					continue
				}
				t.Run(name+"/"+mode, func(t *testing.T) {
					var h *harness
					if mirror {
						h = newHarness(t)
					} else {
						h = newLandHarness(t)
					}
					parent, cancel := context.WithCancel(t.Context())
					defer cancel()
					var rec recorder
					p := h.startWard(wardOpts{noMirror: !mirror, noWait: true, failing: true, parent: parent, observe: rec.observe(func(n string) error {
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
					case <-p.ended:
					case <-time.After(20 * time.Second): //lint:allow wallclock a wait on a goroutine that no bubble holds
						t.Fatal("ward did not end")
					}
					p.stop()
					rec.mu.Lock()
					defer rec.mu.Unlock()
					if mode == "error" && !errors.Is(p.err, errInjected) {
						t.Fatalf("ward ended with %v, want the injected error", p.err)
					}
					if mode == "cancel" && p.err != nil {
						t.Fatalf("ward ended with %v after a cancel", p.err)
					}
					reverse := func(n []string) []string { n = slices.Clone(n); slices.Reverse(n); return n }
					failed := reverse(rec.starts[:len(rec.starts)-1])
					if mode == "error" && (len(failed) != i || !slices.Equal(rec.stops, failed)) ||
						mode == "cancel" && !slices.Equal(rec.stops, failed) && !slices.Equal(rec.stops, reverse(rec.starts)) {
						t.Fatalf("starts %v, stops %v: every component that started must stop, last first", rec.starts, rec.stops)
					}
					if !h.view.closed.Load() {
						t.Fatal("the listener is still open")
					}
				})
			}
		}
	}
}
