package core

import (
	"fmt"
	"regexp"
	"strings"
)

// endpointIDRe is the shape of an endpoint id: a handle's.
var endpointIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Seat names who acts in the control plane of a Hub: the user's own shell,
// a personal agent adopted in a Rex pane, or a Hub's registered endpoint (a
// channel, a program the user runs that is no Rex pane). It is one string,
// so it is kept as written in the records that name an owner or a sender: a
// pane seat as "pane:<handle>", a channel seat as "channel:<id>", the user as
// "user".
//
// A seat says who a record names, never what a caller may do: that is
// Authorize, derived from the resolved Operator and the target.
type Seat string

// The user's own seat: the bare shell, the only one that changes the user's
// settings (cli.TierUser).
const UserSeat Seat = "user"

// PaneSeat is the seat of a personal agent adopted in a Rex pane.
func PaneSeat(h Handle) Seat { return Seat("pane:" + string(h)) }

// ChannelSeat is the seat of a Hub's registered endpoint.
func ChannelSeat(id string) Seat { return Seat("channel:" + id) }

// Kind is the kind of a seat: "pane", "channel", or "user".
func (s Seat) Kind() string {
	if s == UserSeat {
		return "user"
	}
	kind, _, _ := strings.Cut(string(s), ":")
	return kind
}

// PaneHandle is the handle a pane seat names; "" for any other seat.
func (s Seat) PaneHandle() Handle {
	if s.Kind() != "pane" {
		return ""
	}
	_, h, _ := strings.Cut(string(s), ":")
	return Handle(h)
}

// ChannelID is the endpoint id a channel seat names; "" for any other seat.
func (s Seat) ChannelID() string {
	if s.Kind() != "channel" {
		return ""
	}
	_, id, _ := strings.Cut(string(s), ":")
	return id
}

// Valid reports whether s is a seat a record may hold: the user, a pane seat
// with a handle's shape, or a channel seat with an endpoint id's shape.
func (s Seat) Valid() bool {
	switch s.Kind() {
	case "user":
		return s == UserSeat
	case "pane":
		return handleRe.MatchString(string(s.PaneHandle()))
	case "channel":
		return endpointIDRe.MatchString(s.ChannelID())
	}
	return false
}

// ParseSeat reads a seat written as "user", "pane:<handle>", or
// "channel:<id>".
func ParseSeat(s string) (Seat, error) {
	seat := Seat(s)
	if !seat.Valid() {
		return "", fmt.Errorf("invalid seat %q: want user, pane:<handle>, or channel:<id>", s)
	}
	return seat, nil
}
