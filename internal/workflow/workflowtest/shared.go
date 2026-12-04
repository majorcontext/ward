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

type Shared struct {
	New   func(step workflow.Step, pending workflow.Pending) (a, b workflow.Handle)
	Take  func(key workflow.Key, to workflow.Handle)
	Write func(ctx context.Context, key workflow.Key, value string) error
	Read  func(key workflow.Key) string
}

func sharedCases() map[string]func(Shared) error {
	return map[string]func(Shared) error{
		"OwnershipLossEndsTheOldRun":  lossEndsOldRun,
		"DelayedOldWriteDoesNotApply": delayedOldWrite,
	}
}

func RunShared(t *testing.T, impl Shared) {
	for name, err := range SharedVerdicts(t, impl) {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func SharedVerdicts(t *testing.T, impl Shared) map[string]error {
	out := map[string]error{}
	for name, f := range sharedCases() {
		t.Run(name, func(t *testing.T) { synctest.Test(t, func(*testing.T) { out[name] = f(impl) }) })
	}
	return out
}

func sharedPair(impl Shared, step workflow.Step) (a, b workflow.Handle, ctx context.Context, stop func(), err error) {
	a, b = impl.New(step, none)
	ctx, cancel := context.WithCancel(context.Background())
	stop = func() { cancel(); a.Wait(); b.Wait() }
	if err = errors.Join(a.Start(ctx), b.Start(ctx)); err != nil {
		stop()
	}
	return a, b, ctx, stop, err
}

func handoff(impl Shared, to workflow.Handle, ctx context.Context, key workflow.Key, release func()) error {
	signalErr := make(chan error, 1)
	signal := func() { signalErr <- to.Signal(ctx, key) }
	takeDone := make(chan struct{})
	go func() { impl.Take(key, to); close(takeDone) }()
	time.Sleep(time.Minute)
	signalled := false
	select {
	case <-takeDone:
		go signal()
		signalled = true
		time.Sleep(time.Minute)
	default:
	}
	release()
	synctest.Wait()
	<-takeDone
	if !signalled {
		go signal()
		synctest.Wait()
	}
	return <-signalErr
}

func lossEndsOldRun(impl Shared) error {
	var runs atomic.Int32
	var oldReturned, early atomic.Bool
	entered, finish, newRan := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var ranOnce sync.Once
	var once sync.Once
	release := func() { once.Do(func() { close(finish) }) }
	a, b, ctx, stop, err := sharedPair(impl, func(_ context.Context, _ workflow.Key) (workflow.Next, error) {
		if runs.Add(1) == 1 {
			close(entered)
			<-finish
			oldReturned.Store(true)
			return workflow.Next{}, nil
		}
		if !oldReturned.Load() {
			early.Store(true)
		}
		ranOnce.Do(func() { close(newRan) })
		return workflow.Next{}, nil
	})
	if err != nil {
		return err
	}
	defer stop()
	defer release()
	first := make(chan error, 1)
	go func() { first <- a.Signal(ctx, "k") }()
	<-entered
	if err := handoff(impl, b, ctx, "k", release); err != nil {
		return err
	}
	if err := <-first; err != nil {
		return err
	}
	if err := awaitRun(newRan, "the new owner did not run the key"); err != nil {
		return err
	}
	if early.Load() {
		return errors.New("a run of the new owner started before the run of the old owner ended")
	}
	return nil
}

func awaitRun(ran <-chan struct{}, what string) error {
	select {
	case <-ran:
		return nil
	case <-time.After(time.Minute):
		return errors.New(what)
	}
}

func delayedOldWrite(impl Shared) error {
	var runs atomic.Int32
	var moved, stale atomic.Bool
	entered, finish, newRan, oldDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var ranOnce sync.Once
	var once sync.Once
	release := func() { once.Do(func() { close(finish) }) }
	a, b, ctx, stop, err := sharedPair(impl, func(ctx context.Context, k workflow.Key) (workflow.Next, error) {
		if runs.Add(1) == 1 {
			close(entered)
			<-finish
			_ = impl.Write(ctx, k, "old")
			if moved.Load() && impl.Read(k) == "old" {
				stale.Store(true)
			}
			close(oldDone)
			return workflow.Next{}, nil
		}
		moved.Store(true)
		_ = impl.Write(ctx, k, "new")
		ranOnce.Do(func() { close(newRan) })
		return workflow.Next{}, nil
	})
	if err != nil {
		return err
	}
	defer stop()
	defer release()
	first := make(chan error, 1)
	go func() { first <- a.Signal(ctx, "k") }()
	<-entered
	if err := handoff(impl, b, ctx, "k", release); err != nil {
		return err
	}
	if err := <-first; err != nil {
		return err
	}
	if err := awaitRun(newRan, "the new owner did not run the key"); err != nil {
		return err
	}
	if err := awaitRun(oldDone, "the old write did not finish"); err != nil {
		return err
	}
	if stale.Load() {
		return errors.New("a write of a run that lost its right to run applied after the key moved")
	}
	if got := impl.Read("k"); got != "new" {
		return errors.New("a write of a run that lost its right to run applied: the value is " + got)
	}
	return nil
}
