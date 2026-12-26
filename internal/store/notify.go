package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// Up to v1.7.0 corex kept a record of each doorbell it sent, beside the
// gateway's state: notifications/<sha256(event id)>.json. Nothing writes one
// any more; they are read so that an event of before is not told again
// (Notification).

func (p Paths) notifications() string { return filepath.Join(p.Extensions(), "notifications") }

// Notification is the doorbell an older version sent for one event: the
// request (the ref, and the --hub and --personal it was narrowed by, empty
// when not given), and the personal agent, session, and message it reached.
type Notification struct {
	EventID   string      `json:"event_id"`
	Ref       string      `json:"ref"`
	Hub       string      `json:"hub,omitempty"`      // symlink-resolved
	Personal  core.Handle `json:"personal,omitempty"` // as asked, not the one reached
	Handle    core.Handle `json:"handle"`
	SessionID string      `json:"session_id"`
	MessageID string      `json:"message_id"`
	At        time.Time   `json:"at"`
}

// The file is named by a hash of the event id: the producer chooses the id,
// so it never becomes a path.
func (s Store) notificationPath(eventID string) string {
	sum := sha256.Sum256([]byte(eventID))
	return filepath.Join(s.P.notifications(), hex.EncodeToString(sum[:])+".json")
}

// LockNotify serialises what tells the user or a personal agent of a Hub
// inbox entry, so two runs for one entry never both ring or show it.
func (s Store) LockNotify(ctx context.Context) (func(), error) {
	return fsutil.Flock(ctx, filepath.Join(s.P.Extensions(), "notifications.lock"))
}

// Notification finds the doorbell an older version sent for eventID; ok is
// false when none was. An unreadable record is an error: treating it as absent
// would tell the event twice.
func (s Store) Notification(eventID string) (n Notification, ok bool, err error) {
	path := s.notificationPath(eventID)
	ok, err = readJSON(path, &n)
	if err != nil || !ok {
		return Notification{}, false, err
	}
	if n.EventID != eventID {
		return Notification{}, false, fmt.Errorf("%s records event %q, not %q", path, n.EventID, eventID)
	}
	return n, true, nil
}
