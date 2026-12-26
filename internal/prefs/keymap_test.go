//go:build !js

package prefs

import (
	"reflect"
	"testing"
)

func TestKeymapRoundTrip(t *testing.T) {
	tempStores(t)

	k, err := LoadKeymap()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(k, DefaultKeymap()) {
		t.Fatalf("fresh keymap = %v, want the defaults %v", k, DefaultKeymap())
	}

	want := DefaultKeymap()
	want[KeyRotateCW] = []string{"↑", "K"}
	want[KeyHold] = []string{"H", "Shift"}
	if err := SaveKeymap(want); err != nil {
		t.Fatal(err)
	}
	k, err = LoadKeymap()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(k, want) {
		t.Fatalf("reloaded keymap = %v, want %v", k, want)
	}
}

func TestKeymapNormalize(t *testing.T) {
	k := Keymap{
		KeyMoveLeft:  {"Tab", "A"},            // Tab is reserved: the slot takes ←
		KeyMoveRight: {"→", "D", "E"},         // the extra slot goes
		KeySoftDrop:  {"A"},                   // A is move left's: ↓, and S comes back
		KeyRotateCCW: {"↑"},                   // ↑ is rotate CW's (absent, so it claimed its defaults first): X
		KeyHardDrop:  {""},                    // empty: Space
		KeyHold:      {"Space", "Shift", "Q"}, // Space is hard drop's: C
	}
	got := k.Normalize()
	if want := DefaultKeymap(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Normalize = %v, want %v", got, want)
	}

	// Every key of rotate CCW handed to move left, defaults included.
	k = Keymap{KeyMoveLeft: {"X", "Ctrl"}, KeyRotateCCW: {"X", "Ctrl"}}
	if got := k.Normalize(); !reflect.DeepEqual(got, DefaultKeymap()) {
		t.Fatalf("a starved action: Normalize = %v, want the defaults", got)
	}
}

// A file from before the half turn had a key, when Z was rotate CCW's and X
// rotate CW's third: the new action claims Z first, and the player's own
// choices stay.
func TestKeymapMigratesOldFile(t *testing.T) {
	old := func() Keymap {
		return Keymap{
			KeyMoveLeft:  {"←", "A"},
			KeyMoveRight: {"→", "D"},
			KeySoftDrop:  {"↓", "S"},
			KeyRotateCW:  {"↑", "W", "X"},
			KeyRotateCCW: {"Z", "Ctrl"},
			KeyHardDrop:  {"Space"},
			KeyHold:      {"C", "Shift"},
		}
	}
	if got := old().Normalize(); !reflect.DeepEqual(got, DefaultKeymap()) {
		t.Fatalf("the old defaults: Normalize = %v, want the new defaults", got)
	}
	k := old()
	k[KeyHold] = []string{"H", "Shift"}
	want := DefaultKeymap()
	want[KeyHold] = []string{"H", "Shift"}
	if got := k.Normalize(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the old defaults with H to hold: Normalize = %v, want %v", got, want)
	}
	k = old()
	k[KeyHold] = []string{"Z", "Shift"}
	k[KeyRotateCCW] = []string{"Q", "Ctrl"}
	want = DefaultKeymap()
	want[KeyRotateCCW] = []string{"Q", "Ctrl"}
	if got := k.Normalize(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Z on hold, Q on rotate CCW: Normalize = %v, want %v", got, want)
	}
	// Rotate CW's third slot is gone: a key in it is dropped.
	k = old()
	k[KeyRotateCW] = []string{"↑", "W", "K"}
	if got := k.Normalize(); !reflect.DeepEqual(got, DefaultKeymap()) {
		t.Fatalf("a third rotate CW key: Normalize = %v, want the new defaults", got)
	}
}

func TestKeymapBadFile(t *testing.T) {
	tempStores(t)
	writeStoreText(t, keymapStore, "not json")
	k, err := LoadKeymap()
	if err == nil {
		t.Fatal("a broken file loaded without an error")
	}
	if !reflect.DeepEqual(k, DefaultKeymap()) {
		t.Fatalf("a broken file gave %v, want the defaults", k)
	}
}

func TestKeymapActionOf(t *testing.T) {
	k := DefaultKeymap()
	for name, want := range map[string]KeyAction{"A": KeyMoveLeft, "Shift": KeyHold, "Z": KeyRotate180, "Q": ""} {
		if got := k.ActionOf(name); got != want {
			t.Errorf("ActionOf(%s) = %q, want %q", name, got, want)
		}
	}
	if KeyBindable("Tab") || KeyBindable("") || !KeyBindable("Q") || !KeyBindable("←") {
		t.Error("KeyBindable: Tab and the empty name are reserved, Q and ← are not")
	}
}
