//go:build js

package nativeui

import "syscall/js"

// currentPageURL is this page's address without its query or fragment, the base
// of the share links built here.
func currentPageURL() string {
	loc := js.Global().Get("location")
	if !loc.Truthy() {
		return ""
	}
	return loc.Get("origin").String() + loc.Get("pathname").String()
}

// copyText puts text on the clipboard and reports whether that worked. The
// Clipboard API needs a secure context; a plain-http page falls back to
// execCommand("copy").
func copyText(gtx C, text string) bool {
	nav := js.Global().Get("navigator")
	if clip := nav.Get("clipboard"); clip.Truthy() && clip.Get("writeText").Truthy() {
		clip.Call("writeText", text)
		return true
	}
	doc := js.Global().Get("document")
	if !doc.Truthy() {
		return false
	}
	ta := doc.Call("createElement", "textarea")
	ta.Set("value", text)
	ta.Get("style").Set("position", "fixed")
	ta.Get("style").Set("opacity", "0")
	doc.Get("body").Call("appendChild", ta)
	ta.Call("select")
	ok := false
	if doc.Get("execCommand").Truthy() {
		ok = doc.Call("execCommand", "copy").Truthy()
	}
	doc.Get("body").Call("removeChild", ta)
	return ok
}
