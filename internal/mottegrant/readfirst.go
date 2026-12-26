package mottegrant

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"
)

// ErrNeedsOperator means that motte does not take a read grant for a read, and that the key of ward has no scope operator.
var ErrNeedsOperator = errors.New("motte takes no read grant for this read, and the key of ward lacks the scope operator")

// ReadFirst calls ask with the scope of a read grant of repo. It calls ask again, with the scope of an operator grant, only
// when motte is of a release that does not take a read grant there. limit bounds both calls together.
func ReadFirst[T any](ctx context.Context, limit time.Duration, repo string, ask func(ctx context.Context, scope grant.Scope, repo string) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	v, err := ask(ctx, grant.ScopeRead, repo)
	if !wrongScope(err) {
		return v, err
	}
	v, err = ask(ctx, grant.ScopeOperator, "")
	// motte answers 401 to a grant of a scope that its key may not sign.
	if errors.Is(err, client.ErrUnauthorized) || wrongScope(err) {
		err = errors.Join(ErrNeedsOperator, err)
	}
	return v, err
}

// wrongScope compares the message, because motte gives the same code for a repository that the grant does not name.
func wrongScope(err error) bool {
	var wire *client.Error
	return errors.As(err, &wire) && wire.Status == http.StatusForbidden && wire.Code == api.CodeRepoForbidden &&
		wire.Message == "the scope of the grant does not allow this call"
}
