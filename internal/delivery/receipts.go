package delivery

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/loaful/corex/internal/fsutil"
)

// maxReceiptLine bounds a single JSONL receipt line when scanning.
const maxReceiptLine = 1 << 20

// Attempt records one in-flight or unresolved (held) publication attempt
// persisted beside the receipts ledger before dispatch so later invocations
// with the same op_id reconcile or conflict instead of blindly re-pushing.
type Attempt struct {
	OpID        string    `json:"op_id"`
	Remote      string    `json:"remote"`
	GrantSHA256 string    `json:"grant_sha256"`
	Revision    int       `json:"revision"`
	Ref         string    `json:"ref"`
	Old         string    `json:"old"`
	New         string    `json:"new"`
	StartedAt   time.Time `json:"started_at"`
}

func attemptsFilePath(receiptsPath string) string {
	return receiptsPath + ".attempts.json"
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// readReceiptsFile reads the raw bytes and parsed receipts from path.
// A missing file returns empty bytes, nil receipts, and nil error. Any
// malformed line or duplicate op_id fails closed with an error.
func readReceiptsFile(path string) ([]byte, []Receipt, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read receipts %s: %w", path, err)
	}
	receipts, err := parseReceipts(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("parse receipts %s: %w", path, err)
	}
	return raw, receipts, nil
}

// ReadReceipts parses all receipts from path. Missing files return nil, nil.
func ReadReceipts(path string) ([]Receipt, error) {
	_, receipts, err := readReceiptsFile(path)
	return receipts, err
}

func parseReceipts(raw []byte) ([]Receipt, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 4096), maxReceiptLine)
	var out []Receipt
	seenOps := make(map[string]struct{})
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var r Receipt
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNum, err)
		}
		if r.OpID == "" || r.GrantSHA256 == "" || r.Revision < 1 || r.Ref == "" || r.New == "" {
			return nil, fmt.Errorf("line %d: incomplete receipt", lineNum)
		}
		normNew, err := validateOID(r.New)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNum, err)
		}
		r.New = normNew
		if r.Old != "" {
			normOld, err := validateOID(r.Old)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNum, err)
			}
			r.Old = normOld
		}
		if _, dup := seenOps[r.OpID]; dup {
			return nil, fmt.Errorf("line %d: duplicate op_id %q", lineNum, r.OpID)
		}
		seenOps[r.OpID] = struct{}{}
		out = append(out, r)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func findReceiptByOpID(receipts []Receipt, opID string) (Receipt, bool) {
	for _, r := range receipts {
		if r.OpID == opID {
			return r, true
		}
	}
	return Receipt{}, false
}

// readAttemptsFile reads unresolved attempts beside receiptsPath. Missing file
// returns an empty map; corrupt JSON fails closed so an unresolved attempt can
// never be bypassed by a blind retry.
func readAttemptsFile(receiptsPath string) (map[string]Attempt, error) {
	path := attemptsFilePath(receiptsPath)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Attempt{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read attempts %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]Attempt{}, nil
	}
	var attempts map[string]Attempt
	if err := json.Unmarshal(raw, &attempts); err != nil {
		return nil, fmt.Errorf("decode attempts %s: %w", path, err)
	}
	for k, a := range attempts {
		if a.OpID == "" || a.OpID != k || a.GrantSHA256 == "" || a.Revision < 1 || a.Ref == "" || a.New == "" {
			return nil, fmt.Errorf("invalid attempt entry %q in %s", k, path)
		}
		normNew, err := validateOID(a.New)
		if err != nil {
			return nil, fmt.Errorf("invalid attempt %q new OID in %s: %w", k, path, err)
		}
		a.New = normNew
		if a.Old != "" {
			normOld, err := validateOID(a.Old)
			if err != nil {
				return nil, fmt.Errorf("invalid attempt %q old OID in %s: %w", k, path, err)
			}
			a.Old = normOld
		}
		attempts[k] = a
	}
	return attempts, nil
}

// writeAttemptsFile atomically saves unresolved attempts while the caller holds
// lockReceipts, removing the file when no unresolved attempts remain.
func writeAttemptsFile(receiptsPath string, attempts map[string]Attempt) error {
	path := attemptsFilePath(receiptsPath)
	if len(attempts) == 0 {
		err := os.Remove(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("remove attempts %s: %w", path, err)
		}
		return nil
	}
	b, err := json.Marshal(attempts)
	if err != nil {
		return fmt.Errorf("marshal attempts: %w", err)
	}
	if err := fsutil.WriteAtomic(path, append(b, '\n')); err != nil {
		return fmt.Errorf("write attempts %s: %w", path, err)
	}
	return nil
}

// lockReceipts serializes publications targeting the same receipts ledger.
// It is a leaf lock registered in TestFlockLockOrderAcyclic.
func lockReceipts(ctx context.Context, receiptsPath string) (func(), error) {
	return fsutil.Flock(ctx, receiptsPath+".lock")
}

// appendReceipt atomically appends r as one JSON line to receiptsPath while
// the caller holds lockReceipts.
func appendReceipt(receiptsPath string, existingRaw []byte, r Receipt) error {
	line, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("marshal receipt: %w", err)
	}
	var buf bytes.Buffer
	buf.Grow(len(existingRaw) + len(line) + 2)
	if len(existingRaw) > 0 {
		buf.Write(existingRaw)
		if existingRaw[len(existingRaw)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	buf.Write(line)
	buf.WriteByte('\n')
	if err := fsutil.WriteAtomic(receiptsPath, buf.Bytes()); err != nil {
		return fmt.Errorf("write receipts %s: %w", receiptsPath, err)
	}
	return nil
}
