package app

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/hub"
)

// The per-UID operator Hub configuration registry. Human-gated commands
// (`hub add`, `hub remove`, `install setup`) record the operator's config.toml
// path here so personal-role admission in Env.takeRole cannot be steered by a
// caller's ME_HUB, XDG_CONFIG_HOME, or HOME environment variables while still
// honoring operator-selected custom XDG config locations.
//
// In production (FenceRoot == "/tmp"), the selection is stored durably under
// the OS account's real home directory (<passwdHome>/.config/corex/operator-hub,
// mode 0700), surviving /tmp wipes and reboots; if the account has no passwd
// entry (for example a UID-less Linux container), it falls back to FenceRoot.
// Test suites isolate FenceRoot or Env.HubRegistryDir so tests never touch the
// host user's home directory.

const defaultFenceRoot = "/tmp"

func operatorHubRegistryDirFor(fenceRoot, home string, homeErr error) string {
	if fenceRoot == defaultFenceRoot && homeErr == nil && home != "" {
		return filepath.Join(home, ".config", "corex", "operator-hub")
	}
	return filepath.Join(fenceRoot, "corex-hubs-"+strconv.Itoa(os.Getuid()))
}

func (e Env) hubRegistryDirWithHome(home string, homeErr error) string {
	if e.HubRegistryDir != "" {
		return e.HubRegistryDir
	}
	return operatorHubRegistryDirFor(FenceRoot, home, homeErr)
}

type hubConfigEntry struct {
	Config string `json:"config"`
}

// RecordOperatorHubConfig records the operator's config.toml path in the
// environment-independent per-UID hub registry. Call only from HumanGate-
// protected commands (hub add, hub remove, install setup).
func RecordOperatorHubConfig(configPath string) error {
	home, homeErr := defaultOperatorHome()
	return recordOperatorHubConfig(operatorHubRegistryDirFor(FenceRoot, home, homeErr), configPath)
}

func recordOperatorHubConfig(dir, configPath string) error {
	if configPath == "" {
		return errors.New("empty operator hub config path")
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, _, err := checkedRegistryFor(dir, "hub config"); err != nil {
		return err
	}
	target := filepath.Join(dir, "config.json")
	if st, err := os.Lstat(target); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return fmt.Errorf("the hub config registry entry %s is not a regular file", target)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b, err := json.Marshal(hubConfigEntry{Config: abs})
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(target, b)
}

func readOperatorHubConfigFrom(regDir string) (string, bool, error) {
	dir, ok, err := checkedRegistryFor(regDir, "hub config")
	if err != nil || !ok {
		return "", false, err
	}
	target := filepath.Join(dir, "config.json")
	st, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() || !ok || int(sys.Uid) != os.Getuid() || st.Mode().Perm()&0o077 != 0 {
		return "", false, fmt.Errorf("the hub config registry entry %s is not a private file of this user", target)
	}
	b, err := os.ReadFile(target)
	if err != nil {
		return "", false, err
	}
	var entry hubConfigEntry
	if err := json.Unmarshal(b, &entry); err != nil {
		return "", false, fmt.Errorf("parse hub config registry %s: %w", target, err)
	}
	if entry.Config == "" || !filepath.IsAbs(entry.Config) {
		return "", false, fmt.Errorf("hub config registry %s has invalid config path %q", target, entry.Config)
	}
	return entry.Config, true, nil
}

func (e Env) operatorHome() (string, error) {
	if e.OperatorHome != nil {
		return e.OperatorHome()
	}
	return defaultOperatorHome()
}

// lookupPasswdHomeFrom finds the home directory for numeric uid in an
// /etc/passwd-formatted stream without consulting any environment variables.
func lookupPasswdHomeFrom(r io.Reader, uid int) (string, error) {
	wantUID := strconv.Itoa(uid)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 7)
		if len(parts) < 6 || parts[0] == "" || parts[0][0] == '+' || parts[0][0] == '-' {
			continue
		}
		if parts[2] == wantUID {
			if parts[5] == "" || !filepath.IsAbs(parts[5]) {
				return "", fmt.Errorf("passwd entry for uid %d has invalid home directory %q", uid, parts[5])
			}
			return parts[5], nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("no passwd entry for uid %d", uid)
}

// operatorHubDirs resolves the operator-authorized Hub directories for role
// admission without consulting the invoking command's environment (ME_HUB,
// XDG_CONFIG_HOME, or HOME).
func (e Env) operatorHubDirs() ([]hub.Dir, error) {
	home, homeErr := e.operatorHome()
	regDir := e.hubRegistryDirWithHome(home, homeErr)
	regCfg, hasReg, err := readOperatorHubConfigFrom(regDir)
	if err != nil {
		return nil, err
	}
	if hasReg {
		if homeErr != nil {
			home = ""
		}
		return hub.ConfiguredDirsFrom(regCfg, home)
	}
	if homeErr != nil {
		return nil, homeErr
	}
	if home == "" {
		return nil, nil
	}
	return hub.ConfiguredDirsFrom(filepath.Join(home, ".config", "corex", "config.toml"), home)
}
