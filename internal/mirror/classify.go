package mirror

import (
	"errors"

	"github.com/majorcontext/ward/internal/gitremote"
)

type gitError = gitremote.Error

type gitCreds = gitremote.Cred

func classifyRemote(err error) Class {
	var ge *gitError
	if !errors.As(err, &ge) {
		return ClassLocal
	}
	switch ge.Kind {
	case gitremote.KindUnreachable:
		return ClassRemoteUnreachable
	case gitremote.KindAuth:
		return ClassRemoteAuth
	case gitremote.KindRejected:
		return ClassRemoteRejected
	}
	return ClassLocal
}

// TransportFailure reports whether a fetch from motte failed in the network or in motte, not in the clone.
func TransportFailure(err error) bool {
	var ge *gitError
	return errors.As(err, &ge) && ge.Transport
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
