//go:build !js

package prefs

import (
	"errors"
	"os"
	"path/filepath"
)

// The desktop's stores, files under ConfigDir.
const (
	favoritesStore = "favorites.json"
	seededStore    = "favorites-seeded.json"
	handlingStore  = "handling.json"
	keymapStore    = "keys.json"
	panelsStore    = "panels.json"
	voiceStore     = "voice.json"
)

// ConfigDir is jetris/ under the directory the NATS CLI keeps its contexts in:
// $XDG_CONFIG_HOME, else ~/.config. It may not exist yet.
func ConfigDir() (string, error) {
	parent := os.Getenv("XDG_CONFIG_HOME")
	if parent == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		parent = filepath.Join(home, ".config")
	}
	return filepath.Join(parent, "jetris"), nil
}

// readStore reads a store; found is false when there is none.
func readStore(name string) (data []byte, found bool, err error) {
	dir, err := ConfigDir()
	if err != nil {
		return nil, false, err
	}
	data, err = os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func writeStore(name string, data []byte) error {
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), data, 0o644)
}
