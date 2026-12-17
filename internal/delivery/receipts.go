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

	"github.com/loaful/corex/internal/fsutil"
)

// maxReceiptLine bounds a single JSONL receipt line when scanning.
const maxReceiptLine = 1 << 20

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
