//go:build !js && !linux && !windows && !(darwin && cgo)

package gamepad

// noSource never has a pad: macOS without cgo, or a platform without a backend.
type noSource struct{ queue }

// Open returns the platform's Source.
func Open() Source { return &noSource{} }

func (n *noSource) Start(wake func()) { n.setWake(wake) }
func (n *noSource) Stop()             {}
