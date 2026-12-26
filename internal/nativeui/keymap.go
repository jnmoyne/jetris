package nativeui

import (
	"slices"
	"strings"

	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/prefs"
)

// The key bindings: the player's scheme (prefs.Keymap), which every line of the
// lobby's KEYS legend opens a dialog on.

// keyLine is one line of the KEYS legend and the actions behind it.
type keyLine struct {
	title   string // the dialog's title
	move    string // the legend's move column
	actions []prefs.KeyAction
}

// keyLines is the legend in order; keysLine indexes it.
var keyLines = []keyLine{
	{"MOVE", "move · hold slides", []prefs.KeyAction{prefs.KeyMoveLeft, prefs.KeyMoveRight}},
	{"SOFT DROP", "soft drop · hold falls", []prefs.KeyAction{prefs.KeySoftDrop}},
	{"ROTATE CW", "rotate CW", []prefs.KeyAction{prefs.KeyRotateCW}},
	{"ROTATE CCW", "rotate CCW", []prefs.KeyAction{prefs.KeyRotateCCW}},
	{"ROTATE 180", "rotate 180", []prefs.KeyAction{prefs.KeyRotate180}},
	{"HARD DROP", "hard drop", []prefs.KeyAction{prefs.KeyHardDrop}},
	{"HOLD", "hold", []prefs.KeyAction{prefs.KeyHold}},
}

// Array sizes and the hold line's index, pinned to keyLines by TestKeyLines.
const (
	keyLineCount = 7
	keyHoldLine  = 6
)

// The most keys one action has, and the most actions one line has, which size
// the dialog's slot buttons.
const (
	keySlotsMax        = 2
	keyLineActionsMax  = 2
	keySlotButtonCount = keySlotsMax * keyLineActionsMax
)

// keyActionLabels names the actions in the dialog.
var keyActionLabels = map[prefs.KeyAction]string{
	prefs.KeyMoveLeft:  "move left",
	prefs.KeyMoveRight: "move right",
	prefs.KeySoftDrop:  "soft drop",
	prefs.KeyRotateCW:  "rotate CW",
	prefs.KeyRotateCCW: "rotate CCW",
	prefs.KeyRotate180: "rotate 180",
	prefs.KeyHardDrop:  "hard drop",
	prefs.KeyHold:      "hold",
}

// keyLabel is a key's name as the legend prints it.
func keyLabel(name string) string { return strings.ToUpper(name) }

// keyBinds is the scheme in play and its reverse, for the dispatch.
type keyBinds struct {
	km     prefs.Keymap
	action map[key.Name]prefs.KeyAction
}

func newKeyBinds(km prefs.Keymap) keyBinds {
	b := keyBinds{km: km.Normalize(), action: map[key.Name]prefs.KeyAction{}}
	for _, act := range prefs.KeyActions {
		for _, n := range b.km[act] {
			b.action[key.Name(n)] = act
		}
	}
	return b
}

func (b keyBinds) actionFor(name key.Name) (prefs.KeyAction, bool) {
	act, ok := b.action[name]
	return act, ok
}

// names is every bound key, for the board's filters.
func (b keyBinds) names() []key.Name {
	var ns []key.Name
	for _, act := range prefs.KeyActions {
		for _, n := range b.km[act] {
			ns = append(ns, key.Name(n))
		}
	}
	return ns
}

// lineKeys is the legend's key column for line i, slot by slot across its
// actions: "← → A D".
func (b keyBinds) lineKeys(i int) string {
	var parts []string
	for slot := range keySlotsMax {
		for _, act := range keyLines[i].actions {
			if keys := b.km[act]; slot < len(keys) {
				parts = append(parts, keyLabel(keys[slot]))
			}
		}
	}
	return strings.Join(parts, " ")
}

// SetKeymap puts a scheme in play. Call it before Run.
func (a *App) SetKeymap(km prefs.Keymap) { a.keys = newKeyBinds(km) }

// rebind puts km in play, disarms the slot and saves. A failed save is silent:
// the bindings still drive this session.
func (a *App) rebind(km prefs.Keymap) {
	a.SetKeymap(km)
	a.keysSlot, a.keysErr = -1, ""
	if a.keymapSave != nil {
		_ = a.keymapSave(a.keys.km)
	}
}

// --- the dialog ---

// handleKeysModal runs the legend's lines and the dialog, and reports whether
// the dialog is up. Under another modal a line's press is spent, not answered.
// A key button arms its slot, and the next key pressed goes into it (bindSlot).
// Escape disarms the slot, or closes the dialog when none is armed.
// While up, the dialog holds the keyboard. Its filter names no key, which in
// Gio matches every key no other filter takes, less the ⌘ and Alt chords.
func (a *App) handleKeysModal(gtx C, modal bool) bool {
	for i := range a.keysLineBtns {
		if a.keysLineBtns[i].Clicked(gtx) && !modal {
			a.keysLine, a.keysSlot, a.keysErr = i, -1, ""
		}
	}
	if a.keysLine < 0 {
		return false
	}
	if a.keysDoneBtn.Clicked(gtx) {
		a.keysLine = -1
		return false
	}
	if a.keysResetBtn.Clicked(gtx) {
		a.resetLineKeys(a.keysLine)
	}
	for i := range a.keysSlotBtns {
		if a.keysSlotBtns[i].Clicked(gtx) {
			a.keysSlot, a.keysErr = i, ""
		}
	}
	tag := &a.keysTag
	if !gtx.Source.Focused(tag) {
		gtx.Source.Execute(key.FocusCmd{Tag: tag})
	}
	for ke := range drain[key.Event](gtx, key.FocusFilter{Target: tag},
		key.Filter{Focus: tag, Optional: key.ModShift | key.ModCtrl}) {
		if ke.State != key.Press || a.keysLine < 0 {
			continue
		}
		switch {
		case ke.Name == key.NameEscape && a.keysSlot >= 0:
			a.keysSlot, a.keysErr = -1, ""
		case ke.Name == key.NameEscape:
			a.keysLine = -1
		case a.keysSlot >= 0:
			a.bindSlot(a.keysLine, a.keysSlot, string(ke.Name))
		}
	}
	return a.keysLine >= 0
}

// slotAction is the action and key index behind a slot button of line i; ok is
// false for a button the line does not use.
func slotAction(i, slot int) (act prefs.KeyAction, k int, ok bool) {
	j, k := slot/keySlotsMax, slot%keySlotsMax
	if j >= len(keyLines[i].actions) {
		return "", 0, false
	}
	return keyLines[i].actions[j], k, true
}

// bindSlot puts name into a slot of line i and saves. A reserved key, or
// another move's, is refused and the slot stays armed; the slot's own key just
// disarms it.
func (a *App) bindSlot(i, slot int, name string) {
	act, k, ok := slotAction(i, slot)
	if !ok || k >= len(a.keys.km[act]) {
		a.keysSlot = -1
		return
	}
	if !prefs.KeyBindable(name) {
		a.keysErr = keyLabel(name) + " is reserved"
		return
	}
	if a.keys.km[act][k] == name {
		a.keysSlot, a.keysErr = -1, ""
		return
	}
	if other := a.keys.km.ActionOf(name); other != "" {
		a.keysErr = keyLabel(name) + " is already used for " + keyActionLabels[other]
		return
	}
	km := a.keys.km.Clone()
	km[act][k] = name
	a.rebind(km)
}

// resetLineKeys puts line i's default keys back, except one that a move outside
// the line has taken.
func (a *App) resetLineKeys(i int) {
	km := a.keys.km.Clone()
	def := prefs.DefaultKeymap()
	actions := keyLines[i].actions
	for _, act := range actions {
		for k, dflt := range def[act] {
			if other := km.ActionOf(dflt); k < len(km[act]) && (other == "" || slices.Contains(actions, other)) {
				km[act][k] = dflt
			}
		}
	}
	a.rebind(km)
}

// keysOverlay is the dialog, centered in the window.
func (a *App) keysOverlay(gtx C) D {
	line := keyLines[a.keysLine]
	kids := []layout.FlexChild{
		layout.Rigid(a.pixel(unit.Sp(13), line.title+" KEYS", colAccent).Layout),
		layout.Rigid(spacer(8)),
		layout.Rigid(a.body("Click a key, then press the one to use in its place. Any key that makes no other move will do.", colMuted)),
		layout.Rigid(spacer(14)),
	}
	// The names get a column as wide as the widest, so the buttons line up.
	nameW := 0
	for _, act := range line.actions {
		nameW = max(nameW, a.pixelWidth(gtx, unit.Sp(9), keyActionLabels[act]))
	}
	for j, act := range line.actions {
		row := []layout.FlexChild{
			layout.Rigid(func(gtx C) D {
				gtx.Constraints.Min.X = nameW + gtx.Dp(12)
				return a.pixel(unit.Sp(9), keyActionLabels[act], colFg).Layout(gtx)
			}),
		}
		for k, name := range a.keys.km[act] {
			slot := j*keySlotsMax + k
			label, armed := keyLabel(name), slot == a.keysSlot
			if armed {
				label = "PRESS A KEY"
			}
			row = append(row,
				layout.Rigid(hSpacer(8)),
				layout.Rigid(func(gtx C) D { return a.keyButton(gtx, &a.keysSlotBtns[slot], label, armed) }),
			)
		}
		kids = append(kids, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx, row...)
			})
		}))
	}
	kids = append(kids, layout.Rigid(spacer(10)))
	switch {
	case a.keysErr != "":
		kids = append(kids, layout.Rigid(a.body(a.keysErr, colErr)))
	case a.keysSlot >= 0:
		kids = append(kids, layout.Rigid(a.body("Waiting for a key… Esc cancels.", colMuted)))
	}
	kids = append(kids,
		layout.Rigid(spacer(16)),
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx C) D { return a.secondaryButton(gtx, &a.keysResetBtn, "Defaults") }),
				layout.Rigid(hSpacer(10)),
				layout.Rigid(func(gtx C) D { return a.primaryButton(gtx, &a.keysDoneBtn, "Done") }),
			)
		}),
	)
	// The key target is this area's tag: a tag holds the keys only while the
	// frame's ops carry it.
	return pointerArea(gtx, &a.keysTag, func(gtx C) D {
		return modalBox(gtx, 460, 22, colAccent, func(gtx C) D {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
		})
	})
}

// keyButton is one key of the dialog, gold while its slot is armed.
func (a *App) keyButton(gtx C, btn *widget.Clickable, label string, armed bool) D {
	col := colAccent
	if armed {
		col = colGold
	}
	return widget.Border{Color: col, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
		b := pixelize(material.Button(a.th, btn, label))
		b.Background = colPanel
		b.Color = col
		b.TextSize = unit.Sp(9)
		b.Inset = layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(10), Right: unit.Dp(10)}
		return b.Layout(gtx)
	})
}
