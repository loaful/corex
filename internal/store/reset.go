package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
)

const maxInspectRecordBytes = 1 << 20 // 1 MiB cap when inspecting candidate records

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

var knownCorexExtDirs = map[string]bool{
	"epic-ops":      true,
	"epic-slots":    true,
	"hub-inbox":     true,
	"links":         true,
	"notifications": true,
	"provenance":    true,
	"quarantine":    true,
	"sessions":      true,
}

// PlanReset inspects p.Home without modifying disk and builds an explicit
// deletion plan that only removes files unambiguously owned by corex.
// No directory tree (including amq-root, bin, cache, logs, identities, tabs)
// is ever blindly recursively deleted: every candidate file is verified for
// Corex format/ownership, symlinks are never followed, and parent directories
// are only pruned via os.Remove if they become empty.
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
			if mode.IsRegular() && isOwnedTopLevelFile(name, full, plan.Exclusive) {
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
			if err := planAMQRootDir(&plan, full, knownHandles); err != nil {
				return plan, err
			}
		case "bin":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return childName == "inject" && hasCorexHeader(childPath, "#!/bin/sh\n# Written by corex:", "#!/bin/sh\n# Written by rex-amq-adapter:")
			}); err != nil {
				return plan, err
			}
		case "cache":
			if err := planCacheDir(&plan, full); err != nil {
				return plan, err
			}
		case "logs":
			if err := planFlatDir(&plan, full, name, func(childName, _ string, _ fs.FileInfo) bool {
				return isCorexLogFile(childName, knownHandles)
			}); err != nil {
				return plan, err
			}
		case "identities":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return isIdentityRecord(childName, childPath)
			}); err != nil {
				return plan, err
			}
		case "leases":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return isLeaseRecord(childName, childPath)
			}); err != nil {
				return plan, err
			}
		case "tabs":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return isTabRecord(childName, childPath)
			}); err != nil {
				return plan, err
			}
		case "turn-error":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return isTurnErrorRecord(childName, childPath)
			}); err != nil {
				return plan, err
			}
		case "turn-limit":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return isTurnLimitRecord(childName, childPath)
			}); err != nil {
				return plan, err
			}
		case "summons":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return isSummonRecord(childName, childPath)
			}); err != nil {
				return plan, err
			}
		case "reservations":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return isReservationRecord(childName, childPath)
			}); err != nil {
				return plan, err
			}
		case "handles":
			if err := planFlatDir(&plan, full, name, func(childName, _ string, info fs.FileInfo) bool {
				stem, ok := strings.CutSuffix(childName, ".lock")
				if !ok || stem == "" {
					return false
				}
				return plan.Exclusive || (knownHandles[stem] && info.Size() == 0)
			}); err != nil {
				return plan, err
			}
		case "panes", "watch":
			if err := planFlatDir(&plan, full, name, func(childName, _ string, info fs.FileInfo) bool {
				if !hasNonEmptySuffix(childName, ".lock") {
					return false
				}
				return plan.Exclusive || info.Size() == 0
			}); err != nil {
				return plan, err
			}
		case "ledger":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, info fs.FileInfo) bool {
				if hasNonEmptySuffix(childName, ".json") {
					return isLedgerRecord(childPath)
				}
				if stem, ok := strings.CutSuffix(childName, ".sent"); ok && stem != "" {
					return plan.Exclusive || knownHandles[stem]
				}
				if stem, ok := hiddenLockStem(childName); ok {
					return plan.Exclusive || (knownHandles[stem] && info.Size() == 0)
				}
				return false
			}); err != nil {
				return plan, err
			}
		case "inject":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, info fs.FileInfo) bool {
				if hasNonEmptySuffix(childName, ".jsonl") {
					return isInjectJSONL(childPath)
				}
				if _, ok := hiddenLockStem(childName); ok {
					return plan.Exclusive || info.Size() == 0
				}
				return false
			}); err != nil {
				return plan, err
			}
		case "watchdog":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, info fs.FileInfo) bool {
				if hasNonEmptySuffix(childName, ".health.json") {
					return isHealthMarkRecord(childPath)
				}
				if hasNonEmptySuffix(childName, ".json") {
					return isEpisodeRecord(childName, childPath)
				}
				if strings.HasPrefix(childName, ".") && strings.HasSuffix(childName, ".health.lock") && len(childName) > len("..health.lock") {
					return plan.Exclusive || info.Size() == 0
				}
				return false
			}); err != nil {
				return plan, err
			}
		case "turn":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, info fs.FileInfo) bool {
				if hasNonEmptySuffix(childName, ".json") {
					return isTurnRecord(childPath)
				}
				if stem, ok := hiddenLockStem(childName); ok {
					return plan.Exclusive || (knownHandles[stem] && info.Size() == 0)
				}
				return false
			}); err != nil {
				return plan, err
			}
		case "revive":
			if err := planFlatDir(&plan, full, name, func(childName, childPath string, _ fs.FileInfo) bool {
				return hasNonEmptySuffix(childName, ".sh") && hasCorexHeader(childPath, "#!/bin/sh\n# Written by corex epic revive:")
			}); err != nil {
				return plan, err
			}
		case "consults":
			if err := planConsultsDir(&plan, full, plan.Exclusive); err != nil {
				return plan, err
			}
		case "activity", "window", "title", "title-state", "task-asked":
			if err := planFlatDir(&plan, full, name, func(childName, _ string, _ fs.FileInfo) bool {
				if plan.Exclusive {
					return true
				}
				return knownHandles[childName]
			}); err != nil {
				return plan, err
			}
		case "pending":
			if err := planFlatDir(&plan, full, name, func(_, _ string, _ fs.FileInfo) bool {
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
// files are removed with os.Remove, and parent directories are pruned
// bottom-up with os.Remove only when empty. os.RemoveAll is never used.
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
	amqAgents := readAMQConfigAgents(filepath.Join(p.Root(), "meta", "config.json"))
	for h := range amqAgents {
		handles[h] = true
		handles[fileKey(h)] = true
	}
	if ents, err := os.ReadDir(filepath.Join(p.Root(), "agents")); err == nil {
		for _, en := range ents {
			agentDir := filepath.Join(p.Root(), "agents", en.Name())
			info, err := os.Lstat(agentDir)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				continue
			}
			if amqAgents[en.Name()] || hasAMQMailboxMarker(agentDir) {
				handles[en.Name()] = true
				handles[fileKey(en.Name())] = true
			}
		}
	}
	if ents, err := os.ReadDir(p.identities()); err == nil {
		for _, en := range ents {
			full := filepath.Join(p.identities(), en.Name())
			info, err := os.Lstat(full)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if h, ok := readVerifiedIdentityHandle(en.Name(), full); ok {
				handles[h] = true
				handles[fileKey(h)] = true
			}
		}
	}
	if ents, err := os.ReadDir(p.leases()); err == nil {
		for _, en := range ents {
			full := filepath.Join(p.leases(), en.Name())
			info, err := os.Lstat(full)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if h, ok := readVerifiedLeaseHandle(en.Name(), full); ok {
				handles[h] = true
				handles[fileKey(h)] = true
			}
		}
	}
	return handles
}

func planFlatDir(plan *ResetPlan, dirPath, relDir string, match func(name, fullPath string, info fs.FileInfo) bool) error {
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
		if info.Mode().IsRegular() && match(name, full, info) {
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
			if err := planFlatDir(plan, full, rel, func(childName, _ string, _ fs.FileInfo) bool {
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

func planConsultsDir(plan *ResetPlan, consultsDir string, exclusive bool) error {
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
		if info.Mode().IsRegular() && isConsultRecord(name, full) {
			plan.removeFiles = append(plan.removeFiles, full)
			plan.Removed = append(plan.Removed, rel)
			removedAny = true
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() && (name == "ops" || name == "locks") {
			beforeRem := len(plan.removeFiles)
			beforeSkip := len(plan.Skipped)
			var matcher func(string, string, fs.FileInfo) bool
			if name == "ops" {
				matcher = func(childName, _ string, _ fs.FileInfo) bool {
					return len(childName) == 32 && isLowerHex(childName)
				}
			} else {
				matcher = func(childName, _ string, fi fs.FileInfo) bool {
					if !hasNonEmptySuffix(childName, ".lock") {
						return false
					}
					return exclusive || fi.Size() == 0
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

// planAMQRootDir inspects amq-root entry-by-entry without ever scheduling a
// blind recursive os.RemoveAll. Only verified AMQ/Corex files inside meta/,
// agents/, and extensions/corex/ are scheduled for removal; any unrecognized
// files, directories, foreign extensions, or symlinks are added to Skipped and
// left untouched.
func planAMQRootDir(plan *ResetPlan, rootDir string, knownHandles map[string]bool) error {
	entries, err := os.ReadDir(rootDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		plan.pruneDirs = append(plan.pruneDirs, rootDir)
		return nil
	}

	amqAgents := readAMQConfigAgents(filepath.Join(rootDir, "meta", "config.json"))
	removedAny := false
	skippedAny := false

	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(rootDir, name)
		rel := "amq-root/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
			continue
		}

		switch name {
		case "meta.json":
			if info.Mode().IsRegular() && isAMQConfigJSON(full) {
				plan.removeFiles = append(plan.removeFiles, full)
				plan.Removed = append(plan.Removed, rel)
				removedAny = true
			} else {
				plan.Skipped = append(plan.Skipped, rel)
				skippedAny = true
			}
		case "meta":
			if !info.IsDir() {
				plan.Skipped = append(plan.Skipped, rel)
				skippedAny = true
				continue
			}
			rem, sk, err := planAMQMetaDir(plan, full)
			if err != nil {
				return err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
		case "agents":
			if !info.IsDir() {
				plan.Skipped = append(plan.Skipped, rel)
				skippedAny = true
				continue
			}
			rem, sk, err := planAMQAgentsDir(plan, full, amqAgents, knownHandles)
			if err != nil {
				return err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
		case "extensions":
			if !info.IsDir() {
				plan.Skipped = append(plan.Skipped, rel)
				skippedAny = true
				continue
			}
			rem, sk, err := planAMQExtensionsDir(plan, full)
			if err != nil {
				return err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
		default:
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
		}
	}

	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, rootDir)
	}
	return nil
}

func planAMQMetaDir(plan *ResetPlan, metaDir string) (removedAny, skippedAny bool, err error) {
	entries, err := os.ReadDir(metaDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		plan.pruneDirs = append(plan.pruneDirs, metaDir)
		return true, false, nil
	}
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(metaDir, name)
		rel := "amq-root/meta/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, false, err
		}
		if info.Mode().IsRegular() && ((name == "config.json" && isAMQConfigJSON(full)) || hasNonEmptySuffix(name, ".lock")) {
			plan.removeFiles = append(plan.removeFiles, full)
			plan.Removed = append(plan.Removed, rel)
			removedAny = true
		} else {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
		}
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, metaDir)
	}
	return removedAny, skippedAny, nil
}

func planAMQAgentsDir(plan *ResetPlan, agentsDir string, amqAgents, knownHandles map[string]bool) (removedAny, skippedAny bool, err error) {
	entries, err := os.ReadDir(agentsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		plan.pruneDirs = append(plan.pruneDirs, agentsDir)
		return true, false, nil
	}
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(agentsDir, name)
		rel := "amq-root/agents/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
			continue
		}
		known := amqAgents[name] || knownHandles[name]
		rem, sk, err := planAMQAgentDir(plan, full, rel, known)
		if err != nil {
			return false, false, err
		}
		removedAny = removedAny || rem
		skippedAny = skippedAny || sk
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, agentsDir)
	}
	return removedAny, skippedAny, nil
}

func planAMQAgentDir(plan *ResetPlan, agentDir, relDir string, knownAgent bool) (removedAny, skippedAny bool, err error) {
	entries, err := os.ReadDir(agentDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		if knownAgent {
			plan.pruneDirs = append(plan.pruneDirs, agentDir)
			return true, false, nil
		}
		plan.Skipped = append(plan.Skipped, relDir)
		return false, true, nil
	}
	if !knownAgent && !hasAMQMailboxMarker(agentDir) {
		plan.Skipped = append(plan.Skipped, relDir)
		return false, true, nil
	}

	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(agentDir, name)
		rel := relDir + "/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
			continue
		}
		if info.Mode().IsRegular() {
			if isAMQWakeFile(name) {
				plan.removeFiles = append(plan.removeFiles, full)
				plan.Removed = append(plan.Removed, rel)
				removedAny = true
			} else {
				plan.Skipped = append(plan.Skipped, rel)
				skippedAny = true
			}
			continue
		}
		if !info.IsDir() {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
			continue
		}

		switch name {
		case "inbox", "dlq":
			rem, sk, err := planAMQMaildir(plan, full, rel, map[string]bool{"new": true, "cur": true, "tmp": true})
			if err != nil {
				return false, false, err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
		case "outbox":
			rem, sk, err := planAMQMaildir(plan, full, rel, map[string]bool{"sent": true, "tmp": true})
			if err != nil {
				return false, false, err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
		case "receipts", "follow-ups":
			rem, sk, err := planAMQFlatBox(plan, full, rel, func(child string) bool {
				return hasNonEmptySuffix(child, ".json")
			})
			if err != nil {
				return false, false, err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
		case "remote-files":
			rem, sk, err := planAMQFlatBox(plan, full, rel, func(_ string) bool { return true })
			if err != nil {
				return false, false, err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
		default:
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
		}
	}

	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, agentDir)
	}
	return removedAny, skippedAny, nil
}

func planAMQMaildir(plan *ResetPlan, dirPath, relDir string, allowedSubdirs map[string]bool) (removedAny, skippedAny bool, err error) {
	entries, err := os.ReadDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		plan.pruneDirs = append(plan.pruneDirs, dirPath)
		return true, false, nil
	}
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(dirPath, name)
		rel := relDir + "/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !allowedSubdirs[name] {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
			continue
		}
		rem, sk, err := planAMQFlatBox(plan, full, rel, func(child string) bool {
			return hasNonEmptySuffix(child, ".md") || hasNonEmptySuffix(child, ".tmp")
		})
		if err != nil {
			return false, false, err
		}
		removedAny = removedAny || rem
		skippedAny = skippedAny || sk
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, dirPath)
	}
	return removedAny, skippedAny, nil
}

func planAMQFlatBox(plan *ResetPlan, dirPath, relDir string, match func(name string) bool) (removedAny, skippedAny bool, err error) {
	entries, err := os.ReadDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		plan.pruneDirs = append(plan.pruneDirs, dirPath)
		return true, false, nil
	}
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(dirPath, name)
		rel := relDir + "/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, false, err
		}
		if info.Mode().IsRegular() && match(name) {
			plan.removeFiles = append(plan.removeFiles, full)
			plan.Removed = append(plan.Removed, rel)
			removedAny = true
		} else {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
		}
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, dirPath)
	}
	return removedAny, skippedAny, nil
}

func planAMQExtensionsDir(plan *ResetPlan, extDir string) (removedAny, skippedAny bool, err error) {
	entries, err := os.ReadDir(extDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		plan.pruneDirs = append(plan.pruneDirs, extDir)
		return true, false, nil
	}
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(extDir, name)
		rel := "amq-root/extensions/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, false, err
		}
		if name == "corex" && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			rem, sk, err := planCorexExtensionDir(plan, full)
			if err != nil {
				return false, false, err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
			continue
		}
		plan.Skipped = append(plan.Skipped, rel)
		skippedAny = true
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, extDir)
	}
	return removedAny, skippedAny, nil
}

func planCorexExtensionDir(plan *ResetPlan, corexExtDir string) (removedAny, skippedAny bool, err error) {
	entries, err := os.ReadDir(corexExtDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		plan.pruneDirs = append(plan.pruneDirs, corexExtDir)
		return true, false, nil
	}
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(corexExtDir, name)
		rel := "amq-root/extensions/corex/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
			continue
		}
		if name == "notifications.lock" && info.Mode().IsRegular() {
			plan.removeFiles = append(plan.removeFiles, full)
			plan.Removed = append(plan.Removed, rel)
			removedAny = true
			continue
		}
		if info.IsDir() && knownCorexExtDirs[name] {
			rem, sk, err := planOwnedSubtreeFiles(plan, full, rel)
			if err != nil {
				return false, false, err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
			continue
		}
		plan.Skipped = append(plan.Skipped, rel)
		skippedAny = true
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, corexExtDir)
	}
	return removedAny, skippedAny, nil
}

// planOwnedSubtreeFiles walks a Corex-exclusive extension subtree using Lstat,
// scheduling regular files for individual os.Remove and skipping symlinks or
// special files. Directories are pruned bottom-up only when no skipped entries
// remain beneath them.
func planOwnedSubtreeFiles(plan *ResetPlan, dirPath, relDir string) (removedAny, skippedAny bool, err error) {
	entries, err := os.ReadDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		plan.pruneDirs = append(plan.pruneDirs, dirPath)
		return true, false, nil
	}
	for _, en := range entries {
		name := en.Name()
		full := filepath.Join(dirPath, name)
		rel := relDir + "/" + name
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			plan.Skipped = append(plan.Skipped, rel)
			skippedAny = true
			continue
		}
		if info.Mode().IsRegular() {
			plan.removeFiles = append(plan.removeFiles, full)
			plan.Removed = append(plan.Removed, rel)
			removedAny = true
			continue
		}
		if info.IsDir() {
			rem, sk, err := planOwnedSubtreeFiles(plan, full, rel)
			if err != nil {
				return false, false, err
			}
			removedAny = removedAny || rem
			skippedAny = skippedAny || sk
			continue
		}
		plan.Skipped = append(plan.Skipped, rel)
		skippedAny = true
	}
	if removedAny && !skippedAny {
		plan.pruneDirs = append(plan.pruneDirs, dirPath)
	}
	return removedAny, skippedAny, nil
}

func isOwnedTopLevelFile(name, fullPath string, exclusive bool) bool {
	switch name {
	case "trust.json":
		return isTrustBookRecord(fullPath)
	case "state-version.json":
		return true
	case "epic-lifecycle.lock", "epic-opening.lock", "lifecycle.lock", "roster-sweep.lock", "trust.lock":
		if exclusive {
			return true
		}
		info, err := os.Lstat(fullPath)
		return err == nil && info.Size() == 0
	default:
		return true
	}
}

func readJSONObject(path string) ([]byte, map[string]json.RawMessage, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxInspectRecordBytes+1))
	if err != nil || len(b) == 0 || len(b) > maxInspectRecordBytes {
		return nil, nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil || len(obj) == 0 {
		return nil, nil, false
	}
	return b, obj, true
}

func hasOnlyKeys(obj map[string]json.RawMessage, allowed map[string]bool) bool {
	if len(obj) == 0 {
		return false
	}
	for k := range obj {
		if !allowed[k] {
			return false
		}
	}
	return true
}

func isKnownKind(k core.Kind) bool {
	switch k {
	case core.Claude, core.Codex, core.Agy, core.Pi:
		return true
	default:
		return false
	}
}

func isKnownWindowMode(m core.WindowMode) bool {
	switch m {
	case core.WindowAuto, core.WindowManual, legacyCrewTab, legacyNarratorTab:
		return true
	default:
		return false
	}
}

func readVerifiedIdentityHandle(name, fullPath string) (string, bool) {
	stem, ok := strings.CutSuffix(name, ".json")
	if !ok || stem == "" {
		return "", false
	}
	b, _, ok := readJSONObject(fullPath)
	if !ok {
		return "", false
	}
	var id Identity
	if err := json.Unmarshal(b, &id); err != nil {
		return "", false
	}
	if id.Handle == "" || fileKey(string(id.Handle)) != stem || !isKnownKind(id.Kind) {
		return "", false
	}
	return string(id.Handle), true
}

func isIdentityRecord(name, fullPath string) bool {
	_, ok := readVerifiedIdentityHandle(name, fullPath)
	return ok
}

func readVerifiedLeaseHandle(name, fullPath string) (string, bool) {
	stem, ok := strings.CutSuffix(name, ".json")
	if !ok || stem == "" {
		return "", false
	}
	b, _, ok := readJSONObject(fullPath)
	if !ok {
		return "", false
	}
	var l Lease
	if err := json.Unmarshal(b, &l); err != nil {
		return "", false
	}
	if l.Handle == "" || fileKey(string(l.Handle)) != stem {
		return "", false
	}
	if l.BlockID == "" && l.Server == "" && l.Epoch <= 0 && l.AcquiredAt.IsZero() {
		return "", false
	}
	return string(l.Handle), true
}

func isLeaseRecord(name, fullPath string) bool {
	_, ok := readVerifiedLeaseHandle(name, fullPath)
	return ok
}

var tabRecordKeys = map[string]bool{
	"window_id":  true,
	"session_id": true,
	"mode":       true,
	"last_label": true,
	"crew":       true, // legacy tab field
}

func isTabRecord(name, fullPath string) bool {
	stem, ok := strings.CutSuffix(name, ".json")
	if !ok || stem == "" {
		return false
	}
	b, obj, ok := readJSONObject(fullPath)
	if !ok || !hasOnlyKeys(obj, tabRecordKeys) {
		return false
	}
	var tab Tab
	if err := json.Unmarshal(b, &tab); err != nil {
		return false
	}
	return tab.WindowID != "" && fileKey(tab.WindowID) == stem && isKnownWindowMode(tab.Mode)
}

var turnMarkKeys = map[string]bool{
	"at":     true,
	"by":     true,
	"detail": true,
}

func isTurnErrorRecord(name, fullPath string) bool {
	if !hasNonEmptySuffix(name, ".json") {
		return false
	}
	b, obj, ok := readJSONObject(fullPath)
	if !ok || !hasOnlyKeys(obj, turnMarkKeys) {
		return false
	}
	var te TurnError
	if err := json.Unmarshal(b, &te); err != nil {
		return false
	}
	return !te.At.IsZero() && te.By != ""
}

func isTurnLimitRecord(name, fullPath string) bool {
	if !hasNonEmptySuffix(name, ".json") {
		return false
	}
	b, obj, ok := readJSONObject(fullPath)
	if !ok || !hasOnlyKeys(obj, turnMarkKeys) {
		return false
	}
	var tl TurnLimit
	if err := json.Unmarshal(b, &tl); err != nil {
		return false
	}
	return !tl.At.IsZero() && tl.By != ""
}

var summonRecordKeys = map[string]bool{
	"parent":  true,
	"depth":   true,
	"for":     true,
	"resume":  true,
	"server":  true,
	"block":   true,
	"session": true,
	"at":      true,
}

func isSummonRecord(name, fullPath string) bool {
	if !hasNonEmptySuffix(name, ".json") {
		return false
	}
	b, obj, ok := readJSONObject(fullPath)
	if !ok || !hasOnlyKeys(obj, summonRecordKeys) {
		return false
	}
	var sm Summon
	if err := json.Unmarshal(b, &sm); err != nil {
		return false
	}
	return sm.Session != "" && !sm.At.IsZero() && (sm.For != "" || sm.Parent != "")
}

var reservationRecordKeys = map[string]bool{
	"handle": true,
	"kind":   true,
	"at":     true,
}

func isReservationRecord(name, fullPath string) bool {
	if !hasNonEmptySuffix(name, ".json") {
		return false
	}
	b, obj, ok := readJSONObject(fullPath)
	if !ok || !hasOnlyKeys(obj, reservationRecordKeys) {
		return false
	}
	var r Reservation
	if err := json.Unmarshal(b, &r); err != nil {
		return false
	}
	return r.Handle != "" && isKnownKind(r.Kind) && !r.At.IsZero()
}

var ledgerRecordKeys = map[string]bool{
	"announced": true,
	"at":        true,
}

func isLedgerRecord(fullPath string) bool {
	b, obj, ok := readJSONObject(fullPath)
	if !ok || !hasOnlyKeys(obj, ledgerRecordKeys) {
		return false
	}
	if _, hasAnn := obj["announced"]; !hasAnn {
		return false
	}
	if _, hasAt := obj["at"]; !hasAt {
		return false
	}
	var doc struct {
		Announced []string  `json:"announced"`
		At        time.Time `json:"at"`
	}
	return json.Unmarshal(b, &doc) == nil
}

var healthMarkKeys = map[string]bool{
	"health_by":     true,
	"last_hung_id":  true,
	"last_stall_at": true,
	"blocked_since": true,
	"blocked_told":  true,
	"blocked_by":    true,
}

func isHealthMarkRecord(fullPath string) bool {
	b, obj, ok := readJSONObject(fullPath)
	if !ok || !hasOnlyKeys(obj, healthMarkKeys) {
		return false
	}
	var m HealthMark
	return json.Unmarshal(b, &m) == nil
}

func isEpisodeRecord(name, fullPath string) bool {
	stem, ok := strings.CutSuffix(name, ".json")
	if !ok || stem == "" {
		return false
	}
	b, _, ok := readJSONObject(fullPath)
	if !ok {
		return false
	}
	var ep core.Episode
	if err := json.Unmarshal(b, &ep); err != nil {
		return false
	}
	return ep.ID != "" && ep.Handle != "" && ep.Block != "" && fileKey(ep.Block) == stem && !ep.StartedAt.IsZero()
}

var turnRecordKeys = map[string]bool{
	"seq":            true,
	"phase":          true,
	"at":             true,
	"incarnation":    true,
	"session_id":     true,
	"prompt":         true,
	"pending_thrash": true,
}

func isTurnRecord(fullPath string) bool {
	b, obj, ok := readJSONObject(fullPath)
	if !ok || !hasOnlyKeys(obj, turnRecordKeys) {
		return false
	}
	var rec TurnRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return false
	}
	return (rec.Phase == core.TurnWorking || rec.Phase == core.TurnIdle) && !rec.At.IsZero()
}

func isConsultRecord(name, fullPath string) bool {
	stem, ok := strings.CutSuffix(name, ".json")
	if !ok || stem == "" {
		return false
	}
	b, _, ok := readJSONObject(fullPath)
	if !ok {
		return false
	}
	var r ConsultReceipt
	if err := json.Unmarshal(b, &r); err != nil {
		return false
	}
	return r.ID != "" && fileKey(r.ID) == stem && r.SessionID != "" && (r.State == ConsultPending || r.State == ConsultBound)
}

func isInjectJSONL(fullPath string) bool {
	f, err := os.Open(fullPath)
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxInspectRecordBytes+1))
	if err != nil || len(b) == 0 || len(b) > maxInspectRecordBytes {
		return false
	}
	validLines := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var a core.Attempt
		if err := json.Unmarshal([]byte(line), &a); err != nil || a.At.IsZero() || a.Outcome.Progress == "" {
			return false
		}
		validLines++
	}
	return validLines > 0
}

var trustBookKeys = map[string]bool{
	"grants": true,
	"roots":  true,
}

func isTrustBookRecord(fullPath string) bool {
	_, obj, ok := readJSONObject(fullPath)
	return ok && hasOnlyKeys(obj, trustBookKeys)
}

func isAMQConfigJSON(fullPath string) bool {
	b, obj, ok := readJSONObject(fullPath)
	if !ok {
		return false
	}
	if _, hasAgents := obj["agents"]; !hasAgents {
		return false
	}
	var cfg struct {
		Agents []string `json:"agents"`
	}
	return json.Unmarshal(b, &cfg) == nil
}

func readAMQConfigAgents(configPath string) map[string]bool {
	out := map[string]bool{}
	b, obj, ok := readJSONObject(configPath)
	if !ok {
		return out
	}
	if _, hasAgents := obj["agents"]; !hasAgents {
		return out
	}
	var cfg struct {
		Agents []string `json:"agents"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return out
	}
	for _, a := range cfg.Agents {
		if a != "" {
			out[a] = true
		}
	}
	return out
}

func hasAMQMailboxMarker(agentDir string) bool {
	for _, sub := range []string{"inbox", "outbox", "dlq", "receipts"} {
		if info, err := os.Lstat(filepath.Join(agentDir, sub)); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			return true
		}
	}
	for _, f := range []string{".wake.target", ".wake.settings"} {
		if info, err := os.Lstat(filepath.Join(agentDir, f)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func isAMQWakeFile(name string) bool {
	return strings.HasPrefix(name, ".wake.") && len(name) > len(".wake.")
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

func hiddenLockStem(name string) (string, bool) {
	if !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".lock") || len(name) <= len("..lock") {
		return "", false
	}
	return name[1 : len(name)-len(".lock")], true
}
