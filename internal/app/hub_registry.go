package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/hub"
)

// The per-UID operator Hub configuration registry. Like the consult and agent
// fence registries (consult_registry.go, agent_registry.go), it lives under
// build-time FenceRoot with no environment-variable override
// (/tmp/corex-hubs-<uid>, mode 0700). Human-gated commands (`hub add`,
// `hub remove`, `install setup`) record the operator's config.toml path here
// so personal-role admission in Env.takeRole cannot be steered by a caller's
// ME_HUB, XDG_CONFIG_HOME, or HOME environment variables while still honoring
// operator-selected custom XDG config locations. When no registry entry exists,
// admission reads the OS account's real home directory via user.Current()
// (passwd database, ignoring HOME and XDG_CONFIG_HOME).

func hubRegistryDir() string {
	return filepath.Join(FenceRoot, "corex-hubs-"+strconv.Itoa(os.Getuid()))
}

func (e Env) hubRegistryDir() string {
	if e.HubRegistryDir != "" {
		return e.HubRegistryDir
	}
	return hubRegistryDir()
}

type hubConfigEntry struct {
	Config string `json:"config"`
}

// RecordOperatorHubConfig records the operator's config.toml path in the
// environment-independent per-UID hub registry. Call only from HumanGate-
// protected commands (hub add, hub remove, install setup).
func RecordOperatorHubConfig(configPath string) error {
	return recordOperatorHubConfig(hubRegistryDir(), configPath)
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

func (e Env) readOperatorHubConfig() (string, bool, error) {
	dir, ok, err := checkedRegistryFor(e.hubRegistryDir(), "hub config")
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
	u, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("resolve operator home directory: %w", err)
	}
	return u.HomeDir, nil
}

// operatorHubDirs resolves the operator-authorized Hub directories for role
// admission without consulting the invoking command's environment (ME_HUB,
// XDG_CONFIG_HOME, or HOME).
func (e Env) operatorHubDirs() ([]hub.Dir, error) {
	regCfg, hasReg, err := e.readOperatorHubConfig()
	if err != nil {
		return nil, err
	}
	home, homeErr := e.operatorHome()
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
