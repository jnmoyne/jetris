package nativeui

import (
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/widget"
)

// hintPlain asks a phone's keyboard for plain text without predictions,
// autocorrection or capitals. Gio names no such hint: HintAny and HintText turn
// all of those on, and HintURL and HintEmail give keyboards without a space
// bar. Every backend answers an unknown value with its plainest keyboard. It
// must also differ from HintAny, or the browser backend would not set the
// attributes on the first focus.
const hintPlain key.InputHint = 0x80

// enterKeyHint is the label for a phone keyboard's return key, an enterkeyhint
// HTML value, for the editor that has the focus.
func (a *App) enterKeyHint(gtx layout.Context) string {
	for _, ed := range []*widget.Editor{&a.loginEd, &a.connAddLabelEd, &a.connAddURLEd,
		&a.connNameEd, &a.connHostEd, &a.connPortEd, &a.connWSPortEd, &a.connHTTPPortEd} {
		if gtx.Focused(ed) {
			return "go"
		}
	}
	if gtx.Focused(&a.chatEd) || gtx.Focused(&a.gameChatEd) {
		return "send"
	}
	return "done"
}
