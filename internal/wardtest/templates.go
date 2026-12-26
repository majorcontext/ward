package wardtest

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"testing"

	"go.majorcontext.com/motte/testserver"

	statesqlite "go.majorcontext.com/ward/internal/state/sqlite"
)

// askpassBin answers git like the ward binary does, but starts at once: compiling ward for a test costs more than the tests.
var askpassBin string

// bareTemplate is a bare repository that each remote copies. It is made once, because each test would otherwise start git
// for it.
var bareTemplate, WorkTemplate string

// startMotte runs a motte whose metadata and objects live in memory. A database file makes each query lock files and each
// commit sync them, and a bucket file is synced too: both cost more than the work.
func startMotte(t testing.TB, opts ...testserver.Option) *testserver.Server {
	t.Helper()
	return testserver.Start(t, append(opts, testserver.InMemory())...)
}

// sharedMotte is the motte of the tests that need no mirror.
var sharedMotte *testserver.Server

// mainTB lets testserver start a server for the whole package: it has no test to hold the cleanup.
type mainTB struct {
	testing.TB
}

func (mainTB) Helper() {}

func (mainTB) Cleanup(func()) {}

func (mainTB) Fatal(args ...any) { panic(fmt.Sprint(args...)) }

const askpassScript = `#!/bin/sh
case "$1" in
Username*) echo "$WARD_ASKPASS_USER" ;;
*) IFS= read -r secret <"$WARD_ASKPASS_FILE"; echo "$secret" ;;
esac
`

// stateTemplate is the migrated state database of ward that each harness copies.
var stateTemplate []byte

// memoryTemp points the temporary directories at memory when a gigabyte of it is free and a script can run there, so
// no commit of a database or a clone waits for a disk. The tests write scripts to their temporary directories.
func memoryTemp() {
	var st syscall.Statfs_t
	if syscall.Statfs("/dev/shm", &st) != nil || int64(st.Bavail)*int64(st.Bsize) < 1<<30 {
		return
	}
	dir, err := os.MkdirTemp("/dev/shm", "ward-probe")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	script := filepath.Join(dir, "probe")
	if os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755) == nil && exec.Command(script).Run() == nil {
		_ = os.Setenv("TMPDIR", "/dev/shm")
	}
}

// Main makes the templates and the shared motte, runs the tests and returns the exit code.
func Main(m *testing.M) int {
	memoryTemp()
	debug.SetGCPercent(400)
	dir, err := os.MkdirTemp("", "ward-askpass")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	bareTemplate, WorkTemplate = filepath.Join(dir, "bare.git"), filepath.Join(dir, "work")
	if err := os.Mkdir(WorkTemplate, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, args := range [][]string{{"init", "--bare", "-q", "--template=", bareTemplate}, {"-C", bareTemplate, "config", "http.receivepack", "true"}, {"init", "-q", "--template=", WorkTemplate}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			fmt.Fprintln(os.Stderr, "git", args, err, string(out))
			return 1
		}
	}
	if err := os.Mkdir(filepath.Join(bareTemplate, "hooks"), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	stateDB, err := statesqlite.Open(context.Background(), filepath.Join(dir, "state.tmpl"))
	if err != nil || stateDB.Close() != nil {
		fmt.Fprintln(os.Stderr, "migrate the state template", err)
		return 1
	}
	if stateTemplate, err = os.ReadFile(filepath.Join(dir, "state.tmpl")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	sharedMotte = startMotte(mainTB{})
	askpassBin = filepath.Join(dir, "askpass")
	if err := os.WriteFile(askpassBin, []byte(askpassScript), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// A test waits for leases, polls and git for a good part of its time, so two run for each processor. A larger crowd of
	// git processes makes every test slow.
	_ = flag.Set("test.parallel", strconv.Itoa(min(2*runtime.NumCPU(), 8)))
	code := m.Run()
	_ = os.RemoveAll(dir)
	return code
}
