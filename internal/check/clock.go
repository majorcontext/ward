package check

import "time"

// Clock is the source of time and of waits.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// RealClock is the clock of the wall.
func RealClock() Clock { return realClock{} }

// PollEvery is the bound at which a long poll reads the store again.
const PollEvery = 500 * time.Millisecond
