//go:build js

package nativeui

import natspkg "jetris/internal/nats"

// The wording for URLs the browser cannot dial. A page served over https can
// open only wss:// sockets (mixed content), one served over http ws:// too.
var (
	addURLHint     = "ws://host:4223"                               // the add form's placeholder
	undialableHint = "needs ws:// or wss://"                        // the greyed row's readout
	undialableErr  = "a browser can only dial ws:// or wss:// URLs" // why a URL was refused
)

func init() {
	if natspkg.SecurePage() {
		addURLHint = "wss://host:443"
		undialableHint = "needs wss:// (this page is https)"
		undialableErr = "an https page can only dial wss:// URLs"
	}
}
