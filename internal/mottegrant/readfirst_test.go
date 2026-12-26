package mottegrant_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/ward/internal/mottegrant"
)

func TestReadFirstGivesBothQuestionsOneLimit(t *testing.T) {
	t.Parallel()
	var ends []time.Time
	_, _ = mottegrant.ReadFirst(t.Context(), time.Hour, "native:r", func(ctx context.Context, _ grant.Scope, _ string) (int, error) {
		end, _ := ctx.Deadline()
		ends = append(ends, end)
		return 0, &client.Error{Status: http.StatusForbidden, Code: api.CodeRepoForbidden, Message: "the scope of the grant does not allow this call"}
	})
	if len(ends) != 2 || ends[0].IsZero() || ends[0] != ends[1] {
		t.Fatalf("the questions end at %v, want one time for both", ends)
	}
}
