//go:build !js

package nats

import "github.com/nats-io/nats.go"

func transportOptions(url string) (string, []nats.Option) {
	return url, nil
}

// Dialable reports whether this build can dial url: nats.go speaks every
// scheme.
func Dialable(string) bool { return true }
