package prefs

import "slices"

// KeyAction is one move the keyboard can make.
type KeyAction string

const (
	KeyMoveLeft  KeyAction = "move_left"
	KeyMoveRight KeyAction = "move_right"
	KeySoftDrop  KeyAction = "soft_drop"
	KeyRotateCW  KeyAction = "rotate_cw"
	KeyRotateCCW KeyAction = "rotate_ccw"
	KeyRotate180 KeyAction = "rotate_180"
	KeyHardDrop  KeyAction = "hard_drop"
	KeyHold      KeyAction = "hold"
)

// KeyActions is every action, in the legend's order. When a saved file names one
// key twice, the earlier action keeps it.
var KeyActions = []KeyAction{KeyMoveLeft, KeyMoveRight, KeySoftDrop, KeyRotateCW, KeyRotateCCW, KeyRotate180, KeyHardDrop, KeyHold}

// Keymap is each action's keys, by Gio's names ("A", "←", "Space"), in the
// legend's order. Every action has at least one and no key makes two moves.
type Keymap map[KeyAction][]string

func DefaultKeymap() Keymap {
	return Keymap{
		KeyMoveLeft:  {"←", "A"},
		KeyMoveRight: {"→", "D"},
		KeySoftDrop:  {"↓", "S"},
		KeyRotateCW:  {"↑", "W"},
		KeyRotateCCW: {"X", "Ctrl"},
		KeyRotate180: {"Z"},
		KeyHardDrop:  {"Space"},
		KeyHold:      {"C", "Shift"},
	}
}

// reservedKeys are the UI's, Tab and Escape, and the platform's.
var reservedKeys = map[string]bool{
	"Tab": true, "⎋": true, "⌘": true, "Alt": true, "Super": true, "Back": true,
}

// KeyBindable reports whether name is a key a move may be bound to.
func KeyBindable(name string) bool {
	return name != "" && !reservedKeys[name]
}

func (k Keymap) Clone() Keymap {
	c := make(Keymap, len(k))
	for act, keys := range k {
		c[act] = slices.Clone(keys)
	}
	return c
}

// ActionOf is the action the key name makes, "" for none.
func (k Keymap) ActionOf(name string) KeyAction {
	for _, act := range KeyActions {
		if slices.Contains(k[act], name) {
			return act
		}
	}
	return ""
}

// LoadKeymap reads the saved bindings, normalized: the defaults when there are
// none or, with the error, when they do not read.
func LoadKeymap() (Keymap, error) {
	var k Keymap // not the defaults: Normalize has to know what the file named
	if err := load(keymapStore, &k); err != nil {
		return DefaultKeymap(), err
	}
	return k.Normalize(), nil
}

// SaveKeymap writes the bindings, normalized.
func SaveKeymap(k Keymap) error { return save(keymapStore, k.Normalize()) }

// Normalize makes whole a scheme written by hand or by an earlier release. An
// action k does not name, newer than the file, takes its default keys before
// any other. Each action k names has as many slots as by default: one unfilled,
// or filled with a reserved or taken key, gets the slot's default if that is
// free and goes otherwise. If that leaves an action without a key, the defaults
// come back whole.
func (k Keymap) Normalize() Keymap {
	def := DefaultKeymap()
	out := make(Keymap, len(def))
	used := map[string]bool{}
	for _, act := range KeyActions {
		if _, named := k[act]; named {
			continue
		}
		out[act] = def[act]
		for _, name := range def[act] {
			used[name] = true
		}
	}
	for _, act := range KeyActions {
		saved, named := k[act]
		if !named {
			continue
		}
		var keys []string
		for i, dflt := range def[act] {
			name := ""
			if i < len(saved) {
				name = saved[i]
			}
			if !KeyBindable(name) || used[name] {
				name = dflt
			}
			if used[name] {
				continue
			}
			used[name] = true
			keys = append(keys, name)
		}
		if len(keys) == 0 {
			return def
		}
		out[act] = keys
	}
	return out
}
