package mirror

import (
	"errors"
	"strings"

	"github.com/majorcontext/ward/internal/gitremote"
)

type gitError = gitremote.Error

type gitCreds = gitremote.Cred

func classifyRemote(err error) Class {
	var ge *gitError
	if !errors.As(err, &ge) {
		return ClassLocal
	}
	s := strings.ToLower(ge.Stderr)
	has := func(subs ...string) bool {
		for _, sub := range subs {
			if strings.Contains(s, sub) {
				return true
			}
		}
		return false
	}
	switch {
	case ge.TimedOut:
		return ClassRemoteUnreachable
	case has("authentication failed", "could not read username", "could not read password", "returned error: 401", "returned error: 403"):
		return ClassRemoteAuth
	case has("could not resolve host", "failed to connect", "connection refused", "timed out", "unable to access", "couldn't connect", "connection reset", "empty reply", "ssl"):
		return ClassRemoteUnreachable
	case has("[remote rejected]", "remote rejected"):
		return ClassRemoteRejected
	}
	return ClassLocal
}

// TransportFailure reports whether a fetch from motte failed in the network or in motte, not in the clone.
func TransportFailure(err error) bool {
	var ge *gitError
	if !errors.As(err, &ge) {
		return false
	}
	if ge.TimedOut {
		return true
	}
	s := strings.ToLower(ge.Stderr)
	for _, sub := range []string{"unable to access", "could not resolve host", "failed to connect", "connection", "returned error", "remote error",
		"not our ref", "rpc failed", "early eof", "authentication failed", "could not read", "timed out", "unexpected disconnect", "the remote end hung up"} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

var failureText = map[Class]string{
	ClassMotte:             "the read or fetch from the source store failed",
	ClassRemoteUnreachable: "the remote did not answer",
	ClassRemoteAuth:        "the remote refused the credential",
	ClassRemoteRejected:    "the remote refused the ref update",
	ClassLocal:             "git or the local clone failed",
}

// LocalGitFailure reports whether err is a failure of git or of the clone that is neither the network nor the source nor the remote.
func LocalGitFailure(err error) bool {
	var ge *gitError
	return errors.As(err, &ge) && !TransportFailure(err) && classifyRemote(err) == ClassLocal
}
