package sqlite_test

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/majorcontext/ward/internal/state/sqlite"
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
