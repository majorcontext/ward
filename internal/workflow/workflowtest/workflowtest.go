package workflowtest

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/majorcontext/ward/internal/workflow"
)

type Harness struct {
	Driver  workflow.Handle
	Now     func() time.Time
	Advance func(d time.Duration)
	Settle  func()
}

type Impl struct {
	New func(step workflow.Step, pending workflow.Pending) Harness
}

func want(t *testing.T, n *atomic.Int32, runs int32, when string) {
	t.Helper()
	if got := n.Load(); got != runs {
		t.Fatalf("%s: the key ran %d times, want %d", when, got, runs)
	}
}

func firstRunWaits(n *atomic.Int32, h *Harness, d time.Duration) workflow.Step {
	return func(context.Context, workflow.Key) (workflow.Next, error) {
		if n.Add(1) == 1 {
			return workflow.Next{At: h.Now().Add(d)}, nil
		}
		return workflow.Next{}, nil
	}
}

func none(context.Context) ([]workflow.Key, error) { return nil, nil }

func Run(t *testing.T, impl Impl) {
	cases := map[string]func(*testing.T, Impl){
		"ExclusivePerKey":       exclusive,
		"WakeAtTime":            wakeAt,
		"WakeOnSignal":          wakeOnSignal,
		"ResumeAfterRestart":    resume,
		"NoLostSignal":          noLostSignal,
		"RetryAfterError":       retryAfterError,
		"StopOnCancel":          stopOnCancel,
		"CancelReachesStep":     cancelReachesStep,
		"StartErrorJoins":       startErrorJoins,
		"SignalWaitsForPending": signalWaitsForPending,
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) { synctest.Test(t, func(t *testing.T) { f(t, impl) }) })
	}
}

func start(t *testing.T, h Harness) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	if err := h.Driver.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); h.Driver.Wait() })
	return cancel
}

func exclusive(t *testing.T, impl Impl) {
	var mu sync.Mutex
	busy := map[workflow.Key]bool{}
	var overlaps atomic.Int32
	h := impl.New(func(_ context.Context, k workflow.Key) (workflow.Next, error) {
		mu.Lock()
		if busy[k] {
			overlaps.Add(1)
		}
		busy[k] = true
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		busy[k] = false
		mu.Unlock()
		return workflow.Next{}, nil
	}, none)
	start(t, h)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 5 {
				_ = h.Driver.Signal(context.Background(), workflow.Key([]string{"a", "b"}[i%2]))
				time.Sleep(time.Millisecond)
			}
		})
	}
	wg.Wait()
	h.Advance(time.Second)
	if overlaps.Load() != 0 {
		t.Fatalf("two runs of one key overlapped %d times", overlaps.Load())
	}
}

func wakeAt(t *testing.T, impl Impl) {
	var n atomic.Int32
	var h Harness
	h = impl.New(firstRunWaits(&n, &h, 10*time.Second), none)
	start(t, h)
	_ = h.Driver.Signal(context.Background(), "a")
	h.Settle()
	h.Advance(9 * time.Second)
	want(t, &n, 1, "before its time")
	h.Advance(time.Second)
	want(t, &n, 2, "at its time")
}

func wakeOnSignal(t *testing.T, impl Impl) {
	var n atomic.Int32
	var h Harness
	h = impl.New(firstRunWaits(&n, &h, time.Hour), none)
	start(t, h)
	_ = h.Driver.Signal(context.Background(), "a")
	h.Settle()
	_ = h.Driver.Signal(context.Background(), "a")
	h.Settle()
	h.Advance(2 * time.Hour)
	_ = h.Driver.Signal(context.Background(), "a")
	h.Settle()
	want(t, &n, 3, "the wake time that a signal replaced must not fire, a key that returned no time must not run again, and a signal to an idle key must run it")
}

func resume(t *testing.T, impl Impl) {
	n := map[workflow.Key]*atomic.Int32{"a": {}, "b": {}, "c": {}}
	step := func(_ context.Context, k workflow.Key) (workflow.Next, error) {
		n[k].Add(1)
		return workflow.Next{}, nil
	}
	pending := func(context.Context) ([]workflow.Key, error) { return []workflow.Key{"a", "b"}, nil }
	h := impl.New(step, pending)
	cancel := start(t, h)
	h.Settle()
	cancel()
	h.Driver.Wait()
	h = impl.New(step, pending)
	start(t, h)
	h.Settle()
	if n["a"].Load() != 2 || n["b"].Load() != 2 || n["c"].Load() != 0 {
		t.Fatalf("runs a=%d b=%d c=%d, want each pending key to run once after each start", n["a"].Load(), n["b"].Load(), n["c"].Load())
	}
}

func noLostSignal(t *testing.T, impl Impl) {
	var n atomic.Int32
	var h Harness
	step := func(ctx context.Context, k workflow.Key) (workflow.Next, error) {
		if n.Add(1) == 1 {
			_ = h.Driver.Signal(ctx, k)
			_ = h.Driver.Signal(ctx, k)
		}
		return workflow.Next{}, nil
	}
	h = impl.New(step, none)
	start(t, h)
	_ = h.Driver.Signal(context.Background(), "a")
	h.Settle()
	if n.Load() < 2 {
		t.Fatal("a signal during a run must lead to another run")
	}
}

func retryAfterError(t *testing.T, impl Impl) {
	var n atomic.Int32
	step := func(context.Context, workflow.Key) (workflow.Next, error) {
		if n.Add(1) == 1 {
			return workflow.Next{}, errors.New("failed")
		}
		return workflow.Next{}, nil
	}
	h := impl.New(step, none)
	start(t, h)
	_ = h.Driver.Signal(context.Background(), "a")
	h.Settle()
	_ = h.Driver.Signal(context.Background(), "a")
	h.Settle()
	want(t, &n, 2, "a signal must end the retry wait")
}

func cancelReachesStep(t *testing.T, impl Impl) {
	entered, exited := make(chan struct{}), make(chan struct{})
	h := impl.New(func(ctx context.Context, _ workflow.Key) (workflow.Next, error) {
		close(entered)
		<-ctx.Done()
		close(exited)
		return workflow.Next{}, nil
	}, none)
	cancel := start(t, h)
	_ = h.Driver.Signal(context.Background(), "a")
	go h.Settle()
	<-entered
	cancel()
	<-exited
}

func stopOnCancel(t *testing.T, impl Impl) {
	var n atomic.Int32
	step := func(_ context.Context, k workflow.Key) (workflow.Next, error) {
		n.Add(1)
		return workflow.Next{At: time.Now().Add(time.Second)}, nil
	}
	h := impl.New(step, none)
	cancel := start(t, h)
	_ = h.Driver.Signal(context.Background(), "a")
	h.Settle()
	cancel()
	h.Driver.Wait()
	h.Advance(time.Minute)
	want(t, &n, 1, "no run may start after the driver stopped")
	if err := h.Driver.Signal(context.Background(), "a"); !errors.Is(err, workflow.ErrStopped) {
		t.Fatalf("Signal after the stop returned %v, want ErrStopped", err)
	}
}

type ends struct {
	context.Context
	mu    sync.Mutex
	calls int
}

func (c *ends) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls > 1 {
		return context.Canceled
	}
	return nil
}

func startErrorJoins(t *testing.T, impl Impl) {
	var running atomic.Int32
	step := func(context.Context, workflow.Key) (workflow.Next, error) {
		running.Add(1)
		defer running.Add(-1)
		time.Sleep(time.Second)
		return workflow.Next{}, nil
	}
	pending := func(context.Context) ([]workflow.Key, error) { return []workflow.Key{"a", "b"}, nil }
	h := impl.New(step, pending)
	err := h.Driver.Start(&ends{Context: context.Background()})
	if err == nil {
		t.Skip("the driver started every key before the context ended")
	}
	if got := running.Load(); got != 0 {
		t.Fatalf("Start returned %v while %d runs were active", err, got)
	}
}

func signalWaitsForPending(t *testing.T, impl Impl) {
	var runs atomic.Int32
	step := func(context.Context, workflow.Key) (workflow.Next, error) {
		runs.Add(1)
		return workflow.Next{}, nil
	}
	reading, fail := make(chan struct{}), make(chan struct{})
	pending := func(context.Context) ([]workflow.Key, error) {
		close(reading)
		<-fail
		return nil, errors.New("the store is down")
	}
	h := impl.New(step, pending)
	started := make(chan error, 1)
	go func() { started <- h.Driver.Start(context.Background()) }()
	<-reading
	if err := h.Driver.Signal(context.Background(), "a"); !errors.Is(err, workflow.ErrNotStarted) {
		t.Fatalf("Signal while Start reads the pending keys returned %v, want ErrNotStarted", err)
	}
	close(fail)
	if err := <-started; err == nil {
		t.Fatal("Start did not return the error of Pending")
	}
	h.Settle()
	want(t, &runs, 0, "a run may not start before Start has read the pending keys")
}

type LostSignal struct {
	workflow.Handle
	Calls int
}

func (l *LostSignal) Factory(workflow.Bound) workflow.Handle { return l }

func (l *LostSignal) Signal(context.Context, workflow.Key) error {
	if l.Calls++; l.Calls == 1 {
		return errors.New("the signal was lost")
	}
	return nil
}
