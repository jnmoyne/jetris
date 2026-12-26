//go:build !js

package prefs

import "testing"

func TestPanelsRoundTrip(t *testing.T) {
	tempStores(t)
	if p, err := LoadPanels(); err != nil || p != (Panels{false, true, true, true, false, true, true}) {
		t.Fatalf("fresh panels = %+v, %v, want only the menus hidden", p, err)
	}
	for _, want := range []Panels{
		{Menu: true, Opponents: true, LobbyMenu: true, LobbyChat: true},
		{}, // everything hidden is an answer too, not "nothing saved"
	} {
		if err := SavePanels(want); err != nil {
			t.Fatal(err)
		}
		if p, err := LoadPanels(); err != nil || p != want {
			t.Fatalf("reloaded panels = %+v, %v, want %+v", p, err, want)
		}
	}
}

func TestPanelsTolerantLoad(t *testing.T) {
	tempStores(t)
	// A switch newer than the file takes its default.
	writeStoreText(t, panelsStore, `{"opponents": false, "chat": false, "lobby_menu": true}`)
	want := DefaultPanels()
	want.Opponents, want.Chat, want.LobbyMenu = false, false, true
	if p, err := LoadPanels(); err != nil || p != want {
		t.Fatalf("panels from a partial file = %+v, %v, want %+v", p, err, want)
	}
	writeStoreText(t, panelsStore, "not json")
	if p, err := LoadPanels(); err == nil || p != DefaultPanels() {
		t.Fatalf("unparsable file: panels = %+v, %v, want the defaults and an error", p, err)
	}
}
