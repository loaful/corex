package delivery

import (
	"fmt"
	"strings"
)

// validateOID checks that s is a full Git commit object ID (40-char SHA-1 or
// 64-char SHA-256 hex) and returns its lowercase form. Branch names and
// abbreviated hashes are rejected so publication always pins one exact commit.
func validateOID(s string) (string, error) {
	if len(s) != 40 && len(s) != 64 {
		return "", fmt.Errorf("invalid commit OID %q: must be 40 or 64 hex characters", s)
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
			out.WriteByte(c)
		case c >= 'A' && c <= 'F':
			out.WriteByte(c + ('a' - 'A'))
		default:
			return "", fmt.Errorf("invalid commit OID %q: non-hex character", s)
		}
	}
	return out.String(), nil
}

// ValidateFullRef validates ref against git-check-ref-format rules and
// requires a fully qualified refs/... name with at least two path components.
func ValidateFullRef(ref string) error { return validateFullRef(ref) }

// validateFullRef validates ref against git-check-ref-format rules and
// requires a fully qualified refs/... name with at least two path components.
func validateFullRef(ref string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("invalid ref %q: must start with refs/", ref)
	}
	if strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return fmt.Errorf("invalid ref %q: trailing slash or dot", ref)
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "//") || strings.Contains(ref, "@{") {
		return fmt.Errorf("invalid ref %q: forbidden sequence", ref)
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c <= 0x20 || c == 0x7f {
			return fmt.Errorf("invalid ref %q: control or space character", ref)
		}
		switch c {
		case '~', '^', ':', '?', '*', '[', '\\':
			return fmt.Errorf("invalid ref %q: forbidden character %q", ref, c)
		}
	}
	parts := strings.Split(ref, "/")
	if len(parts) < 3 {
		return fmt.Errorf("invalid ref %q: needs namespace and name", ref)
	}
	for _, p := range parts {
		if p == "" || p == "@" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") {
			return fmt.Errorf("invalid ref %q: invalid component %q", ref, p)
		}
	}
	return nil
}

// normalizeRefPrefix validates prefix against git ref rules and returns its
// slash-terminated namespace form so coverage checks always enforce a path
// component boundary (for example, "refs/heads/epic" -> "refs/heads/epic/").
func normalizeRefPrefix(prefix string) (string, error) {
	if !strings.HasPrefix(prefix, "refs/") {
		return "", fmt.Errorf("invalid ref_prefix %q: must start with refs/", prefix)
	}
	if strings.Contains(prefix, "..") || strings.Contains(prefix, "//") || strings.Contains(prefix, "@{") {
		return "", fmt.Errorf("invalid ref_prefix %q: forbidden sequence", prefix)
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if c <= 0x20 || c == 0x7f {
			return "", fmt.Errorf("invalid ref_prefix %q: control or space character", prefix)
		}
		switch c {
		case '~', '^', ':', '?', '*', '[', '\\':
			return "", fmt.Errorf("invalid ref_prefix %q: forbidden character %q", prefix, c)
		}
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	for _, p := range strings.Split(trimmed, "/") {
		if p == "" || p == "@" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") {
			return "", fmt.Errorf("invalid ref_prefix %q: invalid component %q", prefix, p)
		}
	}
	return trimmed + "/", nil
}

// refPrefixMatches reports whether targetRef lies strictly below prefix on a
// slash component boundary.
func refPrefixMatches(targetRef, prefix string) bool {
	if prefix == "" {
		return false
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return strings.HasPrefix(targetRef, prefix)
}

// normalizeAllowance validates all fields of a and returns a copy with
// slash-normalized RefPrefix and lowercase-normalized OIDs.
func normalizeAllowance(a Allowance) (Allowance, error) {
	if strings.TrimSpace(a.GrantSHA256) == "" {
		return Allowance{}, fmt.Errorf("allowance missing grant_sha256")
	}
	if a.Revision < 1 {
		return Allowance{}, fmt.Errorf("allowance revision %d must be >= 1", a.Revision)
	}
	switch a.Mode {
	case ModeNone, ModePropose, ModeLand:
	default:
		return Allowance{}, fmt.Errorf("allowance has unsupported mode %q", a.Mode)
	}
	if a.Base != "" {
		if err := validateFullRef(a.Base); err != nil {
			return Allowance{}, fmt.Errorf("allowance base: %w", err)
		}
	}
	out := a
	if a.RefPrefix != "" {
		prefix, err := normalizeRefPrefix(a.RefPrefix)
		if err != nil {
			return Allowance{}, fmt.Errorf("allowance: %w", err)
		}
		out.RefPrefix = prefix
	}
	if a.OpenedBase != "" {
		oid, err := validateOID(a.OpenedBase)
		if err != nil {
			return Allowance{}, fmt.Errorf("allowance opened_base: %w", err)
		}
		out.OpenedBase = oid
	}
	if a.Mode == ModeLand {
		if out.Base == "" {
			return Allowance{}, fmt.Errorf("land allowance requires base")
		}
		if out.OpenedBase == "" {
			return Allowance{}, fmt.Errorf("land allowance requires opened_base")
		}
	}
	if len(a.Preexisting) > 0 {
		out.Preexisting = make([]string, len(a.Preexisting))
		for i, raw := range a.Preexisting {
			oid, err := validateOID(raw)
			if err != nil {
				return Allowance{}, fmt.Errorf("allowance preexisting[%d]: %w", i, err)
			}
			out.Preexisting[i] = oid
		}
	} else {
		out.Preexisting = nil
	}
	return out, nil
}

// checkAllowanceCovers decides whether a permits publishing to targetRef,
// returning isBase=true when targetRef is the allowance's base branch and a
// non-empty refusal reason when not permitted.
func checkAllowanceCovers(a Allowance, targetRef string) (isBase bool, refusal string) {
	if a.Mode == ModeNone {
		return false, "allowance mode is none"
	}
	if a.Base != "" && targetRef == a.Base {
		if a.Mode != ModeLand {
			return true, fmt.Sprintf("allowance mode %q does not cover base ref %s", a.Mode, targetRef)
		}
		return true, ""
	}
	if refPrefixMatches(targetRef, a.RefPrefix) {
		return false, ""
	}
	return false, fmt.Sprintf("ref %s is outside allowance ref_prefix %q", targetRef, a.RefPrefix)
}

// sameCoreInput reports whether the grant, revision, target ref, and reviewed
// commit match between an existing receipt/attempt and the incoming request.
func sameCoreInput(grantA string, revA int, refA, newA string, grantB string, revB int, refB, newB string) bool {
	return grantA == grantB && revA == revB && refA == refB && newA == newB
}

// sameRemoteInput checks whether a recorded canonical remote matches the
// resolved destination endpoint. Legacy receipts without a remote field pass
// this check and remain verified against the remote ref.
func sameRemoteInput(recordedRemote, canonicalRemote string) bool {
	return recordedRemote == "" || recordedRemote == canonicalRemote
}

// sameGrantCoveredCommits returns commit OIDs previously published under the
// same grant (at or before allowance.Revision) to the exact same canonical
// remote destination. Legacy receipts lacking remote identity never contribute
// stacked parent coverage across destinations.
func sameGrantCoveredCommits(receipts []Receipt, a Allowance, canonicalRemote string) []string {
	if canonicalRemote == "" {
		return nil
	}
	var covered []string
	seen := make(map[string]struct{})
	for _, r := range receipts {
		if r.GrantSHA256 != a.GrantSHA256 || r.Revision > a.Revision {
			continue
		}
		if r.Remote == "" || r.Remote != canonicalRemote {
			continue
		}
		oid, err := validateOID(r.New)
		if err != nil {
			continue
		}
		if _, ok := seen[oid]; ok {
			continue
		}
		seen[oid] = struct{}{}
		covered = append(covered, oid)
	}
	return covered
}
