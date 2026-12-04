package mirror

import (
	"errors"
	"regexp"
)

var urlRE = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://\S+`)

// Sanitize returns the text of err without a URL, which could hold user information or a token.
func Sanitize(err error) string {
	if err == nil {
		return ""
	}
	var ge *gitError
	if errors.As(err, &ge) {
		return failureText[ClassLocal]
	}
	return urlRE.ReplaceAllString(err.Error(), "<url>")
}
