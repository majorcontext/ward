package gitbin

import (
	"strings"

	"github.com/majorcontext/ward/internal/gitremote"
)

var (
	authText        = []string{"authentication failed", "could not read username", "could not read password", "returned error: 401", "returned error: 403"}
	unreachableText = []string{"could not resolve host", "failed to connect", "connection refused", "timed out", "unable to access", "couldn't connect", "connection reset", "empty reply", "ssl"}
	rejectedText    = []string{"remote rejected"}
	transportText   = []string{"unable to access", "could not resolve host", "failed to connect", "connection", "returned error", "remote error",
		"not our ref", "rpc failed", "early eof", "authentication failed", "could not read", "timed out", "unexpected disconnect", "the remote end hung up"}
)

func hasAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func Fail(stderr string, err error, timedOut bool) *gitremote.Error {
	s := strings.ToLower(stderr)
	e := &gitremote.Error{Stderr: stderr, Err: err, Transport: timedOut || hasAny(s, transportText)}
	switch {
	case timedOut:
		e.Kind = gitremote.KindUnreachable
	case hasAny(s, authText):
		e.Kind = gitremote.KindAuth
	case hasAny(s, unreachableText):
		e.Kind = gitremote.KindUnreachable
	case hasAny(s, rejectedText):
		e.Kind = gitremote.KindRejected
	}
	return e
}
