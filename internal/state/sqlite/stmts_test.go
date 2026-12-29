package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.majorcontext.com/ward/internal/state/sqlite"
)

func TestCloseDuringTransactionsAndDirectQueriesEnds(t *testing.T) {
	t.Parallel()
	s, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var users sync.WaitGroup
	var once sync.Once
	running := make(chan struct{})
	for range 8 {
		users.Add(1)
		go func() {
			defer users.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = s.Service(t.Context())
				once.Do(func() { close(running) })
				_, _ = s.Wants(t.Context())
				_, _ = s.HasMirror(t.Context(), "m")
			}
		}()
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-running
		_ = s.Close()
	}()
	select {
	case <-closed:
	case <-time.After(20 * time.Second): //lint:allow wallclock a wait on goroutines that no bubble holds
		t.Fatal("Close did not return while queries ran")
	}
	close(stop)
	users.Wait()
}

func TestCloseWaitsForAnOperationAndLaterCallsGetErrClosed(t *testing.T) {
	t.Parallel()
	s, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() { held <- s.HoldForTest(t.Context(), entered, release) }()
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	deadline := time.After(20 * time.Second) //lint:allow wallclock a wait on goroutines that no bubble holds
	for {
		if s.DrainingForTest() {
			break
		}
		select {
		case <-deadline:
			t.Fatal("a call after Close started was not refused")
		default:
		}
	}
	if _, err := s.HasMirror(t.Context(), "m"); !errors.Is(err, sqlite.ErrClosed) {
		t.Fatalf("a call after Close started = %v, want ErrClosed", err)
	}
	select {
	case <-closed:
		t.Fatal("Close returned while an operation ran")
	default:
	}
	close(release)
	if err := <-held; err != nil {
		t.Fatalf("the running operation ended with %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close = %v", err)
	}
	if _, err := s.Wants(t.Context()); !errors.Is(err, sqlite.ErrClosed) {
		t.Fatalf("a call after Close = %v, want ErrClosed", err)
	}
}

func TestACanceledTransactionLeavesNoRollbackToAnotherGoroutine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	synctest.Test(t, func(t *testing.T) {
		s, err := sqlite.Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		ctx, cancel := context.WithCancel(t.Context())
		err = s.TxForTest(ctx, func(exec func(string) error) error {
			cancel()
			synctest.Wait()
			if err := exec(`INSERT INTO mirrors (name) VALUES ('m')`); err != nil {
				t.Errorf("another goroutine ended the transaction: %v", err)
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a canceled transaction = %v, want context.Canceled", err)
		}
		if has, err := s.HasMirror(t.Context(), "m"); has || err != nil {
			t.Errorf("a canceled transaction stored its row: %t, %v", has, err)
		}
	})
}

func TestAnOperationThatWaitsForAnotherDoesNotWaitInThePool(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	synctest.Test(t, func(t *testing.T) {
		s, err := sqlite.Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		entered, release := make(chan struct{}), make(chan struct{})
		held, canceled, waited := make(chan error, 1), make(chan error, 1), make(chan error, 1)
		go func() { held <- s.HoldForTest(t.Context(), entered, release) }()
		<-entered
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _, err := s.Service(ctx); canceled <- err }()
		go func() { _, err := s.HasMirror(t.Context(), "m"); waited <- err }()
		synctest.Wait()
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Errorf("a canceled wait = %v, want context.Canceled", err)
		}
		close(release)
		if err := errors.Join(<-held, <-waited); err != nil {
			t.Error(err)
		}
		if n := s.PoolForTest().WaitCount; n != 0 {
			t.Errorf("%d operations waited in the pool, which opens a connection for them that Close does not wait for", n)
		}
	})
}

func TestACanceledReadGivesItsConnectionBackBeforeItEnds(t *testing.T) {
	t.Parallel()
	s, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for range 200 {
		if err := s.ReadCanceledForTest(t.Context()); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if n := s.PoolForTest().InUse; n != 0 {
			t.Fatal("a canceled read ended while its connection was in use")
		}
	}
}

func TestAPanicInATransactionGivesItsConnectionBack(t *testing.T) {
	t.Parallel()
	s, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	func() {
		defer func() { _ = recover() }()
		_ = s.TxForTest(t.Context(), func(func(string) error) error { panic("in a transaction") })
	}()
	if n := s.PoolForTest().InUse; n != 0 {
		t.Fatal("a transaction that panicked kept the connection")
	}
}

func TestEachOfTwoClosesWaitsForTheConnection(t *testing.T) {
	t.Parallel()
	for range 3 {
		s, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		var closers sync.WaitGroup
		for range 4 {
			closers.Go(func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
				if n := s.PoolForTest().OpenConnections; n != 0 {
					t.Error("Close returned while the connection was open")
				}
			})
		}
		closers.Wait()
	}
}
