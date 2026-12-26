//go:build !js

package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"jetris/internal/nativeui"
)

// watchSignals shuts the app down on Ctrl-C, which Gio's main loop ignores.
func watchSignals(a *nativeui.App) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	fmt.Println("\nShutting down...")
	a.Shutdown()
	os.Exit(0)
}
