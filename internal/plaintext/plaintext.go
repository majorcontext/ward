// Package plaintext makes text of a check or of a server safe for a terminal and for a log.
package plaintext

import (
	"io"
	"regexp"
	"strings"
	"unicode"
)

// sequence matches the terminal sequences that set a color, move the cursor or set a title. Clean drops them whole, so that
// their parameters do not stay in the text.
var sequence = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|[\\]PX^_][^\x07\x1b]*(?:\x07|\x1b\\\\)|[ -/]*[0-Z\\\\^-~])")

var newlines = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// Clean returns s as UTF-8 with no control character but the tab and the line feed, and with no character that changes the
// direction of the text. A carriage return becomes a line feed, so that no text hides the text before it.
func Clean(s string) string {
	s = sequence.ReplaceAllString(strings.ToValidUTF8(s, "\uFFFD"), "")
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, newlines.Replace(s))
}

// Writer returns a writer that cleans each write on its own. Every write must hold whole characters.
func Writer(w io.Writer) io.Writer { return writer{w} }

type writer struct{ w io.Writer }

func (w writer) Write(p []byte) (int, error) {
	if _, err := io.WriteString(w.w, Clean(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}
