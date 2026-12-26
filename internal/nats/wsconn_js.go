//go:build js

package nats

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall/js"
	"time"
)

// wsConn presents a browser WebSocket as a net.Conn: a byte stream, message
// boundaries meaning nothing.
type wsConn struct {
	ws js.Value

	mu       sync.Mutex
	chunks   [][]byte // received, not yet consumed
	err      error    // set once the socket is closed
	notify   chan struct{}
	closed   chan struct{}
	once     sync.Once
	deadline time.Time // of reads, zero = none

	handlers      map[string]js.Func
	local, remote wsAddr
}

type wsAddr string

func (a wsAddr) Network() string { return "websocket" }
func (a wsAddr) String() string  { return string(a) }

// dialWebSocket opens url. The browser says nothing about what went wrong, so
// errors name the URL.
func dialWebSocket(url string, timeout time.Duration) (net.Conn, error) {
	wsCtor := js.Global().Get("WebSocket")
	if !wsCtor.Truthy() {
		return nil, errors.New("this browser has no WebSocket support")
	}
	var ws js.Value
	if err := jsTry(func() { ws = wsCtor.New(url) }); err != nil {
		return nil, fmt.Errorf("open %s: %v", url, err)
	}
	ws.Set("binaryType", "arraybuffer")

	c := &wsConn{
		ws:     ws,
		notify: make(chan struct{}, 1),
		closed: make(chan struct{}),
		local:  "browser",
		remote: wsAddr(url),
	}
	opened := make(chan struct{}, 1)

	c.handlers = map[string]js.Func{
		"onopen": js.FuncOf(func(this js.Value, args []js.Value) any {
			select {
			case opened <- struct{}{}:
			default:
			}
			return nil
		}),
		"onmessage": js.FuncOf(func(this js.Value, args []js.Value) any {
			data := args[0].Get("data")
			u8 := js.Global().Get("Uint8Array").New(data)
			b := make([]byte, u8.Get("byteLength").Int())
			js.CopyBytesToGo(b, u8)
			c.mu.Lock()
			c.chunks = append(c.chunks, b)
			c.mu.Unlock()
			c.wake()
			return nil
		}),
		"onclose": js.FuncOf(func(this js.Value, args []js.Value) any {
			reason := ""
			if len(args) > 0 {
				if r := args[0].Get("reason"); r.Truthy() {
					reason = ": " + r.String()
				}
			}
			c.fail(fmt.Errorf("websocket %s closed%s", url, reason))
			return nil
		}),
		"onerror": js.FuncOf(func(this js.Value, args []js.Value) any {
			c.fail(fmt.Errorf("websocket %s: connection error", url))
			return nil
		}),
	}
	for event, f := range c.handlers {
		ws.Set(event, f)
	}

	select {
	case <-opened:
		return c, nil
	case <-c.closed:
		err := c.err
		c.Close()
		return nil, err
	case <-time.After(timeout):
		c.Close()
		return nil, fmt.Errorf("open %s: timeout after %v", url, timeout)
	}
}

func (c *wsConn) wake() {
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

// fail records the first error and unblocks readers.
func (c *wsConn) fail(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.closed)
	})
}

func (c *wsConn) Read(p []byte) (int, error) {
	for {
		c.mu.Lock()
		if len(c.chunks) > 0 {
			n := copy(p, c.chunks[0])
			if n == len(c.chunks[0]) {
				c.chunks = c.chunks[1:]
			} else {
				c.chunks[0] = c.chunks[0][n:]
			}
			c.mu.Unlock()
			return n, nil
		}
		err := c.err
		deadline := c.deadline
		c.mu.Unlock()
		if err != nil {
			return 0, err
		}

		var timer <-chan time.Time
		if !deadline.IsZero() {
			timer = time.After(time.Until(deadline))
		}
		select {
		case <-c.notify:
		case <-c.closed:
		case <-timer:
			return 0, errTimeout
		}
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	select {
	case <-c.closed:
		return 0, c.err
	default:
	}
	if c.ws.Get("readyState").Int() != 1 { // OPEN
		return 0, io.ErrClosedPipe
	}
	u8 := js.Global().Get("Uint8Array").New(len(p))
	js.CopyBytesToJS(u8, p)
	if err := jsTry(func() { c.ws.Call("send", u8) }); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsConn) Close() error {
	c.fail(io.EOF)
	for event, f := range c.handlers {
		c.ws.Set(event, js.Null()) // the browser has yet to fire "close"
		f.Release()
	}
	c.handlers = nil
	_ = jsTry(func() { c.ws.Call("close") })
	return nil
}

func (c *wsConn) LocalAddr() net.Addr  { return c.local }
func (c *wsConn) RemoteAddr() net.Addr { return c.remote }

func (c *wsConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }
func (c *wsConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	c.wake()
	return nil
}

// SetWriteDeadline is a no-op: the browser buffers, so sends never block.
func (c *wsConn) SetWriteDeadline(t time.Time) error { return nil }

// errTimeout is a net.Error, so nats.go takes it for a socket timeout.
var errTimeout net.Error = &timeoutError{}

type timeoutError struct{}

func (*timeoutError) Error() string   { return "i/o timeout" }
func (*timeoutError) Timeout() bool   { return true }
func (*timeoutError) Temporary() bool { return true }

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
