//go:build !js

package nativeui

import (
	"io"
	"strings"

	"gioui.org/io/clipboard"
)

// currentPageURL is "": a desktop's share links go to webdist.DefaultPage.
func currentPageURL() string { return "" }

// copyText puts text on the system clipboard.
func copyText(gtx C, text string) bool {
	gtx.Execute(clipboard.WriteCmd{Type: "text/plain", Data: io.NopCloser(strings.NewReader(text))})
	return true
}
