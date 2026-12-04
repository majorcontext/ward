package sqlite_test

import (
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
				_, _ = s.Wants(t.Context())
				_, _ = s.HasMirror(t.Context(), "m")
			}
		}()
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		time.Sleep(50 * time.Millisecond) //lint:allow wallclock lets the users run before the close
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
