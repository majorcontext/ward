package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"go.majorcontext.com/ward/runnerproto"
)

const (
	pollRetryMax = 30 * time.Second
	renewDivisor = 3
	grantRefresh = 15 * time.Second
	grantTries   = 3
)

type GrantFunc = func(ctx context.Context) (string, error)

var errLeaseEnded = errors.New("the lease ended")

type leaseGrant struct {
	r       *Runner
	leaseID string
	lease   context.Context
	mu      sync.Mutex
	grant   string
	exp     time.Time
}

func (g *leaseGrant) get(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lease.Err() != nil {
		g.grant = ""
		return "", errLeaseEnded
	}
	if g.grant != "" && g.r.o.Clock.Now().Before(g.exp.Add(-grantRefresh)) {
		return g.grant, nil
	}
	g.grant = ""
	var err error
	for try := range grantTries {
		if try > 0 {
			select {
			case <-g.r.o.Clock.After(time.Second << (try - 1)):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		var tok string
		if tok, err = g.r.o.RunnerToken(g.r.o.Clock.Now().Add(tokenLife)); err != nil {
			return "", err
		}
		var out runnerproto.Grant
		out, err = runnerproto.FetchGrant(ctx, g.r.o.HTTP, g.r.o.WardURL, tok, g.leaseID)
		var se *runnerproto.StatusError
		switch {
		case err == nil:
			g.grant, g.exp = out.Grant, time.Unix(out.Exp, 0)
			return g.grant, nil
		case errors.As(err, &se) && se.Final(), ctx.Err() != nil:
			return "", err
		}
	}
	return "", err
}

// Pull polls ward for leases until ctx ends. It holds at most Concurrency leases. It dials out only, so the runner needs
// no inbound network. Each lease runs one check, and the runner renews the lease until the check ends.
func (r *Runner) Pull(ctx context.Context) {
	failures := 0
	for ctx.Err() == nil {
		select {
		case r.slot <- struct{}{}:
		case <-ctx.Done():
			return
		}
		// A lease that waits at ward costs nothing. A check that starts now fails for want of room.
		for why, logged := r.short(), ""; why != ""; why = r.short() {
			if why != logged {
				r.o.Log.Warn("no lease taken", "reason", why)
				logged = why
			}
			if !r.wait(ctx, DiskEvery) {
				return
			}
			if r.short() == "" {
				r.o.Log.Info("the disk has room again")
			}
		}
		guard, err := lockPoll(r.o.IdleDir)
		if err != nil {
			<-r.slot
			r.o.Log.Warn("lease admission paused", "error", err)
			if !r.wait(ctx, time.Second) {
				return
			}
			continue
		}
		lease, err := r.poll(ctx)
		if err != nil || lease == nil {
			if guard != nil {
				guard.Close()
			}
			<-r.slot
			if err == nil {
				failures = 0
				continue
			}
			failures++
			r.o.Log.Warn("lease poll failed", "attempt", failures, "error", err.Error())
			select {
			case <-r.o.Clock.After(min(time.Second<<min(failures, 5), pollRetryMax)):
			case <-ctx.Done():
			}
			continue
		}
		failures = 0
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			defer func() { <-r.slot }()
			if guard != nil {
				defer guard.Close()
			}
			r.runLease(ctx, *lease)
			if guard != nil {
				if _, err := guard.WriteString("."); err != nil {
					r.o.Log.Error("cannot record lease completion", "error", err)
				}
			}
		}()
	}
}

// A poll can return a lease before a work directory exists. Keep the lock through result delivery.
func lockPoll(dir string) (*os.File, error) {
	if dir == "" {
		return nil, nil
	}
	if err := admission(dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "leases"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err == nil {
		if err = admission(dir); err == nil {
			return f, nil
		}
	}
	f.Close()
	return nil, err
}

func admission(dir string) error {
	_, err := os.Stat(filepath.Join(dir, "closed"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		return errors.New("runner is shutting down")
	}
	return err
}

func (r *Runner) poll(ctx context.Context) (*runnerproto.Lease, error) {
	tok, err := r.o.RunnerToken(r.o.Clock.Now().Add(tokenLife))
	if err != nil {
		return nil, err
	}
	return runnerproto.PollLease(ctx, r.o.HTTP, r.o.WardURL, tok, r.o.Sandbox.Isolation())
}

// runLease runs the check of a lease and renews the lease meanwhile. It cancels the check when ward ends the lease.
func (r *Runner) runLease(ctx context.Context, l runnerproto.Lease) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		every := time.Duration(l.TTLSeconds) * time.Second / renewDivisor
		for {
			select {
			case <-r.o.Clock.After(every):
			case <-runCtx.Done():
				return
			}
			tok, err := r.o.RunnerToken(r.o.Clock.Now().Add(tokenLife))
			if err == nil {
				_, err = runnerproto.RenewLease(runCtx, r.o.HTTP, r.o.WardURL, tok, l.LeaseID)
			}
			var se *runnerproto.StatusError
			if errors.As(err, &se) && se.Final() {
				r.o.Log.Warn("lease lost", "request_id", l.Request.RequestID, "status", se.Code)
				cancel()
				return
			}
			if err != nil && runCtx.Err() == nil {
				r.o.Log.Warn("lease not renewed", "request_id", l.Request.RequestID, "error", err.Error())
			}
		}
	}()
	var left leftovers
	r.disk.add(&left)
	defer r.disk.drop(&left)
	r.execute(runCtx, l, (&leaseGrant{r: r, leaseID: l.LeaseID, lease: runCtx}).get, &left)
	cancel()
	<-renewed
	left.removal.Wait()
	left.remove(r.o.Log)
}
