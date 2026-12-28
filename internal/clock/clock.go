// Package clock lets the hub and bridge wait without tests sleeping.
package clock

import "time"

// Clock tells the time and waits. Tests use fakes.Clock.
type Clock interface {
	Now() time.Time
	// After delivers the time once d has passed.
	After(d time.Duration) <-chan time.Time
}

// System is the real clock.
type System struct{}

func (System) Now() time.Time                         { return time.Now() }
func (System) After(d time.Duration) <-chan time.Time { return time.After(d) }
