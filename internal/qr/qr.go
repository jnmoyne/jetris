// Package qr encodes bytes as a QR code: byte mode, error correction level M
// (which survives about 15% damage), versions 1 to 20 (up to 666 bytes,
// plenty for a join link).
package qr

import (
	"fmt"
	"image"
	"image/draw"
	"slices"
)

// ecSpec is a version's error correction at level M: the correction codewords
// of each block, and the number and data size of the blocks of two groups.
type ecSpec struct{ ecPerBlock, g1, g1data, g2, g2data int }

var ecM = [...]ecSpec{
	{},
	{10, 1, 16, 0, 0},
	{16, 1, 28, 0, 0},
	{26, 1, 44, 0, 0},
	{18, 2, 32, 0, 0},
	{24, 2, 43, 0, 0},
	{16, 4, 27, 0, 0},
	{18, 4, 31, 0, 0},
	{22, 2, 38, 2, 39},
	{22, 3, 36, 2, 37},
	{26, 4, 43, 1, 44},
	{30, 1, 50, 4, 51},
	{22, 6, 36, 2, 37},
	{22, 8, 37, 1, 38},
	{24, 4, 40, 5, 41},
	{24, 5, 41, 5, 42},
	{28, 7, 45, 3, 46},
	{28, 10, 46, 1, 47},
	{26, 9, 43, 4, 44},
	{26, 3, 44, 11, 45},
	{26, 3, 41, 13, 42},
}

// dataCodewords is how many codewords carry the message.
func (s ecSpec) dataCodewords() int { return s.g1*s.g1data + s.g2*s.g2data }

// totalCodewords is how many codewords the symbol holds.
func (s ecSpec) totalCodewords() int {
	return s.g1*(s.g1data+s.ecPerBlock) + s.g2*(s.g2data+s.ecPerBlock)
}

type Code struct {
	Version int
	Size    int
	mod     []bool // dark modules, row by row
	fixed   []bool // patterns and format: not masked
}

func (m *Code) Dark(row, col int) bool { return m.mod[row*m.Size+col] }

func (m *Code) set(row, col int, v bool)   { m.mod[row*m.Size+col] = v }
func (m *Code) setFn(row, col int, v bool) { m.set(row, col, v); m.fixed[row*m.Size+col] = true }
func (m *Code) isFn(row, col int) bool     { return m.fixed[row*m.Size+col] }

// QuietZone is the standard's minimum margin around a code, in modules.
const QuietZone = 4

// Image renders the code in black on white, scale pixels a module, with a
// margin of border modules.
func (m *Code) Image(scale, border int) *image.Gray {
	scale = max(scale, 1)
	px := (m.Size + 2*border) * scale
	img := image.NewGray(image.Rect(0, 0, px, px))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	for row := range m.Size {
		for col := range m.Size {
			if m.Dark(row, col) {
				x, y := (col+border)*scale, (row+border)*scale
				draw.Draw(img, image.Rect(x, y, x+scale, y+scale), image.Black, image.Point{}, draw.Src)
			}
		}
	}
	return img
}

// Encode encodes data in the smallest version that holds it.
func Encode(data []byte) (*Code, error) {
	version, spec, err := chooseVersion(len(data))
	if err != nil {
		return nil, err
	}
	m := newCode(version)
	m.drawCodewords(interleave(bitstream(data, version, spec), spec))

	best, bestScore := 0, -1
	for mask := range 8 {
		m.applyMask(mask)
		m.drawFormat(mask)
		if s := m.penalty(); bestScore < 0 || s < bestScore {
			best, bestScore = mask, s
		}
		m.applyMask(mask) // undoes it
	}
	m.applyMask(best)
	m.drawFormat(best)
	return m, nil
}

// chooseVersion returns the smallest version that holds n bytes.
func chooseVersion(n int) (int, ecSpec, error) {
	for v, spec := range ecM {
		if 4+countBits(v)+8*n <= 8*spec.dataCodewords() {
			return v, spec, nil
		}
	}
	return 0, ecSpec{}, fmt.Errorf("%d bytes is more than a version %d code holds", n, len(ecM)-1)
}

// countBits is the width of the length field.
func countBits(version int) int {
	if version < 10 {
		return 8
	}
	return 16
}

// bitstream is the message: mode, length, data, terminator and padding.
func bitstream(data []byte, version int, spec ecSpec) []byte {
	var b bits
	b.add(0b0100, 4)
	b.add(uint(len(data)), countBits(version))
	for _, c := range data {
		b.add(uint(c), 8)
	}
	capacity := 8 * spec.dataCodewords()
	b.add(0, min(4, capacity-b.n)) // terminator
	b.add(0, (8-b.n%8)%8)
	for i := 0; b.n < capacity; i++ {
		if i%2 == 0 {
			b.add(0xEC, 8)
		} else {
			b.add(0x11, 8)
		}
	}
	return b.buf
}

// bits is a big-endian bit string.
type bits struct {
	buf []byte
	n   int
}

func (b *bits) add(v uint, n int) {
	for i := n - 1; i >= 0; i-- {
		if b.n%8 == 0 {
			b.buf = append(b.buf, 0)
		}
		if v>>uint(i)&1 == 1 {
			b.buf[b.n/8] |= 1 << uint(7-b.n%8)
		}
		b.n++
	}
}

// interleave deals the message into blocks with their error correction, and
// reads them back a codeword of each at a time, data first, so that a smudge
// costs each block only a little.
func interleave(data []byte, spec ecSpec) []byte {
	blocks := make([][]byte, 0, spec.g1+spec.g2)
	ecc := make([][]byte, 0, spec.g1+spec.g2)
	off := 0
	for _, g := range []struct{ n, size int }{{spec.g1, spec.g1data}, {spec.g2, spec.g2data}} {
		for range g.n {
			block := data[off : off+g.size]
			off += g.size
			blocks = append(blocks, block)
			ecc = append(ecc, rsEncode(block, spec.ecPerBlock))
		}
	}
	out := make([]byte, 0, spec.totalCodewords())
	for i := range max(spec.g1data, spec.g2data) {
		for _, b := range blocks {
			if i < len(b) {
				out = append(out, b[i])
			}
		}
	}
	for i := range spec.ecPerBlock {
		for _, e := range ecc {
			out = append(out, e[i])
		}
	}
	return out
}

// Reed-Solomon over GF(256), modulo x^8+x^4+x^3+x^2+1.

var gfExp, gfLog [256]byte

func init() {
	x := byte(1)
	for i := range 255 {
		gfExp[i] = x
		gfLog[x] = byte(i)
		if x&0x80 != 0 {
			x = x<<1 ^ 0x1D
		} else {
			x <<= 1
		}
	}
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[(int(gfLog[a])+int(gfLog[b]))%255]
}

// rsGenerator is (x-α^0)(x-α^1)…(x-α^(n-1)), highest power first.
func rsGenerator(n int) []byte {
	g := []byte{1}
	for i := range n {
		g = append(g, 0)
		for j := len(g) - 1; j > 0; j-- {
			g[j] ^= gfMul(g[j-1], gfExp[i])
		}
	}
	return g
}

// rsEncode returns a block's n error correction codewords: the remainder of
// its division by the generator.
func rsEncode(data []byte, n int) []byte {
	gen := rsGenerator(n)
	rem := make([]byte, n)
	for _, d := range data {
		factor := d ^ rem[0]
		copy(rem, rem[1:])
		rem[n-1] = 0
		for i, g := range gen[1:] {
			rem[i] ^= gfMul(g, factor)
		}
	}
	return rem
}

// newCode returns a symbol with the fixed patterns alone.
func newCode(version int) *Code {
	size := 4*version + 17
	m := &Code{Version: version, Size: size, mod: make([]bool, size*size), fixed: make([]bool, size*size)}
	// Timing patterns.
	for i := range m.Size {
		m.setFn(6, i, i%2 == 0)
		m.setFn(i, 6, i%2 == 0)
	}
	// Finders, with their light separators.
	for _, c := range [][2]int{{3, 3}, {3, m.Size - 4}, {m.Size - 4, 3}} {
		for dr := -4; dr <= 4; dr++ {
			for dc := -4; dc <= 4; dc++ {
				row, col := c[0]+dr, c[1]+dc
				if row < 0 || col < 0 || row >= m.Size || col >= m.Size {
					continue
				}
				d := max(abs(dr), abs(dc))
				m.setFn(row, col, d != 2 && d != 4)
			}
		}
	}
	// Alignment patterns, but where the finders are.
	pos := alignmentPositions(m.Version)
	for i, row := range pos {
		for j, col := range pos {
			if i == 0 && j == 0 || i == 0 && j == len(pos)-1 || i == len(pos)-1 && j == 0 {
				continue
			}
			for dr := -2; dr <= 2; dr++ {
				for dc := -2; dc <= 2; dc++ {
					m.setFn(row+dr, col+dc, max(abs(dr), abs(dc)) != 1)
				}
			}
		}
	}
	m.drawFormat(0) // reserves the modules
	if m.Version >= 7 {
		m.drawVersion()
	}
	return m
}

// alignmentPositions returns the rows, and columns, of the centers.
func alignmentPositions(v int) []int {
	if v == 1 {
		return nil
	}
	n := v/7 + 2
	step := (v*8 + n*3 + 5) / (n*4 - 4) * 2
	pos := make([]int, n)
	pos[0] = 6
	for i, p := n-1, 4*v+17-7; i >= 1; i, p = i-1, p-step {
		pos[i] = p
	}
	return pos
}

// drawFormat writes the two copies of the level and the mask, BCH(15,5)
// protected.
func (m *Code) drawFormat(mask int) {
	data := 0b00<<3 | mask // 00 = level M
	rem := data
	for range 10 {
		rem = rem<<1 ^ (rem >> 9 * 0x537)
	}
	v := (data<<10 | rem&0x3FF) ^ 0x5412
	bit := func(i int) bool { return v>>uint(i)&1 == 1 }

	for i := 0; i <= 5; i++ {
		m.setFn(i, 8, bit(i))
	}
	m.setFn(7, 8, bit(6))
	m.setFn(8, 8, bit(7))
	m.setFn(8, 7, bit(8))
	for i := 9; i < 15; i++ {
		m.setFn(8, 14-i, bit(i))
	}
	for i := range 8 {
		m.setFn(8, m.Size-1-i, bit(i))
	}
	for i := 8; i < 15; i++ {
		m.setFn(m.Size-15+i, 8, bit(i))
	}
	m.setFn(m.Size-8, 8, true)
}

// drawVersion writes the two copies of the version, BCH protected, that
// versions 7 and up have.
func (m *Code) drawVersion() {
	rem := m.Version
	for range 12 {
		rem = rem<<1 ^ (rem >> 11 * 0x1F25)
	}
	v := m.Version<<12 | rem&0xFFF
	for i := range 18 {
		b := v>>uint(i)&1 == 1
		a, c := m.Size-11+i%3, i/3
		m.setFn(c, a, b)
		m.setFn(a, c, b)
	}
}

// drawCodewords fills the free modules, two columns at a time from the right,
// up and down in turn, skipping the timing pattern's column.
func (m *Code) drawCodewords(cw []byte) {
	i := 0
	for right := m.Size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := range m.Size {
			for j := range 2 {
				col := right - j
				row := vert
				if (right+1)&2 == 0 { // upwards
					row = m.Size - 1 - vert
				}
				if m.isFn(row, col) || i >= 8*len(cw) {
					continue
				}
				m.set(row, col, cw[i/8]>>uint(7-i%8)&1 == 1)
				i++
			}
		}
	}
}

// applyMask flips the free modules the mask selects. Twice undoes it.
func (m *Code) applyMask(mask int) {
	for row := range m.Size {
		for col := range m.Size {
			if m.isFn(row, col) {
				continue
			}
			var flip bool
			switch mask {
			case 0:
				flip = (row+col)%2 == 0
			case 1:
				flip = row%2 == 0
			case 2:
				flip = col%3 == 0
			case 3:
				flip = (row+col)%3 == 0
			case 4:
				flip = (row/2+col/3)%2 == 0
			case 5:
				flip = row*col%2+row*col%3 == 0
			case 6:
				flip = (row*col%2+row*col%3)%2 == 0
			case 7:
				flip = ((row+col)%2+row*col%3)%2 == 0
			}
			if flip {
				m.set(row, col, !m.Dark(row, col))
			}
		}
	}
}

// penalty scores a masked symbol by the standard's rules; low is good.
func (m *Code) penalty() int {
	const n1, n2, n3, n4 = 3, 3, 40, 10
	score, dark := 0, 0

	// Runs of five or more, and the finder's sequence with four light
	// modules on either side, in both directions.
	finder := []bool{true, false, true, true, true, false, true}
	line := make([]bool, m.Size)
	for _, byRow := range []bool{true, false} {
		for a := range m.Size {
			for b := range m.Size {
				if byRow {
					line[b] = m.Dark(a, b)
				} else {
					line[b] = m.Dark(b, a)
				}
			}
			run := 1
			for b := 1; b < m.Size; b++ {
				if line[b] == line[b-1] {
					run++
					continue
				}
				if run >= 5 {
					score += n1 + run - 5
				}
				run = 1
			}
			if run >= 5 {
				score += n1 + run - 5
			}
			for b := 0; b+7 <= m.Size; b++ {
				if !slices.Equal(line[b:b+7], finder) {
					continue
				}
				if allLight(line, b-4, b) || allLight(line, b+7, b+11) {
					score += n3
				}
			}
		}
	}

	for row := range m.Size {
		for col := range m.Size {
			if m.Dark(row, col) {
				dark++
			}
			if row+1 < m.Size && col+1 < m.Size &&
				m.Dark(row, col) == m.Dark(row, col+1) &&
				m.Dark(row, col) == m.Dark(row+1, col) &&
				m.Dark(row, col) == m.Dark(row+1, col+1) {
				score += n2
			}
		}
	}

	total := m.Size * m.Size
	for k := 0; abs(dark*20-total*10) > (k+1)*total; k++ {
		score += n4
	}
	return score
}

// allLight reports whether line[from:to] is light, as is all past its ends.
func allLight(line []bool, from, to int) bool {
	for i := from; i < to; i++ {
		if i >= 0 && i < len(line) && line[i] {
			return false
		}
	}
	return true
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
