//go:build !js

package nativeui

import (
	"gioui.org/app"
	"gioui.org/layout"
)

// The hooks of the browser build (view_js.go). The desktop backends need none
// of them: keys arrive while the window is active, and input is delivered
// between frames.
func (a *App) attachView(app.ViewEvent) {}

func (a *App) touchDebugFrame()        {}
func (a *App) frameBegin()             {}
func (a *App) frameEnd(layout.Context) {}

type browserView struct{}
