package land

import (
	"context"
	"errors"

	"go.majorcontext.com/motte/client"

	"go.majorcontext.com/ward/internal/check"
)

// fileError is a problem with the check file. It fails the land with land_invalid.
type fileError struct{ msg string }

func (e fileError) Error() string { return e.msg }

// requiredChecks reads the check file at the commit tip with parse. A tip without the file has no required checks.
func requiredChecks(ctx context.Context, c *client.Client, repo, tip string, parse func([]byte) (check.File, error)) (check.File, error) {
	data, err := c.File(ctx, repo, tip, check.FilePath)
	if errors.Is(err, client.ErrPathNotFound) {
		return check.File{}, nil
	}
	if err != nil {
		return check.File{}, err
	}
	file, err := parse(data)
	if err != nil {
		return check.File{}, fileError{err.Error()}
	}
	return file, nil
}
