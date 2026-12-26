//go:build js

package voice

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"syscall/js"
)

// The browser's audio is an AudioContext with the two AudioWorklet processors
// of worklet_js.go. It runs at the hardware's rate and Go resamples: Safari
// refuses a 16 kHz context once a microphone is attached. Everything runs on
// the browser's one thread, Capture and Render from the event loop.

const (
	jsRingFrames   = 16 // the play worklet's ring
	jsTargetFrames = 4  // the fill Go keeps it at, 80 ms

	jsTapNotice        = "tap anywhere to enable audio"
	jsListenOnlyNotice = "listening only: the microphone needs https (or localhost)"
)

var (
	errJSUnsupported = errors.New("voice is not supported in this browser")
	errJSNeedsHTTPS  = errors.New("the microphone needs https (or localhost)")
	errJSNoWebAudio  = errors.New("this browser has no Web Audio")
)

// jsGestureEvents are what browsers count as a user gesture: a touch's
// pointerdown does not, its touchend does.
var jsGestureEvents = []string{"pointerdown", "touchend", "keydown"}

type jsDevice struct {
	mu             sync.Mutex // guards the state; never held across a call into io
	io             DeviceIO
	ctx            js.Value
	rate, frameLen int // frameLen is one frame at the context's rate

	ready       bool // the worklet module is loaded and the play node wired
	failed      bool // it never will be
	closed      bool
	wantCapture bool // SetCapture(true) came before ready
	opening     bool // a getUserMedia prompt is up
	capturing   bool

	play                      js.Value // the jetris-play node
	legacy                    js.Value // without AudioWorklet: a ScriptProcessorNode, listen only
	legacyQ                   []float32
	legacySize                int
	stream, source, cap, gain js.Value // the microphone chain, while open
	capFunc                   js.Func

	onGesture, onState js.Func
	gestureOn          bool // the document listeners are installed

	funcs []js.Func // released by Close

	// The playback path's own.
	renderBuf [FrameSamples]int16
	renderF   [FrameSamples]float32
	up        *jsResampler // 16 kHz to the context's rate
	outF      []float32
	outBytes  []byte

	// The capture path's own.
	down     *jsResampler // the context's rate to 16 kHz
	capBytes []byte
	capF     []float32
	capAcc   []float32 // 16 kHz samples short of a frame
	capFrame [FrameSamples]int16
}

// NewDevice returns the browser's audio.
func NewDevice() Device {
	return &jsDevice{}
}

// CancelsEcho: getUserMedia is asked for echo cancellation.
func (d *jsDevice) CancelsEcho() bool { return true }

// Open creates the context and starts loading the worklet module, which
// SetCapture waits for.
func (d *jsDevice) Open(io DeviceIO) error {
	d.mu.Lock()
	if d.closed || d.ctx.Truthy() {
		d.mu.Unlock()
		return errors.New("voice: device already open")
	}
	d.io = io
	notice, err := d.open()
	d.mu.Unlock()
	if err != nil {
		d.Close()
		return err
	}
	if notice != "" {
		io.Notice(notice)
	}
	return nil
}

// open is Open under mu.
func (d *jsDevice) open() (notice string, err error) {
	ctor := js.Global().Get("AudioContext")
	if !ctor.Truthy() {
		ctor = js.Global().Get("webkitAudioContext")
	}
	if !ctor.Truthy() {
		return "", errJSNoWebAudio
	}
	if err := jsTry(func() { d.ctx = ctor.New() }); err != nil {
		return "", fmt.Errorf("audio context: %v", err)
	}
	rate := d.ctx.Get("sampleRate")
	if rate.Type() != js.TypeNumber || rate.Int() <= 0 {
		return "", errJSNoWebAudio
	}
	d.rate = rate.Int()
	d.frameLen = int(math.Round(float64(FrameSamples) * float64(d.rate) / SampleRate))
	d.up = newJSResampler(SampleRate, d.rate)

	worklet := d.ctx.Get("audioWorklet")
	if !worklet.Truthy() {
		// Like getUserMedia, it needs a secure context: a page over plain
		// http can only listen.
		if err := d.openLegacy(); err != nil {
			return "", err
		}
		if d.resume() {
			return jsTapNotice, nil
		}
		return jsListenOnlyNotice, nil
	}
	if d.resume() {
		notice = jsTapNotice
	}

	urls := js.Global().Get("URL")
	var url, promise js.Value
	revoke := func() { _ = jsTry(func() { urls.Call("revokeObjectURL", url) }) }
	if err := jsTry(func() {
		blob := js.Global().Get("Blob").New([]any{jsWorkletSource}, map[string]any{"type": "text/javascript"})
		url = urls.Call("createObjectURL", blob)
		promise = worklet.Call("addModule", url)
	}); err != nil {
		revoke()
		return "", fmt.Errorf("audio worklet: %v", err)
	}
	_ = jsThen(promise,
		func(js.Value) { revoke(); d.moduleLoaded() },
		func(js.Value) { revoke(); d.moduleFailed() })
	return notice, nil
}

// resume (under mu) asks the context to run, as it does on a page that has
// seen a click, or else at the document's next gesture: it reports whether it
// waits for one. Gio does not stop propagation, so the listeners see every tap.
func (d *jsDevice) resume() bool {
	d.onState = js.FuncOf(d.stateChanged)
	d.onGesture = js.FuncOf(d.gesture)
	d.funcs = append(d.funcs, d.onState, d.onGesture)
	_ = jsTry(func() { d.ctx.Call("addEventListener", "statechange", d.onState) })
	_ = jsTry(func() { d.ctx.Call("resume") })
	if d.ctx.Get("state").String() == "running" {
		return false
	}
	d.armGesture()
	return true
}

// moduleLoaded wires the play node and lets a waiting SetCapture through.
func (d *jsDevice) moduleLoaded() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	var play js.Value
	err := jsTry(func() {
		play = js.Global().Get("AudioWorkletNode").New(d.ctx, "jetris-play", map[string]any{
			"numberOfInputs":     0,
			"numberOfOutputs":    1,
			"outputChannelCount": []any{1},
			"processorOptions": map[string]any{
				"capacity": jsRingFrames * d.frameLen,
				"target":   jsTargetFrames * d.frameLen,
			},
		})
		play.Call("connect", d.ctx.Get("destination"))
	})
	if err != nil {
		d.mu.Unlock()
		d.moduleFailed()
		return
	}
	onNeed := js.FuncOf(d.onNeed)
	d.funcs = append(d.funcs, onNeed)
	play.Get("port").Set("onmessage", onNeed)
	d.play = play
	d.ready = true
	want := d.wantCapture
	d.wantCapture = false
	d.mu.Unlock()
	if want {
		d.SetCapture(true)
	}
}

// moduleFailed reports a browser without a working AudioWorklet.
func (d *jsDevice) moduleFailed() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.failed = true
	want := d.wantCapture
	d.wantCapture = false
	d.mu.Unlock()
	d.io.Notice(errJSUnsupported.Error())
	if want {
		d.io.CaptureState(false, errJSUnsupported)
	}
}

// stateChanged follows the context: suspended again, or Safari's
// "interrupted" by a phone call, it needs another gesture.
func (d *jsDevice) stateChanged(js.Value, []js.Value) any {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	state := d.ctx.Get("state").String()
	notice := ""
	switch state {
	case "running":
		d.disarmGesture()
		if d.legacy.Truthy() {
			notice = jsListenOnlyNotice
		}
	case "closed":
	default:
		d.armGesture()
		notice = jsTapNotice
	}
	d.mu.Unlock()
	if state != "closed" {
		d.io.Notice(notice)
	}
	return nil
}

// gesture resumes the context from inside a real DOM gesture, as Safari wants.
func (d *jsDevice) gesture(js.Value, []js.Value) any {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.closed {
		d.disarmGesture()
		_ = jsTry(func() { d.ctx.Call("resume") })
	}
	return nil
}

// armGesture (under mu) installs the one-shot document listeners.
func (d *jsDevice) armGesture() {
	doc := js.Global().Get("document")
	if d.gestureOn || !doc.Truthy() {
		return
	}
	for _, name := range jsGestureEvents {
		_ = jsTry(func() {
			doc.Call("addEventListener", name, d.onGesture, map[string]any{"once": true, "capture": true})
		})
	}
	d.gestureOn = true
}

func (d *jsDevice) disarmGesture() {
	if !d.gestureOn {
		return
	}
	doc := js.Global().Get("document")
	for _, name := range jsGestureEvents {
		_ = jsTry(func() {
			doc.Call("removeEventListener", name, d.onGesture, map[string]any{"capture": true})
		})
	}
	d.gestureOn = false
}

// onNeed answers the play worklet with the frames that refill its ring. Always
// with at least one: it asks again only once answered.
func (d *jsDevice) onNeed(_ js.Value, args []js.Value) any {
	d.mu.Lock()
	play := d.play
	d.mu.Unlock()
	if !play.Truthy() {
		return nil
	}
	avail := args[0].Get("data").Get("avail").Int()
	frames := (jsTargetFrames*d.frameLen - avail + d.frameLen - 1) / d.frameLen
	d.outF = d.renderFrames(min(max(frames, 1), jsRingFrames), d.outF[:0])
	b := d.floatBytes(d.outF)
	_ = jsTry(func() {
		arr := js.Global().Get("Float32Array").New(len(d.outF))
		buf := arr.Get("buffer")
		js.CopyBytesToJS(js.Global().Get("Uint8Array").New(buf), b)
		play.Get("port").Call("postMessage", map[string]any{"t": "pcm", "pcm": arr}, []any{buf})
	})
	return nil
}

// renderFrames appends n of the session's frames to out, at the context's
// rate.
func (d *jsDevice) renderFrames(n int, out []float32) []float32 {
	for range n {
		clear(d.renderBuf[:])
		d.io.Render(d.renderBuf[:])
		for i, s := range d.renderBuf {
			d.renderF[i] = float32(s) / 32768
		}
		out = d.up.Process(d.renderF[:], out)
	}
	return out
}

// floatBytes is out's bytes, in a reused buffer: CopyBytesToJS takes no floats.
func (d *jsDevice) floatBytes(out []float32) []byte {
	b := d.outBytes[:0]
	for _, v := range out {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v))
	}
	d.outBytes = b
	return b
}

// openLegacy plays through a ScriptProcessorNode of the smallest size holding
// a frame. It runs only while connected.
func (d *jsDevice) openLegacy() error {
	size := 256
	for size < d.frameLen {
		size *= 2
	}
	var node js.Value
	err := jsTry(func() { node = d.ctx.Call("createScriptProcessor", size, 1, 1) })
	if err != nil || !node.Truthy() {
		return errors.New("this browser has neither an AudioWorklet nor a ScriptProcessorNode")
	}
	onProcess := js.FuncOf(d.onProcess)
	d.funcs = append(d.funcs, onProcess)
	node.Set("onaudioprocess", onProcess)
	_ = jsTry(func() { node.Call("connect", d.ctx.Get("destination")) })
	d.legacy, d.legacySize = node, size
	return nil
}

// onProcess fills the ScriptProcessorNode's output buffer.
func (d *jsDevice) onProcess(_ js.Value, args []js.Value) any {
	d.mu.Lock()
	closed, size := d.closed, d.legacySize
	d.mu.Unlock()
	if closed {
		return nil
	}
	for len(d.legacyQ) < size {
		d.legacyQ = d.renderFrames(1, d.legacyQ)
	}
	b := d.floatBytes(d.legacyQ[:size])
	_ = jsTry(func() {
		ch := args[0].Get("outputBuffer").Call("getChannelData", 0)
		js.CopyBytesToJS(js.Global().Get("Uint8Array").New(ch.Get("buffer"), ch.Get("byteOffset"), 4*size), b)
	})
	d.legacyQ = slices.Delete(d.legacyQ, 0, size)
	return nil
}

// onCap hands over the capture worklet's samples as whole 16 kHz frames,
// carrying the remainder over.
func (d *jsDevice) onCap(_ js.Value, args []js.Value) any {
	d.mu.Lock()
	on := d.capturing
	d.mu.Unlock()
	if !on {
		return nil
	}
	pcm := args[0].Get("data").Get("pcm")
	n := pcm.Get("byteLength").Int()
	d.capBytes = slices.Grow(d.capBytes[:0], n)[:n]
	if err := jsTry(func() {
		js.CopyBytesToGo(d.capBytes, js.Global().Get("Uint8Array").New(pcm.Get("buffer"), pcm.Get("byteOffset"), n))
	}); err != nil {
		return nil
	}
	d.capF = d.capF[:0]
	for b := range slices.Chunk(d.capBytes, 4) {
		d.capF = append(d.capF, math.Float32frombits(binary.LittleEndian.Uint32(b)))
	}
	d.capAcc = d.down.Process(d.capF, d.capAcc)
	for len(d.capAcc) >= FrameSamples {
		for i, v := range d.capAcc[:FrameSamples] {
			d.capFrame[i] = clamp16(float64(v) * 32767)
		}
		d.capAcc = slices.Delete(d.capAcc, 0, FrameSamples)
		d.io.Capture(d.capFrame[:])
	}
	return nil
}

// SetCapture opens or closes the microphone. getUserMedia is asked on the
// caller's goroutine: the browser wants it within the unmute click.
func (d *jsDevice) SetCapture(on bool) {
	if !on {
		d.stopCapture()
		d.io.CaptureState(false, nil)
		return
	}
	var err error
	d.mu.Lock()
	switch {
	case d.closed:
		err = errors.New("the audio device is closed")
	case d.capturing || d.opening:
		d.mu.Unlock()
		return
	case d.failed:
		err = errJSUnsupported
	case d.legacy.Truthy() || !jsSecure():
		err = errJSNeedsHTTPS
	case !d.ready:
		d.wantCapture = true
		d.mu.Unlock()
		return
	default:
		d.opening = true
	}
	ctx := d.ctx
	d.mu.Unlock()
	if err != nil {
		d.io.CaptureState(false, err)
		return
	}

	constraints := map[string]any{"audio": map[string]any{
		"echoCancellation": true,
		"noiseSuppression": true,
		"autoGainControl":  true,
		"channelCount":     1,
	}}
	var promise js.Value
	err = jsTry(func() {
		promise = js.Global().Get("navigator").Get("mediaDevices").Call("getUserMedia", constraints)
	})
	// A gesture: the best moment to resume a context Safari has suspended.
	_ = jsTry(func() { ctx.Call("resume") })
	if err == nil {
		err = jsThen(promise, d.streamOpened, d.streamRefused)
	}
	if err != nil {
		d.mu.Lock()
		d.opening = false
		d.mu.Unlock()
		d.io.CaptureState(false, fmt.Errorf("could not open the microphone: %v", err))
	}
}

// streamOpened wires the granted microphone: source, jetris-cap, a silent
// GainNode, destination — a worklet node that does not reach the destination
// never runs. A stream granted after the request was withdrawn is stopped.
func (d *jsDevice) streamOpened(stream js.Value) {
	d.mu.Lock()
	if d.closed || !d.opening {
		d.mu.Unlock()
		jsStopTracks(stream)
		return
	}
	d.opening = false
	var source, cap, gain js.Value
	err := jsTry(func() {
		source = d.ctx.Call("createMediaStreamSource", stream)
		cap = js.Global().Get("AudioWorkletNode").New(d.ctx, "jetris-cap", map[string]any{
			"numberOfInputs":     1,
			"numberOfOutputs":    1,
			"outputChannelCount": []any{1},
			"processorOptions":   map[string]any{"frameLen": d.frameLen},
		})
		gain = d.ctx.Call("createGain")
		gain.Get("gain").Set("value", 0)
		source.Call("connect", cap)
		cap.Call("connect", gain)
		gain.Call("connect", d.ctx.Get("destination"))
	})
	if err != nil {
		d.mu.Unlock()
		jsStopTracks(stream)
		jsDisconnect(source, cap, gain)
		d.io.CaptureState(false, fmt.Errorf("could not open the microphone: %v", err))
		return
	}
	d.capFunc = js.FuncOf(d.onCap)
	cap.Get("port").Set("onmessage", d.capFunc)
	d.stream, d.source, d.cap, d.gain = stream, source, cap, gain
	d.down = newJSResampler(d.rate, SampleRate)
	d.capAcc = d.capAcc[:0]
	d.capturing = true
	ctx := d.ctx
	d.mu.Unlock()
	_ = jsTry(func() { ctx.Call("resume") })
	d.io.CaptureState(true, nil)
}

func (d *jsDevice) streamRefused(e js.Value) {
	d.mu.Lock()
	withdrawn := d.closed || !d.opening
	d.opening = false
	d.mu.Unlock()
	if !withdrawn {
		d.io.CaptureState(false, jsMediaError(e))
	}
}

// jsMediaError is what the player reads of getUserMedia's DOMException.
func jsMediaError(e js.Value) error {
	str := func(key string) string {
		if e.Type() == js.TypeObject {
			if v := e.Get(key); v.Type() == js.TypeString {
				return v.String()
			}
		}
		return ""
	}
	name := str("name")
	switch name {
	case "NotAllowedError", "PermissionDeniedError":
		return errors.New("microphone permission denied")
	case "NotFoundError", "DevicesNotFoundError":
		return errors.New("no microphone found")
	case "NotReadableError", "TrackStartError":
		return errors.New("the microphone is in use by another app")
	case "SecurityError":
		return errJSNeedsHTTPS
	}
	return errors.New(cmp.Or(str("message"), name, "could not open the microphone"))
}

// stopCapture closes the microphone, or disowns a prompt still up.
func (d *jsDevice) stopCapture() {
	d.mu.Lock()
	d.opening, d.wantCapture, d.capturing = false, false, false
	stream, source, cap, gain := d.stream, d.source, d.cap, d.gain
	d.stream, d.source, d.cap, d.gain = js.Undefined(), js.Undefined(), js.Undefined(), js.Undefined()
	d.mu.Unlock()
	if !stream.Truthy() {
		return
	}
	jsStopTracks(stream)
	jsClosePort(cap)
	jsDisconnect(source, cap, gain)
	d.capFunc.Release()
}

// Close releases everything. Idempotent.
func (d *jsDevice) Close() {
	d.stopCapture()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.disarmGesture()
	play, legacy, funcs := d.play, d.legacy, d.funcs
	d.play, d.legacy, d.funcs = js.Undefined(), js.Undefined(), nil
	d.mu.Unlock()

	if legacy.Truthy() {
		legacy.Set("onaudioprocess", js.Null())
	}
	if play.Truthy() {
		jsClosePort(play)
	}
	jsDisconnect(legacy, play)
	if d.ctx.Truthy() {
		_ = jsTry(func() { d.ctx.Call("removeEventListener", "statechange", d.onState) })
		_ = jsTry(func() { d.ctx.Call("close") })
	}
	for _, f := range funcs {
		f.Release()
	}
}

// jsSecure reports whether getUserMedia can be asked at all.
func jsSecure() bool {
	if v := js.Global().Get("isSecureContext"); v.Type() != js.TypeBoolean || !v.Bool() {
		return false
	}
	md := js.Global().Get("navigator").Get("mediaDevices")
	return md.Truthy() && md.Get("getUserMedia").Truthy()
}

func jsStopTracks(stream js.Value) {
	_ = jsTry(func() {
		tracks := stream.Call("getTracks")
		for i := range tracks.Length() {
			tracks.Index(i).Call("stop")
		}
	})
}

// jsClosePort stops a worklet node's messages.
func jsClosePort(node js.Value) {
	_ = jsTry(func() {
		port := node.Get("port")
		port.Set("onmessage", js.Null())
		port.Call("close")
	})
}

// jsDisconnect disconnects whichever of the nodes exist.
func jsDisconnect(nodes ...js.Value) {
	for _, n := range nodes {
		if n.Truthy() {
			_ = jsTry(func() { n.Call("disconnect") })
		}
	}
}

// jsTry runs f, returning a JavaScript exception as an error.
func jsTry(f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(js.Error); ok {
				err = errors.New(e.Get("message").String())
				return
			}
			err = fmt.Errorf("%v", r)
		}
	}()
	f()
	return nil
}

// jsThen hands a promise's outcome to ok or fail, then releases both handlers.
func jsThen(promise js.Value, ok, fail func(js.Value)) error {
	var onOK, onFail js.Func
	release := func() {
		onOK.Release()
		onFail.Release()
	}
	handler := func(f func(js.Value)) js.Func {
		return js.FuncOf(func(_ js.Value, args []js.Value) any {
			defer release()
			f(args[0])
			return nil
		})
	}
	onOK, onFail = handler(ok), handler(fail)
	err := jsTry(func() { promise.Call("then", onOK, onFail) })
	if err != nil {
		release()
	}
	return err
}

// jsResampler converts a stream between two rates by linear interpolation,
// whatever chunks it is fed in.
type jsResampler struct {
	step float64 // input samples per output sample
	pos  float64 // the next output's position, in input samples from in[0]
	last float32 // the previous call's final sample, at position -1
}

func newJSResampler(inRate, outRate int) *jsResampler {
	return &jsResampler{step: float64(inRate) / float64(outRate)}
}

// Process appends to out the samples that fall within in.
func (r *jsResampler) Process(in, out []float32) []float32 {
	n := len(in)
	if n == 0 {
		return out
	}
	for r.pos < float64(n-1) {
		i := int(math.Floor(r.pos))
		f := float32(r.pos - float64(i))
		a := r.last
		if i >= 0 {
			a = in[i]
		}
		out = append(out, a+(in[i+1]-a)*f)
		r.pos += r.step
	}
	r.pos -= float64(n)
	r.last = in[n-1]
	return out
}
