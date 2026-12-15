package core

import (
	"fmt"
	"time"
)

// Attempt is one injector outcome and when it happened.
type Attempt struct {
	At time.Time `json:"at"`
	Outcome
}

// Ago is a compact duration: 40s, 23m, 5h, 2d.
func Ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
