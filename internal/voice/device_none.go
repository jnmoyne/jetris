//go:build !js && !cgo

package voice

// NewDevice returns no audio: miniaudio needs cgo, which this build (the
// Windows arm64 release, say) is without.
func NewDevice() Device {
	return &noDevice{}
}

type noDevice struct {
	io DeviceIO
}

func (d *noDevice) Open(io DeviceIO) error {
	d.io = io
	return ErrUnavailable
}

func (d *noDevice) SetCapture(bool) {
	d.io.CaptureState(false, ErrUnavailable)
}

func (*noDevice) Close() {}
