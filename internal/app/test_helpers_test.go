package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

func quarantineReason(s store.Store, h core.Handle, id string) (store.Quarantined, error) {
	var q store.Quarantined
	path := strings.TrimSuffix(s.QuarantinedMessagePath(h, id), ".md") + ".json"
	b, err := os.ReadFile(path)
	if err != nil {
		return q, err
	}
	return q, json.Unmarshal(b, &q)
}

func amqAgents(root string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(root, "meta", "config.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Agents []string `json:"agents"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("decode amq config: %w", err)
	}
	return cfg.Agents, nil
}

func amqSend(ctx context.Context, p amq.Poster, root, from, to, subject, body string) error {
	_, _, err := p.Post(ctx, root, "send", "--me", from, "--to", to, "--kind", "status", "--priority", "normal", "--subject", subject, "--body", body)
	return err
}
