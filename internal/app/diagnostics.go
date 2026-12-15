package app

import (
	"errors"
	"time"

	"github.com/loaful/corex/internal/store"
)

// emitDiagnostic appends rec to logs/diagnostics.jsonl on a best-effort basis.
// Diagnostic write failures never fail a hook, summon, or watcher cycle.
func (e Env) emitDiagnostic(rec store.DiagnosticRecord) {
	if rec.Timestamp.IsZero() {
		if e.Now != nil {
			rec.Timestamp = e.Now().UTC()
		} else {
			rec.Timestamp = time.Now().UTC()
		}
	}
	_ = e.Store.AppendDiagnostic(rec)
}

// diagnosticLoggedError wraps an error whose structured diagnostic record was
// already emitted, so outer handlers (such as cmd/corex/callbacks.go) do not
// emit a duplicate generic hook_error record for the same failure.
type diagnosticLoggedError struct {
	err error
}

func (e *diagnosticLoggedError) Error() string { return e.err.Error() }
func (e *diagnosticLoggedError) Unwrap() error { return e.err }

func markDiagnosticLogged(err error) error {
	if err == nil {
		return nil
	}
	return &diagnosticLoggedError{err: err}
}

// AlreadyLoggedDiagnostic reports whether err was already emitted to
// logs/diagnostics.jsonl by an inner app routine.
func AlreadyLoggedDiagnostic(err error) bool {
	var d *diagnosticLoggedError
	return errors.As(err, &d)
}
