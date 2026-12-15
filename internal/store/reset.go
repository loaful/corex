package store

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ResetPlan describes the exact Corex-owned files and empty directories to
// remove under Paths.Home, plus any unrecognized entries (both top-level and
// inside known directory names) that will be left untouched.
type ResetPlan struct {
	// Exclusive is true when Paths.Home has positive Corex ownership evidence
	// (or is empty/absent) and contains no unrecognized top-level entries.
	Exclusive bool

	// Removed lists slash-separated relative paths (sorted) of Corex-owned
	// entries scheduled for removal.
	Removed []string

	// Skipped lists slash-separated relative paths (sorted) of unrecognized
	// entries (top-level or inside known directories) that will be preserved.
	Skipped []string

	removeFiles []string
	removeTrees []string
	pruneDirs   []string
}

var knownTopLevelFiles = map[string]bool{
	"epic-lifecycle.lock": true,
	"epic-opening.lock":   true,
	"history-cleaned":     true,
	"lifecycle.lock":      true,
	"roster-sweep.lock":   true,
	"roster-swept":        true,
	"state-version.json":  true,
	"trust.json":          true,
	"trust.lock":          true,
}

var knownTopLevelDirs = map[string]bool{
	"activity":     true,
	"amq-root":     true,
	"bin":          true,
	"cache":        true,
	"consults":     true,
	"handles":      true,
	"identities":   true,
	"inject":       true,
	"leases":       true,
	"ledger":       true,
	"logs":         true,
	"panes":        true,
	"pending":      true,
	"reservations": true,
	"revive":       true,
	"summons":      true,
	"tabs":         true,
	"task-asked":   true,
	"title":        true,
	"title-state":  true,
	"turn":         true,
	"turn-error":   true,
	"turn-limit":   true,
	"watch":        true,
	"watchdog":     true,
	"window":       true,
}

var knownCorexLogFiles = map[string]bool{
	"blocked.log":  true,
	"hooks.log":    true,
	"revive.log":   true,
	"summon.log":   true,
	"trust.log":    true,
	"watchdog.log": true,
}

// PlanReset inspects p.Home without modifying disk and builds an explicit
// deletion plan that only removes files unambiguously owned by corex.
// Generic directory names such as bin, cache, and logs are never recursively
// deleted; only Corex-owned files inside them are scheduled for removal, and
// parent directories are only pruned if they become empty.
func (p Paths) PlanReset() (ResetPlan, error) {
	plan := ResetPlan{
		Removed: []string{},
		Skipped: []string{},
	}
	entries, err := os.ReadDir(p.Home)
	if errors.Is(err, fs.ErrNotExist) {
		plan.Exclusive = true
		return plan, nil
	}
	if err != nil {
		return plan, err
	}
	if len(entries) == 0 {
		plan.Exclusive = true
		return plan, nil
	}

	knownHandles := p.collectKnownHandles()
	plan.Exclusive = p.isExclusiveRoot(entries)

	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(p.Home, name)
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return plan, err
		}
		mode := info.Mode()

		// Corex never stores symlinks inside Paths.Home.
		if mode&os.ModeSymlink != 0 {
			plan.Skipped = append(plan.Skipped, name)
			continue
		}

		if knownTopLevelFiles[name] {
			if mode.IsRegular() {
				plan.removeFiles = append(plan.removeFiles, full)
				plan.Removed = append(plan.Removed, name)
			} else {
				plan.Skipped = append(plan.Skipped, name)
			}
			continue
		}

		if !mode.IsDir() || !knownTopLevelDirs[name] {
			plan.Skipped = append(plan.Skipped, name)
			continue
		}

		switch name {
		case "amq-root":
			ok, err := isCorexAMQRoot(full)
			if err != nil {
				return plan, err
			}
			if ok {
				plan.removeTrees = append(plan.removeTrees, full)
				plan.Removed = append(plan.Removed, name)
			} else {
				plan.Skipped = append(plan.Skipped, name)
			}
		case "bin":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string) bool {
				return childName == "inject" && hasCorexHeader(childPath, "#!/bin/sh\n# Written by corex:", "#!/bin/sh\n# Written by rex-amq-adapter:")
			}); err != nil {
				return plan, err
			}
		case "cache":
			if err := planCacheDir(&plan, full); err != nil {
				return plan, err
			}
		case "logs":
			if err := planFlatDir(&plan, full, name, func(childName, _ string) bool {
				return isCorexLogFile(childName, knownHandles)
			}); err != nil {
				return plan, err
			}
		case "identities", "leases", "tabs", "turn-error", "turn-limit", "summons", "reservations":
			if err := planFlatDir(&plan, full, name, func(childName, _ string) bool {
				return strings.HasSuffix(childName, ".json") && len(childName) > len(".json")
			}); err != nil {
				return plan, err
			}
		case "handles", "panes", "watch":
			if err := planFlatDir(&plan, full, name, func(childName, _ string) bool {
				return strings.HasSuffix(childName, ".lock") && len(childName) > len(".lock")
			}); err != nil {
				return plan, err
			}
		case "ledger":
			if err := planFlatDir(&plan, full, name, func(childName, _ string) bool {
				return hasNonEmptySuffix(childName, ".json") || hasNonEmptySuffix(childName, ".sent") || isHiddenLock(childName)
			}); err != nil {
				return plan, err
			}
		case "inject":
			if err := planFlatDir(&plan, full, name, func(childName, _ string) bool {
				return hasNonEmptySuffix(childName, ".jsonl") || isHiddenLock(childName)
			}); err != nil {
				return plan, err
			}
		case "watchdog":
			if err := planFlatDir(&plan, full, name, func(childName, _ string) bool {
				return hasNonEmptySuffix(childName, ".json") || (strings.HasPrefix(childName, ".") && strings.HasSuffix(childName, ".health.lock") && len(childName) > len("..health.lock"))
			}); err != nil {
				return plan, err
			}
		case "turn":
			if err := planFlatDir(&plan, full, name, func(childName, _ string) bool {
				return hasNonEmptySuffix(childName, ".json") || isHiddenLock(childName)
			}); err != nil {
				return plan, err
			}
		case "revive":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string) bool {
				return hasNonEmptySuffix(childName, ".sh") && hasCorexHeader(childPath, "#!/bin/sh\n# Written by corex epic revive:")
			}); err != nil {
				return plan, err
			}
		case "consults":
			if err := planConsultsDir(&plan, full); err != nil {
				return plan, err
			}
		case "activity", "window", "title", "title-state", "task-asked":
			if err := planFlatDir(&plan, full, name, func(childName, _ string) bool {
				if plan.Exclusive {
					return true
				}
				return knownHandles[childName]
			}); err != nil {
				return plan, err
			}
		case "pending":
			if err := planFlatDir(&plan, full, name, func(_, _ string) bool {
				return plan.Exclusive
			}); err != nil {
				return plan, err
			}
		default:
			plan.Skipped = append(plan.Skipped, name)
		}
	}

	sort.Strings(plan.Removed)
	sort.Strings(plan.Skipped)
	return plan, nil
}

// ExecuteReset applies a ResetPlan produced by PlanReset. Individual owned
// files are removed with os.Remove, verified AMQ root subtrees are removed
// with os.RemoveAll, and parent directories are pruned with os.Remove only
// when empty.
func (p Paths) ExecuteReset(plan ResetPlan) error {
	for _, f := range plan.removeFiles {
		info, err := os.Lstat(f)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, tree := range plan.removeTrees {
		info, err := os.Lstat(tree)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		if err := os.RemoveAll(tree); err != nil {
			return err
		}
	}
	for _, dir := range plan.pruneDirs {
		// os.Remove only succeeds if the directory is empty, guaranteeing no
		// surviving or concurrently created non-Corex files are ever deleted.
		if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			// Leave non-empty directories intact.
			continue
		}
	}
	return nil
}

func (p Paths) isExclusiveRoot(entries []os.DirEntry) bool {
	hasCorexEvidence := false
	for _, en := range entries {
		name := en.Name()
		if !knownTopLevelFiles[name] && !knownTopLevelDirs[name] {
			return false
		}
		switch name {
		case "state-version.json", "amq-root", "lifecycle.lock", "epic-lifecycle.lock", "epic-opening.lock":
			hasCorexEvidence = true
		}
	}
	return hasCorexEvidence
}

func (p Paths) collectKnownHandles() map[string]bool {
	handles := map[string]bool{}
	if ents, err := os.ReadDir(filepath.Join(p.Root(), "agents")); err == nil {
		for _, en := range ents {
			if en.IsDir() {
				handles[en.Name()] = true
				handles[fileKey(en.Name())] = true
			}
		}
	}
	for _, dir := range []string{p.identities(), p.leases()} {
		if ents, err := os.ReadDir(dir); err == nil {
			for _, en := range ents {
				if !en.IsDir() && strings.HasSuffix(en.Name(), ".json") {
					stem := strings.TrimSuffix(en.Name(), ".json")
					if stem != "" {
						handles[stem] = true
					}
				}
			}
		}
	}
	return handles
}

func planFlatDir(plan *ResetPlan, dirPath, relDir string, match func(name, fullPath string) bool) error {
	entries, err := os.ReadDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	removed := 0
	skipped := 0
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(dirPath, name)
		rel := relDir + "/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if info.Mode().IsRegular() && match(name, full) {
			plan.removeFiles = append(plan.removeFiles, full)
			plan.Removed = append(plan.Removed, rel)
			removed++
		} else {
			plan.Skipped = append(plan.Skipped, rel)
			skipped++
		}
	}
	if removed > 0 && skipped == 0 {
		plan.pruneDirs = append(plan.pruneDirs, dirPath)
	}
	return nil
}

func planCacheDir(plan *ResetPlan, cacheDir string) error {
	entries, err := os.ReadDir(cacheDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	removedAny := false
	skippedAny := false
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(cacheDir, name)
		rel := "cache/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if name == "blobs" && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			beforeRem := len(plan.removeFiles)
			beforeSkip := len(plan.Skipped)
			if err := planFlatDir(plan, full, rel, func(childName, _ string) bool {
				return isSHA256BlobFile(childName)
			}); err != nil {
				return err
			}
			if len(plan.removeFiles) > beforeRem {
				removedAny = true
			}
			if len(plan.Skipped) > beforeSkip {
				skippedAny = true
			}
			continue
		}
		plan.Skipped = append(plan.Skipped, rel)
		skippedAny = true
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, cacheDir)
	}
	return nil
}

func planConsultsDir(plan *ResetPlan, consultsDir string) error {
	entries, err := os.ReadDir(consultsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	removedAny := false
	skippedAny := false
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(consultsDir, name)
		rel := "consults/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if info.Mode().IsRegular() && hasNonEmptySuffix(name, ".json") {
			plan.removeFiles = append(plan.removeFiles, full)
			plan.Removed = append(plan.Removed, rel)
			removedAny = true
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() && (name == "ops" || name == "locks") {
			beforeRem := len(plan.removeFiles)
			beforeSkip := len(plan.Skipped)
			var matcher func(string, string) bool
			if name == "ops" {
				matcher = func(childName, _ string) bool {
					return len(childName) == 32 && isLowerHex(childName)
				}
			} else {
				matcher = func(childName, _ string) bool {
					return hasNonEmptySuffix(childName, ".lock")
				}
			}
			if err := planFlatDir(plan, full, rel, matcher); err != nil {
				return err
			}
			if len(plan.removeFiles) > beforeRem {
				removedAny = true
			}
			if len(plan.Skipped) > beforeSkip {
				skippedAny = true
			}
			continue
		}
		plan.Skipped = append(plan.Skipped, rel)
		skippedAny = true
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, consultsDir)
	}
	return nil
}

func isCorexAMQRoot(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if len(entries) == 0 {
		return true, nil
	}
	for _, en := range entries {
		switch en.Name() {
		case "agents", "meta.json":
			return true, nil
		case "extensions":
			if info, err := os.Lstat(filepath.Join(dir, "extensions", "corex")); err == nil && info.IsDir() {
				return true, nil
			}
		}
	}
	return false, nil
}

func isCorexLogFile(name string, knownHandles map[string]bool) bool {
	if knownCorexLogFiles[name] {
		return true
	}
	if strings.HasPrefix(name, "watch-") && strings.HasSuffix(name, ".log") && len(name) > len("watch-.log") {
		return true
	}
	if strings.HasPrefix(name, "crash-") && strings.HasSuffix(name, ".txt") && len(name) > len("crash-.txt") {
		return true
	}
	if strings.HasSuffix(name, ".log") {
		stem := strings.TrimSuffix(name, ".log")
		if stem != "" && knownHandles[stem] {
			return true
		}
	}
	return false
}

func hasCorexHeader(path string, prefixes ...string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, 256))
	if err != nil {
		return false
	}
	for _, prefix := range prefixes {
		if bytes.HasPrefix(buf, []byte(prefix)) {
			return true
		}
	}
	return false
}

func isSHA256BlobFile(name string) bool {
	return len(name) == 68 && strings.HasSuffix(name, ".txt") && isLowerHex(name[:64])
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

func hasNonEmptySuffix(name, suffix string) bool {
	return strings.HasSuffix(name, suffix) && len(name) > len(suffix)
}

func isHiddenLock(name string) bool {
	return strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".lock") && len(name) > len("..lock")
}
