//go:build !js

package nats

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ListContexts returns the sorted names of the NATS CLI's contexts and the
// selected one, "" if it has no file. It looks where orbit's natscontext,
// which has no lister, does. A missing directory is no error.
func ListContexts() (names []string, selected string, err error) {
	parent, err := contextsParent()
	if err != nil {
		return nil, "", err
	}

	entries, err := os.ReadDir(filepath.Join(parent, "nats", "context"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".json"); ok && !e.IsDir() {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	if b, err := os.ReadFile(filepath.Join(parent, "nats", "context.txt")); err == nil {
		if sel := strings.TrimSpace(string(b)); slices.Contains(names, sel) {
			selected = sel
		}
	}
	return names, selected, nil
}

// contextsParent is the directory of the CLI's nats/ directory.
func contextsParent() (string, error) {
	if parent := os.Getenv("XDG_CONFIG_HOME"); parent != "" {
		return parent, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config"), nil
}

// ContextURL returns a context's server URL for display, "" if unreadable.
func ContextURL(name string) string {
	parent, err := contextsParent()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(parent, "nats", "context", name+".json"))
	if err != nil {
		return ""
	}
	var ctx struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(data, &ctx); err != nil {
		return ""
	}
	return strings.TrimSpace(ctx.URL)
}
