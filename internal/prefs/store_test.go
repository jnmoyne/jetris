//go:build !js

package prefs

import (
	"os"
	"path/filepath"
	"testing"
)

// tempStores points the stores at an empty directory.
func tempStores(t *testing.T) string {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	return dir
}

func writeStoreText(t *testing.T, name, text string) {
	t.Helper()
	if err := writeStore(name, []byte(text)); err != nil {
		t.Fatal(err)
	}
}

// The files' names are fixed: players have them.
func TestStoreFiles(t *testing.T) {
	dir := tempStores(t)
	for _, err := range []error{
		SaveFavorites(nil), SaveHandling(DefaultHandling()), SaveKeymap(DefaultKeymap()),
		SavePanels(DefaultPanels()), SaveVoice(DefaultVoice()),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"favorites", "favorites-seeded", "handling", "keys", "panels", "voice"} {
		if _, err := os.Stat(filepath.Join(dir, "jetris", name+".json")); err != nil {
			t.Error(err)
		}
	}
}
