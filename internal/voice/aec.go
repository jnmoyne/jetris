package voice

import (
	"math"
	"slices"
)

// The echo canceller, for a microphone that has none: without it a player on
// speakers sends the room back to itself. Two stages, on pre-emphasised
// signals (that evens out speech's spectrum and speeds the learning):
//
//   - A linear adaptive filter predicts the echo and subtracts it: a
//     multidelay block frequency-domain filter of aecParts partitions. A
//     background copy always adapts; the foreground makes the output and takes
//     the background's weights only once they do better, so that both ends
//     talking at once never throws the output off. The step follows the
//     leakage, the share of the echo still missed, read from how the error's
//     spectrum moves with the prediction's: near-end speech does not.
//   - A residual suppressor turns a block down, by up to 40 dB, while what is
//     left of it is mostly echo.
//
// With a silent far end the output is the microphone, sample for sample.

const (
	aecBlock   = 64                                       // the filter's block: 4 ms, five to a frame
	aecFFTSize = 2 * aecBlock                             // overlap-save: this block and the last
	aecBins    = aecFFTSize/2 + 1                         // of a real signal's spectrum
	aecTailMs  = 400                                      // the echo path spanned: the devices' latency and the room's tail
	aecParts   = aecTailMs * SampleRate / 1000 / aecBlock // the filter's partitions
	aecPreemph = 0.9

	// Block energies: sums of squares over aecBlock samples.
	aecFloor    = aecBlock * 4     // the least worth comparing, an rms of 2
	aecActive   = aecBlock * 400   // the far end's average that counts as talking, rms 20
	aecAdaptMin = aecBlock * 100   // the far-end block below which nothing is learned, rms 10
	aecReg      = aecFFTSize * 100 // regularises the per-bin normalisation

	// The learning.
	aecInitRate   = 0.5      // the rate's ceiling until the filter has adapted
	aecAdaptedSum = aecParts // the sum of rates at which it has
	aecMinLeak    = 0.005
	aecLeakBase   = 2.0 * aecBlock / SampleRate
	aecLeakMax    = 0.5 * aecBlock / SampleRate
	aecSpecSmooth = float64(aecBlock) / SampleRate

	// The two paths, by the energy each leaves.
	aecTakeOver  = 0.7 // background over foreground: the background takes over
	aecThrowBack = 8   // and is thrown back to the foreground's weights
	aecBadBlocks = 50  // 200 ms of a foreground louder than its input: reset everything

	// The residual suppressor.
	aecOversub  = 2
	aecResFloor = 0.1   // the least share of the prediction assumed left: the leakage is only an average
	aecGainMin  = 0.01  // -40 dB
	aecErlDown  = 0.05  // the lower envelope's rates: down in tens of milliseconds
	aecErlUp    = 0.002 // and up over seconds
	aecErlTrack = 0.1
)

// echoCanceller is one microphone's canceller, for one goroutine.
type echoCanceller struct {
	f *fft

	// The far end.
	xs     []complex128      // the last aecParts blocks' spectra, a ring
	head   int               // its newest row
	xpow   [aecBins]float64  // per bin, the power summed over the ring
	xen    [aecParts]float64 // each row's block energy
	xenSum float64
	xlast  [aecBlock]float64 // the last block, the first half of the next transform

	w, wf []complex128 // the background and foreground filters, aecParts rows of aecBins

	dMem, xMem, oMem float64 // the pre-emphasis and de-emphasis memories

	adapted    bool
	sumAdapt   float64
	saturated  int
	pey, pyy   float64
	eh, yh     [aecBins]float64
	leak       float64
	rot        int
	see, sff   float64 // smoothed block energies: the background's error, the foreground's
	sdd        float64 // and the microphone's
	bad        int
	erl        float64 // the lower envelope of the residue over the far end's level
	eeS        float64 // the output's smoothed energy, for erl
	gain       float64
	use        float64 // how much of the prediction the last block took off
	dirty      bool    // there is something to reset
	linearOnly bool    // tests: the suppressor off

	tmp            [aecFFTSize]float64
	ys, es, yspec  [aecBins]complex128
	step           [aecBins]float64
	yb, yf, eb, ef [aecBlock]float64
}

func newEchoCanceller() *echoCanceller {
	c := &echoCanceller{
		f:  newFFT(aecFFTSize),
		xs: make([]complex128, aecParts*aecBins),
		w:  make([]complex128, aecParts*aecBins),
		wf: make([]complex128, aecParts*aecBins),
	}
	c.dirty = true
	c.reset()
	return c
}

// reset forgets everything learned and heard.
func (c *echoCanceller) reset() {
	if !c.dirty {
		return
	}
	clear(c.xs)
	clear(c.w)
	clear(c.wf)
	*c = echoCanceller{
		f: c.f, xs: c.xs, w: c.w, wf: c.wf, linearOnly: c.linearOnly,
		pey: 1, pyy: 1, leak: 1, erl: 1, gain: 1, use: 1,
	}
}

// Process cancels the echo of ref, the far end paired with this frame, out of
// mic. out may be mic itself.
func (c *echoCanceller) Process(mic, ref, out []int16) {
	for b := 0; b+aecBlock <= len(mic); b += aecBlock {
		c.block(mic[b:b+aecBlock], ref[b:b+aecBlock], out[b:b+aecBlock])
	}
}

func abs2(v complex128) float64 { return real(v)*real(v) + imag(v)*imag(v) }

// row is the far end's spectrum m blocks ago.
func (c *echoCanceller) row(m int) []complex128 {
	r := (c.head - m + aecParts) % aecParts
	return c.xs[r*aecBins : (r+1)*aecBins]
}

// predict is a filter's echo prediction for the current block, in time.
func (c *echoCanceller) predict(w []complex128, y *[aecBlock]float64) {
	clear(c.yspec[:])
	for m := 0; m < aecParts; m++ {
		wr, xr := w[m*aecBins:(m+1)*aecBins], c.row(m)
		for k := range c.yspec {
			c.yspec[k] += wr[k] * xr[k]
		}
	}
	c.f.inverseReal(c.yspec[:], c.tmp[:])
	copy(y[:], c.tmp[aecBlock:])
}

// block cancels one aecBlock of a frame.
func (c *echoCanceller) block(mic, ref, out []int16) {
	var d, x [aecBlock]float64
	var sxx float64
	for i := range mic {
		m, r := float64(mic[i]), float64(ref[i])
		if mic[i] >= 32000 || mic[i] <= -32000 {
			c.saturated = 2 // clipping is no echo path: this block and the next teach nothing
		}
		d[i], c.dMem = m-aecPreemph*c.dMem, m
		x[i], c.xMem = r-aecPreemph*c.xMem, r
		sxx += x[i] * x[i]
	}
	if sxx > 0 {
		c.dirty = true
	}

	// The newest spectrum replaces the ring's oldest.
	c.head = (c.head + 1) % aecParts
	row := c.row(0)
	for k := range row {
		c.xpow[k] -= abs2(row[k])
	}
	copy(c.tmp[:aecBlock], c.xlast[:])
	copy(c.tmp[aecBlock:], x[:])
	c.xlast = x
	c.f.forwardReal(c.tmp[:], row)
	for k := range row {
		c.xpow[k] = max(c.xpow[k]+abs2(row[k]), 0)
	}
	c.xenSum = max(c.xenSum+sxx-c.xen[c.head], 0)
	c.xen[c.head] = sxx
	if c.head == 0 {
		c.resum()
	}
	xe := c.xenSum / aecParts
	active := xe > aecActive

	c.predict(c.w, &c.yb)
	c.predict(c.wf, &c.yf)
	var sdd, see, sff, syy, sey float64
	for i := range d {
		c.eb[i] = d[i] - c.yb[i]
		c.ef[i] = d[i] - c.yf[i]
		sdd += d[i] * d[i]
		see += c.eb[i] * c.eb[i]
		sff += c.ef[i] * c.ef[i]
		syy += c.yb[i] * c.yb[i]
		sey += c.eb[i] * c.yb[i]
	}
	if math.IsNaN(see+sff) || math.IsInf(see+sff, 0) {
		c.dirty = true
		c.reset()
		copy(out, mic)
		return
	}

	// The output is the foreground's, unless the background has just proved
	// better: then it becomes the foreground.
	c.see += 0.2 * (see - c.see)
	c.sff += 0.2 * (sff - c.sff)
	c.sdd += 0.2 * (sdd - c.sdd)
	e, y := &c.ef, &c.yf
	threwBack := false
	if active {
		switch {
		case c.see < aecTakeOver*c.sff && c.sff > aecFloor:
			copy(c.wf, c.w)
			c.sff = c.see
			e, y = &c.eb, &c.yb
		case c.see > aecThrowBack*c.sff+aecFloor:
			copy(c.w, c.wf)
			c.see = c.sff
			threwBack = true
		}
		if c.sff > 4*c.sdd+aecFloor {
			c.bad++
		} else {
			c.bad = 0
		}
		if c.bad > aecBadBlocks {
			c.reset()
			copy(out, mic)
			return
		}
	}
	if c.saturated > 0 {
		c.saturated--
	} else if sxx > aecAdaptMin && !threwBack {
		c.adapt(see, syy, sey, sxx)
	}

	// A prediction that would leave the block louder than the microphone had
	// it is not taken off: a made-up echo is worse than the real one. The
	// switch is eased across the block, so that the output never jumps.
	var ee, ey float64
	for i := range e {
		ee += e[i] * e[i]
		ey += y[i] * y[i]
	}
	use := 1.0
	if ee > sdd {
		use = 0
	}
	if use != c.use || use == 0 {
		ee = 0
		for i := range e {
			w := c.use + (use-c.use)*float64(i+1)/aecBlock
			e[i] = d[i] - w*y[i]
			ee += e[i] * e[i]
		}
	}
	c.use = use

	// The residual suppressor.
	rf := max(c.leak, aecResFloor)
	if use < 1 {
		rf = 1 // not taken off, all of the echo is left
	}
	res := rf * ey
	if !c.adapted {
		// Against the span's loudest block, not its mean, which lags a
		// syllable's onset.
		xm := slices.Max(c.xen[:])
		c.eeS += aecErlTrack * (ee - c.eeS)
		if active {
			r := c.eeS / (xm + aecFloor)
			if r < c.erl {
				c.erl += aecErlDown * (r - c.erl)
			} else {
				c.erl += aecErlUp * (r - c.erl)
			}
		}
		res = max(res, 2*c.erl*xm) // twice: the envelope runs along the ratio's dips
	}
	g := 1.0
	if res > 0 && !c.linearOnly {
		g = max(aecGainMin, 1-aecOversub*res/(ee+aecFloor))
	}
	// Down at once, so that an echo's onset does not slip out; back up gently.
	from := c.gain
	switch {
	case g < c.gain:
		from = g
	case g > c.gain:
		if g = c.gain + 0.2*(g-c.gain); g > 0.999 {
			g = 1
		}
	}
	for i := range e {
		o := e[i] + aecPreemph*c.oMem
		c.oMem = o
		out[i] = clamp16(o * (from + (g-from)*float64(i+1)/aecBlock))
	}
	c.gain = g
}

// adapt moves the background filter a step, per bin as large as the share of
// the error that is still echo.
func (c *echoCanceller) adapt(see, syy, sey, sxx float64) {
	clear(c.tmp[:aecBlock])
	copy(c.tmp[aecBlock:], c.eb[:])
	c.f.forwardReal(c.tmp[:], c.es[:])
	clear(c.tmp[:aecBlock])
	copy(c.tmp[aecBlock:], c.yb[:])
	c.f.forwardReal(c.tmp[:], c.ys[:])

	// The leakage: the error's power regressed on the prediction's.
	var pey, pyy float64
	for k := range c.es {
		rf, yf := abs2(c.es[k]), abs2(c.ys[k])
		c.eh[k] += aecSpecSmooth * (rf - c.eh[k])
		c.yh[k] += aecSpecSmooth * (yf - c.yh[k])
		pey += (rf - c.eh[k]) * (yf - c.yh[k])
		pyy += (yf - c.yh[k]) * (yf - c.yh[k])
	}
	alpha := min(aecLeakBase*syy/(see+1), aecLeakMax)
	c.pey += alpha * (pey - c.pey)
	c.pyy += alpha * (pyy - c.pyy)
	c.pyy = max(c.pyy, 1)
	c.pey = min(max(c.pey, aecMinLeak*c.pyy), c.pyy)
	c.leak = c.pey / c.pyy

	if !c.adapted {
		// Until the leakage means something, a fixed rate, smaller the more
		// the error outweighs the far end: someone is talking at this one.
		mu := min(aecInitRate*sxx, aecInitRate*see) / (see + 1)
		if c.sumAdapt += mu; c.sumAdapt > aecAdaptedSum {
			c.adapted = true
		}
		for k := range c.step {
			c.step[k] = 2 * mu / (c.xpow[k] + aecReg)
		}
	} else {
		rer := min(max((1e-4*sxx+3*c.leak*syy)/(see+1), sey*sey/(1+see*syy)), 0.5)
		for k := range c.step {
			e := abs2(c.es[k]) + 1
			r := min(c.leak*abs2(c.ys[k]), 0.5*e)
			r = 0.7*r + 0.3*rer*e
			c.step[k] = 2 * (r / e) / (c.xpow[k] + aecReg)
		}
	}
	for m := 0; m < aecParts; m++ {
		wr, xr := c.w[m*aecBins:(m+1)*aecBins], c.row(m)
		for k := range wr {
			x := xr[k]
			wr[k] += complex(c.step[k], 0) * complex(real(x), -imag(x)) * c.es[k]
		}
	}
	// The newest partition is constrained every block, the others in turn.
	c.constrain(0)
	c.constrain(1 + c.rot)
	c.rot = (c.rot + 1) % (aecParts - 1)
}

// constrain cuts partition m's filter back to aecBlock taps: a step wraps
// around.
func (c *echoCanceller) constrain(m int) {
	wr := c.w[m*aecBins : (m+1)*aecBins]
	c.f.inverseReal(wr, c.tmp[:])
	clear(c.tmp[aecBlock:])
	c.f.forwardReal(c.tmp[:], wr)
}

// resum recounts the running sums, so that their rounding never drifts.
func (c *echoCanceller) resum() {
	clear(c.xpow[:])
	for m := 0; m < aecParts; m++ {
		for k, v := range c.row(m) {
			c.xpow[k] += abs2(v)
		}
	}
	c.xenSum = 0
	for _, v := range c.xen {
		c.xenSum += v
	}
}

func clamp16(v float64) int16 {
	return int16(math.Round(min(max(v, -32768), 32767)))
}
