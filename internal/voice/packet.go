// Package voice is the voice chat: microphone frames gated, coded as IMA ADPCM
// and published over core NATS; the others' frames buffered, mixed and played.
package voice

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// The wire format: a frame is 20 ms of 16 kHz mono at four bits a sample,
// behind an eight-byte header.
const (
	SampleRate   = 16000
	FrameSamples = 320
	FrameBytes   = FrameSamples / 2
	HeaderBytes  = 8
	PacketBytes  = HeaderBytes + FrameBytes

	VerCodec = 0x11 // a packet's first byte: format version 1, codec 1

	// FlagStart marks a talk-spurt's first packet, so that the receiver does
	// not take the gap before it for loss.
	FlagStart = 0x01
)

// Header carries the codec state from before the frame's first sample, so that
// each packet decodes on its own.
type Header struct {
	VerCodec  uint8
	Flags     uint8
	Seq       uint16 // per sender, wrapping, across talk-spurts and rooms
	Predictor int16
	StepIndex uint8
	Reserved  uint8
}

// Packet is one frame on the wire, the earlier sample of each pair in the low
// nibble.
type Packet struct {
	Header
	Data [FrameBytes]byte
}

// Marshal appends the packet to dst.
func (p *Packet) Marshal(dst []byte) []byte {
	var h [HeaderBytes]byte
	h[0] = p.VerCodec
	h[1] = p.Flags
	binary.BigEndian.PutUint16(h[2:4], p.Seq)
	binary.BigEndian.PutUint16(h[4:6], uint16(p.Predictor))
	h[6] = p.StepIndex
	h[7] = p.Reserved
	dst = append(dst, h[:]...)
	return append(dst, p.Data[:]...)
}

var ErrBadPacket = errors.New("voice: not a voice packet")

// Unmarshal reads a packet, refusing another version's with ErrBadPacket.
func Unmarshal(b []byte) (Packet, error) {
	var p Packet
	if len(b) != PacketBytes {
		return p, fmt.Errorf("%w: %d bytes, want %d", ErrBadPacket, len(b), PacketBytes)
	}
	if b[0] != VerCodec {
		return p, fmt.Errorf("%w: version/codec byte %#x", ErrBadPacket, b[0])
	}
	p.VerCodec = b[0]
	p.Flags = b[1]
	p.Seq = binary.BigEndian.Uint16(b[2:4])
	p.Predictor = int16(binary.BigEndian.Uint16(b[4:6]))
	p.StepIndex = b[6]
	p.Reserved = b[7]
	if p.StepIndex > maxStepIndex {
		return Packet{}, fmt.Errorf("%w: step index %d", ErrBadPacket, p.StepIndex)
	}
	copy(p.Data[:], b[HeaderBytes:])
	return p, nil
}
