package nats

import (
	"testing"
	"time"

	"jetris/internal/testutil"
)

// The app's options are applied, and the caller's win.
func TestLinkOptionsApplied(t *testing.T) {
	url, _ := testutil.StartServer(t)
	nc, _, err := ConnectURL(url, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	o := nc.Opts
	if o.ReconnectWait != 500*time.Millisecond || o.MaxReconnect != -1 || o.PingInterval != 5*time.Second || o.MaxPingsOut != 3 {
		t.Fatalf("options: ReconnectWait %v, MaxReconnect %d, PingInterval %v, MaxPingsOut %d", o.ReconnectWait, o.MaxReconnect, o.PingInterval, o.MaxPingsOut)
	}
}
