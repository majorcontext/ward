// Package checkoutput keeps the output of checks outside the state file, because the state file is copied whole to each backup.
package checkoutput

import (
	"context"
	"errors"
	"time"
)

// MaxBytes is the most output that ward takes for one check.
const MaxBytes = 1 << 20

// Output is the end of what a check wrote. The omitted numbers count what is missing before Text.
type Output struct {
	Text         []byte
	OmittedBytes int64
	OmittedLines int64
}

// ErrNoRoom means that the text is larger than the whole budget, or that the disk has too little free space. The result of the check does not depend on it.
var ErrNoRoom = errors.New("checkoutput: no room for the output")

// Store keeps one output for each check request, up to a total size. Every method is safe for concurrent use.
type Store interface {
	// Put stores out for the request, in place of an earlier output of it. It deletes the oldest outputs of other requests until
	// the new one fits. It returns ErrNoRoom, and changes nothing, when it may not store the output.
	Put(ctx context.Context, requestID string, out Output) error
	// Get returns false when the store has no output for the request.
	Get(ctx context.Context, requestID string) (Output, bool, error)
	Has(ctx context.Context, requestID string) (bool, error)
	// Prune deletes the outputs that were stored before the given time and returns their number.
	Prune(ctx context.Context, before time.Time) (int64, error)
}
