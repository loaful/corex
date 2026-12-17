// Package delivery implements grant-bound git publication and idempotent
// delivery receipts.
package delivery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// Mode controls which refs an Allowance permits publishing to.
type Mode string

const (
	ModeNone    Mode = "none"
	ModePropose Mode = "propose"
	ModeLand    Mode = "land"
)

// Status is the observable outcome of a single Publish operation.
type Status string

const (
	StatusPublished   Status = "published"
	StatusAlreadyDone Status = "already_done"
	StatusRefused     Status = "refused"
	StatusConflict    Status = "conflict"
	StatusFailed      Status = "failed"
	StatusHeld        Status = "held"
)

// Allowance declares what one grant revision permits a publisher to push.
type Allowance struct {
	GrantSHA256 string   `json:"grant_sha256"`
	Revision    int      `json:"revision"`
	Mode        Mode     `json:"mode"`
	RefPrefix   string   `json:"ref_prefix"`
	Base        string   `json:"base"`
	OpenedBase  string   `json:"opened_base"`
	Preexisting []string `json:"preexisting"`
}

// LoadAllowance reads and strictly decodes an allowance JSON file. Unknown
// fields and trailing content are rejected so a typo cannot silently weaken
// policy checks.
func LoadAllowance(path string) (Allowance, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Allowance{}, fmt.Errorf("read allowance %s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var a Allowance
	if err := dec.Decode(&a); err != nil {
		return Allowance{}, fmt.Errorf("decode allowance %s: %w", path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Allowance{}, fmt.Errorf("decode allowance %s: unexpected trailing data", path)
	}
	return a, nil
}

// Receipt records one completed publication in the append-only receipts log.
type Receipt struct {
	OpID        string    `json:"op_id"`
	Remote      string    `json:"remote,omitempty"`
	GrantSHA256 string    `json:"grant_sha256"`
	Revision    int       `json:"revision"`
	Ref         string    `json:"ref"`
	Old         string    `json:"old"`
	New         string    `json:"new"`
	Time        time.Time `json:"time"`
}

// Request describes a single grant-bound publication attempt.
type Request struct {
	Repo         string
	Remote       string
	Allowance    Allowance
	Reviewed     string
	TargetRef    string
	OpID         string
	ReceiptsPath string
}

// Result is the structured outcome emitted for one Publish call.
type Result struct {
	Status      Status   `json:"status"`
	OpID        string   `json:"op_id,omitempty"`
	GrantSHA256 string   `json:"grant_sha256,omitempty"`
	Revision    int      `json:"revision,omitempty"`
	Ref         string   `json:"ref,omitempty"`
	Old         string   `json:"old,omitempty"`
	New         string   `json:"new,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Receipt     *Receipt `json:"receipt,omitempty"`
}

// ExitCode maps a publication Result to its fixture CLI exit status: 0 for
// completed or idempotently satisfied publications, 1 for any refusal,
// conflict, failure, or held ambiguity.
func (r Result) ExitCode() int {
	switch r.Status {
	case StatusPublished, StatusAlreadyDone:
		return 0
	default:
		return 1
	}
}
