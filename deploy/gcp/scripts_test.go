package gcp

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// need skips a test on a machine without the programs. CI sets the variable, so it cannot skip there.
func need(t *testing.T, programs ...string) {
	t.Helper()
	for _, p := range programs {
		if _, err := exec.LookPath(p); err != nil {
			if os.Getenv("WARD_REQUIRE_SCRIPTS") != "" {
				t.Fatal(err)
			}
			t.Skip(err)
		}
	}
}

func program(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+text), 0o755); err != nil {
		t.Fatal(err)
	}
}

// round is what the watcher sees in one pass, and the calls that it must make in it.
type round struct {
	metrics string
	status  string
	start   int
	want    []string
}

const (
	get     = "GET"
	start   = "start"
	read    = "count_read"
	fresh   = "backup_fresh"
	waits   = "check_waits"
	events  = "events_read"
	copied  = "mirror_fresh"
	failure = "ERROR"
)

func TestWatchStartsTheRunnerOnlyWhenACheckWaitsAndTheVMIsStopped(t *testing.T) {
	t.Parallel()
	need(t, "bash", "curl")
	const one, none = "ward_checks_waiting 1\n", "ward_checks_waiting 0\n"
	for name, c := range map[string]struct {
		runner string
		rounds []round
		log    string
	}{
		"a wait starts it once": {"r", []round{
			{none, "TERMINATED", 200, []string{read}},
			{one, "TERMINATED", 200, []string{get, start, read, waits}},
			{one, "STAGING", 200, []string{get, read, waits}},
			{one, "RUNNING", 200, []string{get, read, waits}},
			{none, "TERMINATED", 200, []string{read}},
		}, "start 1 of the runner is accepted"},
		"a missing sample is unknown": {"r", []round{
			{"ward_other 1\n", "TERMINATED", 200, nil},
			{failure, "TERMINATED", 200, nil},
			{one, "RUNNING", 200, []string{get, read, waits}},
			{failure, "TERMINATED", 200, []string{waits}},
			{"ward_checks_waiting NaN\n", "TERMINATED", 200, []string{waits}},
		}, "ward_checks_waiting cannot be read"},
		"a stopping VM starts after it stopped": {"r", []round{
			{one, "STOPPING", 200, []string{get, read, waits}},
			{one, "STOPPING", 200, []string{get, read, waits}},
			{one, "TERMINATED", 200, []string{get, start, read, waits}},
		}, "the runner is STOPPING"},
		"an API error starts nothing": {"r", []round{
			{one, failure, 200, []string{get, read, waits}},
			{one, "TERMINATED", 200, []string{get, start, read, waits}},
		}, "the runner is UNKNOWN"},
		"a refused start is tried again": {"r", []round{
			{one, "TERMINATED", 403, []string{get, start, read, waits}},
			{one, "TERMINATED", 200, []string{get, start, read, waits}},
			{one, "TERMINATED", 200, []string{get, start, read, waits}},
		}, "start 1 of the runner is refused with 403: Quota 'N2_CPUS' exceeded."},
		"without a runner it only reports": {"", []round{
			{one, "TERMINATED", 200, []string{read, waits}},
		}, "check_waits: a check waits"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, log := watch(t, c.runner, "0", "", c.rounds)
			for i, r := range c.rounds {
				if !slices.Equal(got[i], r.want) {
					t.Errorf("round %d: calls %v, want %v", i, got[i], r.want)
				}
			}
			if !strings.Contains(log, c.log) {
				t.Errorf("the log misses %q:\n%s", c.log, log)
			}
		})
	}
}

func TestWatchPausesAfterAStart(t *testing.T) {
	t.Parallel()
	need(t, "bash", "curl")
	stopped := round{"ward_checks_waiting 1\n", "TERMINATED", 503, nil}
	got, _ := watch(t, "r", "1000", "", slices.Repeat([]round{stopped}, 10))
	if n := strings.Count(fmt.Sprint(got), start); n != 1 {
		t.Fatalf("%d starts in the pause, want 1: %v", n, got)
	}
}

func TestWatchSaysThatTheBackupIsFreshOnlyFor26Hours(t *testing.T) {
	t.Parallel()
	need(t, "bash", "curl")
	idle := []round{{"ward_checks_waiting 0\n", "", 0, nil}}
	ago := func(d time.Duration) string { return fmt.Sprintln(time.Now().Add(-d).Unix()) }
	for backup, want := range map[string]bool{"": false, "x\n": false, ago(26*time.Hour + time.Minute): false, ago(26*time.Hour - time.Minute): true} {
		if got, _ := watch(t, "r", "0", backup, idle); slices.Contains(got[0], fresh) != want {
			t.Errorf("last backup %q: calls %v, want %s: %v", backup, got[0], fresh, want)
		}
	}
}

func TestWatchSaysThatTheMirrorsAreFreshOnlyBelowTheirLimits(t *testing.T) {
	t.Parallel()
	need(t, "bash", "curl")
	const readAge, changeAge = "ward_mirror_read_age_seconds ", "ward_mirror_change_age_seconds "
	rounds := []round{
		{readAge + "0\n" + changeAge + "0\n", "", 0, []string{events, copied}},
		{readAge + "59.9\n" + changeAge + "1499.5\n", "", 0, []string{events, copied}},
		{readAge + "9.5e-05\n", "", 0, []string{events}},
		{readAge + "60\n" + changeAge + "1500\n", "", 0, nil},
		{readAge + "1.5e+06\n" + changeAge + "NaN\n", "", 0, nil},
		{failure, "", 0, nil},
	}
	got, log := watch(t, "", "0", "", rounds)
	if !strings.Contains(log, "mirror_fresh: the oldest change waits for its mirror since 0 seconds") {
		t.Errorf("the log does not say that no change waits:\n%s", log)
	}
	for i, r := range rounds {
		if !slices.Equal(got[i], r.want) {
			t.Errorf("round %d: calls %v, want %v", i, got[i], r.want)
		}
	}
}

// watch runs the script until each round had its turn. A request of /metrics begins the next round, so no clock is needed.
func watch(t *testing.T, runner, pause, backup string, rounds []round) ([][]string, string) {
	t.Helper()
	var mu sync.Mutex
	calls := make([][]string, len(rounds))
	now, done := -1, make(chan struct{})
	const instance = "/compute/v1/projects/p/zones/z/instances/r"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/metrics" {
			if now++; now == len(rounds) {
				close(done)
			}
			if now >= len(rounds) || rounds[now].metrics == failure {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, "# TYPE ward_checks_waiting gauge\n"+rounds[now].metrics)
			return
		}
		if now >= len(rounds) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/computeMetadata/") {
			if r.Header.Get("Metadata-Flavor") != "Google" {
				w.WriteHeader(http.StatusForbidden)
			}
			_, _ = io.WriteString(w, `{"access_token":"TOKEN","expires_in":3599,"token_type":"Bearer"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer TOKEN" {
			t.Errorf("%s without the token", r.URL.Path)
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + instance:
			calls[now] = append(calls[now], get)
			if rounds[now].status == failure {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = fmt.Fprintf(w, "{\n  \"status\": %q\n}\n", rounds[now].status)
		case "POST " + instance + "/start":
			calls[now] = append(calls[now], start)
			w.WriteHeader(rounds[now].start)
			_, _ = io.WriteString(w, "{\n  \"error\": {\n    \"message\": \"Quota 'N2_CPUS' exceeded.\"\n  }\n}\n")
		case "POST /v2/entries:write":
			var in struct {
				LogName string
				Entries []struct {
					JSONPayload struct{ Event, Message string }
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.LogName != "projects/p/logs/ward" || len(in.Entries) != 1 {
				t.Errorf("log entry %+v: %v", in, err)
				return
			}
			calls[now] = append(calls[now], in.Entries[0].JSONPayload.Event)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "last-backup"), []byte(backup), 0o600); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(state, "log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "tofu/files/server/watch.sh")
	cmd.Env = append(os.Environ(), "PROJECT=p", "ZONE=z", "NAME=ward", "RUNNER="+runner, "LIB=tofu/files/server/lib.sh", "no_proxy=*",
		"METRICS_URL="+srv.URL+"/metrics", "COMPUTE_URL="+srv.URL, "METADATA_URL="+srv.URL, "LOGGING_URL="+srv.URL,
		"INTERVAL=0", "MINUTE=0", "LONG=0", "PAUSE="+pause, "STATE="+state)
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	select {
	case <-done:
		_ = cmd.Process.Kill()
		<-exited
	case <-exited:
		t.Error("the watcher ended")
	}
	text, _ := os.ReadFile(log.Name())
	mu.Lock()
	defer mu.Unlock()
	return calls, string(text)
}

func TestIdleCountsTenMinutesWithoutADirectoryAndAContainer(t *testing.T) {
	t.Parallel()
	idleRounds(t, "", 50+120)
}

func TestIdleRestartsAfterWorkInTheLastInterval(t *testing.T) {
	t.Parallel()
	idleRounds(t, `case $round in
  170) mkdir "$WORK/check-2" ;;
  171) rmdir "$WORK/check-2" ;;
esac`, 171+120)
}

func TestIdleStopsNewPollsBeforeWaitingForReaders(t *testing.T) {
	t.Parallel()
	idleRounds(t, `if [ "$round" = 170 ]; then
  exec 7< "$DIR/leases" 8< "$DIR/leases"
  flock -sn 7
  flock -sn 8
  flock() {
    if [ "$1" = -x ]; then
      command flock -x "$2" 7<&- 8<&- &
      waiter=$!
      for ((i=0;i<100;i++)); do
        exec 7<&-
        [ ! -e "$DIR/closed" ] || break
        exec 7< "$DIR/leases"
        command flock -sn 7
        exec 8<&-
        exec 8< "$DIR/leases"
        command flock -sn 8
      done
      exec 8<&- 7<&-
      wait "$waiter"
      [ "$i" -lt 100 ] || { echo "200 polls overtook shutdown"; exit 1; }
    else
      command flock "$@"
    fi
  }
fi`, 50+120)
}

func TestIdleStartsBeforeTheFirstPoll(t *testing.T) {
	t.Parallel()
	idleClock(t, `rm "$DIR/leases"`, `if [ "$round" = 3 ]; then touch "$DIR/leases"; fi`, 50+120)
}

func idleRounds(t *testing.T, extra string, want int) {
	t.Helper()
	idleClock(t, "", extra, want)
}

func idleClock(t *testing.T, start, extra string, want int) {
	t.Helper()
	need(t, "bash", "timeout", "flock")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "leases"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(filepath.Join(work, "check-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Each sleep ends one round of 5 seconds. For 30 rounds a tree is fetched and no container runs, then a container runs for 20.
	program(t, dir, "clock", start+`
round=0
sleep() {
  [ "$1" = 5 ] || exit 1
  round=$((round+1))
  echo >> "$DIR/rounds"
  [ "$round" -ne 30 ] || rm -r "$WORK/check-1"
  `+extra+`
}
timeout() {
  [ "$*" = "20 docker ps --quiet --filter name=ward-check-" ] || exit 1
  [ "$round" -ge 50 ] || echo 0123456789ab
}
`)
	cmd := exec.Command("bash", "tofu/files/runner/idle.sh")
	cmd.Env = append(os.Environ(), "DIR="+dir, "WORK="+work, "WARD_RUNNER_IDLE_DIR="+dir, "BASH_ENV="+filepath.Join(dir, "clock"))
	outMessage, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, outMessage)
	}
	if start != "" && bytes.Count(outMessage, []byte("idle shutdown needs")) != 1 {
		t.Fatalf("want one startup message, got %s", outMessage)
	}
	rounds, _ := os.ReadFile(filepath.Join(dir, "rounds"))
	if n := strings.Count(string(rounds), "\n"); n != want {
		t.Fatalf("the VM stops after %d rounds of 5 seconds, want %d", n, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "closed")); err != nil {
		t.Fatalf("lease admission still open: %v", err)
	}
}

func TestBackupCopiesCommittedRowsOfAnOpenDatabaseAndRefusesADamagedOne(t *testing.T) {
	t.Parallel()
	need(t, "python3", "gzip")
	dir := t.TempDir()
	source := filepath.Join(dir, "state.db")
	db, err := sql.Open("sqlite", "file:"+source+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	backup := func(target string) ([]byte, error) {
		return exec.Command("python3", "-I", "tofu/files/server/backup.py", source, filepath.Join(dir, target)).CombinedOutput()
	}
	if _, err := db.Exec("CREATE TABLE schema_migrations(version INTEGER); CREATE TABLE t(v TEXT)"); err != nil {
		t.Fatal(err)
	}
	if out, err := backup("empty.db"); err == nil {
		t.Fatalf("a file without a schema version passed: %s", out)
	}
	if _, err := db.Exec("INSERT INTO schema_migrations VALUES(1); INSERT INTO t VALUES('committed')"); err != nil {
		t.Fatal(err)
	}
	if out, err := backup("copy.db"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := exec.Command("gzip", "-d", "-c", filepath.Join(dir, "copy.db.gz")).Output(); err != nil || !strings.HasPrefix(string(out), "SQLite format 3") {
		t.Fatalf("the compressed copy is no database: %v", err)
	}
	restored, err := sql.Open("sqlite", filepath.Join(dir, "copy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	var v string
	if err := restored.QueryRow("SELECT v FROM t").Scan(&v); err != nil || v != "committed" {
		t.Fatalf("restored %q, %v: the row was in the side file only", v, err)
	}
}

func TestStateDiskIsFormattedOnlyWhenItReadsAsZeros(t *testing.T) {
	t.Parallel()
	need(t, "bash", "blkid", "mkfs.ext4", "e2fsck")
	const size, large = 32<<20 + 512, 1<<30 + 512
	for name, c := range map[string]struct {
		size  int64
		ext4  bool
		write map[int64]string
		exit  int
	}{
		"new disk":                             {size, false, nil, 0},
		"file system":                          {size, true, nil, 0},
		"primary superblock without its magic": {size, true, map[int64]string{1024 + 56: "\x00\x00"}, 1},
		"data in the last byte":                {large, false, map[int64]string{large - 1: "x"}, 1},
		"read error":                           {0, false, nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			disk := filepath.Join(dir, "disk")
			if c.size == 0 {
				if err := os.Mkdir(disk, 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				f, err := os.Create(disk)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(f.Truncate(c.size), f.Close()); err != nil {
					t.Fatal(err)
				}
			}
			if c.ext4 {
				if out, err := exec.Command("mkfs.ext4", "-q", disk).CombinedOutput(); err != nil {
					t.Fatalf("%v %s", err, out)
				}
			}
			for at, text := range c.write {
				f, err := os.OpenFile(disk, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteAt([]byte(text), at)
				if err := errors.Join(err, f.Close()); err != nil {
					t.Fatal(err)
				}
			}
			start := func() []byte {
				text := make([]byte, 4096)
				if f, err := os.Open(disk); err == nil {
					_, _ = f.Read(text)
					_ = f.Close()
				}
				return text
			}
			before := start()
			program(t, dir, "mountpoint", "exit 1")
			program(t, dir, "mount", "")
			program(t, dir, "resize2fs", "")
			cmd := exec.Command("bash", "tofu/files/server/state-disk.sh")
			cmd.Env = append(os.Environ(), "DEVICE="+disk, "STATE="+filepath.Join(dir, "state"), "PATH="+dir+":"+os.Getenv("PATH"))
			out, _ := cmd.CombinedOutput()
			after := start()
			if got := cmd.ProcessState.ExitCode(); got != c.exit {
				t.Fatalf("exit %d, want %d: %s", got, c.exit, out)
			}
			// The ID of the file system, because e2fsck writes the time of its check.
			id := func(disk []byte) string { return string(disk[1024+104 : 1024+120]) }
			if c.exit != 0 && !bytes.Equal(before, after) || c.exit == 0 && (id(before) == id(after)) != c.ext4 {
				t.Fatalf("the disk is not what it was, or it was not formatted: %s", out)
			}
		})
	}
}

func TestRestoreThatLostItsPowerNeverEndsInAnEmptyState(t *testing.T) {
	t.Parallel()
	need(t, "bash", "gzip")
	const live, a, b = "live", "20260101T000000Z", "20260102T000000Z"
	setup := func(t *testing.T) (dir string, run func(stamp string, die int) (string, error), state func() string) {
		dir = t.TempDir()
		for name, text := range map[string]string{"ward/state.db": live, "ward/clone": "x", "last-backup": "1"} {
			file := filepath.Join(dir, "disk", name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(text), 0o600)); err != nil {
				t.Fatal(err)
			}
		}
		// Each command that changes the disk counts its call. The script dies before the call number DIE.
		program(t, dir, "lib.sh", `log() { echo "$*" >&2; }
outside() { shift; "$@"; }
calls=0
step() { calls=$((calls + 1)); [ "$calls" -ne "$DIE" ] || kill -9 $$; }
mv() { step; command mv "$@"; }
rm() { step; command rm "$@"; }
sync() { step; }
chown() { :; }
install() { mkdir "${@: -1}"; }
`)
		for _, stamp := range []string{a, b} {
			var packed bytes.Buffer
			w := gzip.NewWriter(&packed)
			_, err := io.WriteString(w, stamp)
			err = errors.Join(err, w.Close(), os.MkdirAll(filepath.Join(dir, "state"), 0o755), os.MkdirAll(filepath.Join(dir, "complete"), 0o755),
				os.WriteFile(filepath.Join(dir, "state", stamp+".db.gz"), packed.Bytes(), 0o600),
				os.WriteFile(filepath.Join(dir, "complete", stamp), fmt.Appendf(nil, "%x  -\n", sha256.Sum256(packed.Bytes())), 0o600))
			if err != nil {
				t.Fatal(err)
			}
		}
		return dir, func(stamp string, die int) (string, error) {
				cmd := exec.Command("bash", "tofu/files/server/restore.sh")
				cmd.Env = append(os.Environ(), "STATE="+filepath.Join(dir, "disk"), "LIB="+filepath.Join(dir, "lib.sh"),
					"OUTSIDE="+dir, "RESTORE="+stamp, fmt.Sprint("DIE=", die))
				out, err := cmd.CombinedOutput()
				return string(out), err
			}, func() string {
				text, _ := os.ReadFile(filepath.Join(dir, "disk/ward/state.db"))
				return string(text)
			}
	}
	for then, want := range map[string][]string{a: {a}, "": {live, a}, b: {b}} {
		t.Run("then "+then, func(t *testing.T) {
			t.Parallel()
			for die, ended := 1, false; !ended; die++ {
				dir, run, state := setup(t)
				_, err := run(a, die)
				ended = err == nil
				if out, err := run(then, 0); err != nil || !slices.Contains(want, state()) {
					t.Fatalf("power lost before call %d: the state is %q, want one of %q: %v\n%s", die, state(), want, err, out)
				}
				kept := state() == live
				old, _ := filepath.Glob(filepath.Join(dir, "disk/before-*/*"))
				for _, file := range old {
					text, _ := os.ReadFile(file)
					kept = kept || string(text) == live
					if filepath.Base(file) != "state.db" {
						t.Errorf("call %d: %s stays", die, file)
					}
				}
				if !kept {
					t.Fatalf("power lost before call %d: the state from before the restore is gone", die)
				}
				left, _ := filepath.Glob(filepath.Join(dir, "disk/*"))
				for _, file := range left {
					if n := filepath.Base(file); n == "switch" || n == "restore" || n == "last-backup" && state() != live {
						t.Errorf("call %d: %s stays", die, n)
					}
				}
				if die > 40 {
					t.Fatal("the restore does not end")
				}
			}
		})
	}
	t.Run("a copy that differs from its mark", func(t *testing.T) {
		t.Parallel()
		dir, run, state := setup(t)
		mark, _ := os.ReadFile(filepath.Join(dir, "complete", b))
		if err := os.WriteFile(filepath.Join(dir, "complete", a), mark, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := run(a, 0); err == nil || state() != live {
			t.Fatalf("the state is %q, %v\n%s", state(), err, out)
		}
	})
}

func TestBackupMarksOnlyACompleteCopyAndRestorePutsItBackOnce(t *testing.T) {
	t.Parallel()
	need(t, "bash", "curl", "python3")
	for name, c := range map[string]struct {
		lib     string
		damaged bool
	}{"good upload": {"lib.sh", false}, "damaged upload": {"lib.sh", true}, "good upload in the project": {"inside.sh", false}, "damaged upload in the project": {"inside.sh", true}} {
		damaged := c.damaged
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			state := filepath.Join(dir, "disk", "ward")
			if err := os.MkdirAll(state, 0o755); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", filepath.Join(state, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("PRAGMA journal_mode=WAL; CREATE TABLE schema_migrations(version INTEGER); INSERT INTO schema_migrations VALUES(1)"); err != nil {
				t.Fatal(err)
			}
			program(t, dir, "mountpoint", "")
			program(t, dir, "chown", "")
			program(t, dir, "install", `mkdir -p "${@: -1}"`)
			// The engine of this test runs the program of the image on the host, with the paths of the volumes.
			program(t, dir, "docker", `[ "$1" = run ] || exit 0
while [ "$1" != IMAGE ]; do
  [ "$1" != --volume ] || { v=${2%:ro}; from+=("${v#*:}"); to+=("${v%%:*}"); }
  shift
done
shift
args=()
for a; do
  for i in "${!from[@]}"; do [[ $a != "${from[i]}"* ]] || { a=${to[i]}${a#"${from[i]}"}; break; }; done
  args+=("${a/#outside:/$DIR/}")
done
set -- "${args[@]}"
case $1 in
  python3) exec "$@" ;;
  copyto) mkdir -p "${3%/*}"; cp "$2" "$3"; [ -z "$DAMAGED" ] || echo x >> "$3" ;;
  cat) cat "$2" ;;
  rcat) mkdir -p "${2%/*}"; cat > "$2" ;;
esac
`)
			events := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/projects/p/secrets/ward-backup-key/versions/latest:access":
					if c.lib == "inside.sh" {
						t.Error("a backup in the project has no key to read")
					}
					_, _ = io.WriteString(w, `{"name": "x", "payload": {"data": "S0VZ"}}`)
				case "/v2/entries:write":
					body, _ := io.ReadAll(r.Body)
					events <- string(body)
				default:
					_, _ = io.WriteString(w, `{"access_token":"TOKEN"}`)
				}
			}))
			defer srv.Close()
			env := append(os.Environ(), "DIR="+dir, "PATH="+dir+":"+os.Getenv("PATH"), "STATE="+filepath.Join(dir, "disk"), "RUN="+dir,
				"LIB=tofu/files/server/"+c.lib, "BACKUP=tofu/files/server/backup.py", "PROJECT=p", "NAME=ward", "OUTSIDE=outside:bucket/ward",
				"PYTHON_IMAGE=IMAGE", "RCLONE_IMAGE=IMAGE", "no_proxy=*", "METADATA_URL="+srv.URL, "SECRETS_URL="+srv.URL, "LOGGING_URL="+srv.URL)
			if damaged {
				env = append(env, "DAMAGED=yes")
			}
			run := func(script string, more ...string) (string, error) {
				cmd := exec.Command("bash", "tofu/files/server/"+script)
				cmd.Env = append(slices.Clone(env), more...)
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			out, err := run("backup.sh")
			_ = db.Close()
			copies, _ := filepath.Glob(filepath.Join(dir, "bucket/ward/state/*.db.gz"))
			marks, _ := filepath.Glob(filepath.Join(dir, "bucket/ward/complete/*"))
			if len(copies) != 1 || (len(marks) == 0) != damaged || (err != nil) != damaged || (len(events) == 0) != damaged {
				t.Fatalf("copies %v, marks %v, %d events, %v\n%s", copies, marks, len(events), err, out)
			}

			if _, err := os.Stat(filepath.Join(dir, "disk/last-backup")); (err != nil) != damaged {
				t.Fatalf("the time of the last backup: %v", err)
			}

			stamp := strings.TrimSuffix(filepath.Base(copies[0]), ".db.gz")
			versions := func() (n int) {
				now, err := sql.Open("sqlite", filepath.Join(state, "state.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = now.Close() }()
				if err := now.QueryRow("SELECT count(*) FROM schema_migrations").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			for _, step := range []struct {
				restore string
				want    int
			}{{"", 2}, {stamp, 1}, {stamp, 2}, {"", 2}, {stamp, 1}} {
				if n := versions(); n == 1 {
					now, _ := sql.Open("sqlite", filepath.Join(state, "state.db"))
					_, err := now.Exec("INSERT INTO schema_migrations VALUES(2)")
					if err := errors.Join(err, now.Close()); err != nil {
						t.Fatal(err)
					}
				}
				out, err := run("restore.sh", "RESTORE="+step.restore)
				if damaged {
					if step.restore != "" && err == nil {
						t.Fatalf("a backup with no mark was restored:\n%s", out)
					}
					step.want = 2
				} else if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				if n := versions(); n != step.want {
					t.Fatalf("after RESTORE=%q the state has %d rows, want %d\n%s", step.restore, n, step.want, out)
				}
			}
			if old, _ := filepath.Glob(filepath.Join(dir, "disk/before-*/state.db")); (len(old) == 0) != damaged {
				t.Fatalf("the state from before the restore: %v", old)
			}
		})
	}
}
