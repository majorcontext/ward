package home

import "testing"

func TestARepeatOfAPassedLandMayOmitTheHeadAndMayNotChangeIt(t *testing.T) {
	t.Parallel()
	first := Land{ID: "i", Repo: "r", Ref: "main", Branch: "b", Head: "h1"}
	for head, want := range map[string]bool{"": true, "h1": true, "h2": false} {
		again := first
		if again.Head = head; again.repeats(first) != want {
			t.Errorf("a repeat with the head %q repeats = %v, want %v", head, !want, want)
		}
	}
}
