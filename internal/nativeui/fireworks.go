package nativeui

import (
	"bytes"
	_ "embed"
	"image"
	"image/color"
	"math"
	"math/rand"
	"slices"
	"sync"
	"time"

	"gioui.org/op"
	"gioui.org/op/clip"
)

// Victory fireworks over the whole game screen when the local player or their
// team wins. A show is rolled once and every frame is a pure function of
// gtx.Now, looping until the App drops it. Rockets rise and burst into a small
// logo built from particles sampled off an icon, which holds, then flies apart.

const (
	fwRocketCount = 12
	fwLaunchGap   = 420 * time.Millisecond  // between launches
	fwLogoDur     = 2400 * time.Millisecond // one burst: pop in, hold, scatter
	fwLogoGrid    = 22                      // samples per side of the icon
)

// The rocket streaks' warm white.
var fwWhite = colorN{R: 0xff, G: 0xf2, B: 0xd0, A: 0xff}

// The Synadia "Symbol", from https://www.synadia.com/about/brand.
//
//go:embed synadia-icon.png
var synadiaIconPNG []byte

// The colors a burst's blocks may turn to as they fly out.
var fwBurstPalette = []colorN{
	{R: 0xff, G: 0xd7, B: 0x00, A: 0xff}, // gold
	{R: 0xff, G: 0x40, B: 0x40, A: 0xff}, // red
	{R: 0x30, G: 0xff, B: 0x60, A: 0xff}, // green
	{R: 0x40, G: 0x80, B: 0xff, A: 0xff}, // blue
	{R: 0xc0, G: 0x60, B: 0xff, A: 0xff}, // purple
	{R: 0xff, G: 0xff, B: 0xff, A: 0xff}, // silver-white
}

// fwRocket is one launch: positions are fractions of the window, times offsets
// from the show's start.
type fwRocket struct {
	fx      float64 // launch and apex x
	apexFy  float64
	launch  time.Duration
	rise    time.Duration // from the bottom edge to the apex
	synadia bool          // bursts into the Synadia logo, not the NATS "N"
	tinted  bool          // the blocks turn to tintCol, else keep the logo's colors
	tintCol colorN
}

type fireworksShow struct {
	start   time.Time
	cycle   time.Duration // one pass, to the end of the last burst
	rockets []fwRocket
}

// newFireworksShow rolls a show. The seed only varies its look.
func newFireworksShow(now time.Time) *fireworksShow {
	rng := rand.New(rand.NewSource(now.UnixNano()))
	show := &fireworksShow{start: now}
	for i := range fwRocketCount {
		r := fwRocket{
			fx:     0.08 + 0.84*rng.Float64(),
			apexFy: 0.10 + 0.35*rng.Float64(),
			launch: time.Duration(i)*fwLaunchGap + time.Duration(rng.Int63n(int64(200*time.Millisecond))),
			rise:   550*time.Millisecond + time.Duration(rng.Int63n(int64(350*time.Millisecond))),
			// One in ten, and at least one a show (below).
			synadia: rng.Intn(10) == 0,
			// One burst in three keeps the logo's colors.
			tinted:  rng.Float64() >= 1.0/3,
			tintCol: fwBurstPalette[rng.Intn(len(fwBurstPalette))],
		}
		show.cycle = max(show.cycle, r.launch+r.rise+fwLogoDur)
		show.rockets = append(show.rockets, r)
	}
	if !slices.ContainsFunc(show.rockets, func(r fwRocket) bool { return r.synadia }) {
		show.rockets[rng.Intn(len(show.rockets))].synadia = true
	}
	return show
}

func (fw *fireworksShow) active(now time.Time) bool {
	return fw != nil && now.Sub(fw.start) >= 0
}

// fireworksOverlay draws the show over the whole constraint area. It is paint
// only, so input reaches the widgets below.
func fireworksOverlay(gtx C, fw *fireworksShow) D {
	sz := gtx.Constraints.Max
	el := gtx.Now.Sub(fw.start)
	if el < 0 {
		return D{Size: sz}
	}
	defer clip.Rect{Max: sz}.Push(gtx.Ops).Pop()
	el %= fw.cycle
	w, h := float64(sz.X), float64(sz.Y)
	m := min(w, h)
	for _, r := range fw.rockets {
		t := el - r.launch
		if t < 0 || t >= r.rise+fwLogoDur {
			continue
		}
		x, apexY := r.fx*w, r.apexFy*h
		if t < r.rise {
			drawRocketStreak(gtx.Ops, x, apexY, h, m, float64(t)/float64(r.rise))
		} else {
			drawLogoBurst(gtx.Ops, r, x, apexY, m, float64(t-r.rise)/float64(fwLogoDur))
		}
	}
	return D{Size: sz}
}

// drawRocketStreak draws the rising rocket at progress p, 0 at the bottom edge
// and 1 at the apex: a bright head and a fading tail.
func drawRocketStreak(ops *op.Ops, x, apexY, h, m, p float64) {
	y := int(h - easeOutCubic(p)*(h-apexY))
	wpx := int(max(2, 0.004*m))
	head := int(max(6, 0.014*m))
	px := int(math.Round(x)) - wpx/2
	fillRect(ops, image.Rect(px, y, px+wpx, y+head), fwWhite)
	for i := 1; i <= 2; i++ {
		ty := y + head + i*head
		fillRect(ops, image.Rect(px, ty, px+wpx, ty+head/2), withAlpha(fwWhite, 0.5/float64(i)))
	}
}

// When in a burst's life (0..1) the logo blows apart.
const fwScatterStart = 0.5

// drawLogoBurst draws a burst at progress te: the logo pops out over the first
// quarter, holds while drifting down, then its blocks fly apart, shrinking and
// falling. They fade only at the very end, and a tinted burst's change color on
// the way.
func drawLogoBurst(ops *op.Ops, r fwRocket, cx, cy, m, te float64) {
	pts := fwLogoPoints()
	if r.synadia {
		if sp := fwSynadiaPoints(); len(sp) > 0 { // else decoding failed: the "N"
			pts = sp
		}
	}
	ts := clampF((te-fwScatterStart)/(1-fwScatterStart), 0, 1) // progress through the scatter
	alpha := clampF((1-ts)/0.25, 0, 1)                         // solid until the last quarter
	if alpha <= 0 {
		return
	}
	side := 0.15 * m * easeOutBack(clampF(te/0.25, 0, 1))
	droop := 0.06*m*te*te + 0.12*m*ts*ts // a drift while intact, gravity once flying
	fling := 0.35 * m * easeOutCubic(ts)
	dot := int(max(2, 0.15*m/fwLogoGrid))
	blk := int(max(1, float64(dot)*(1-0.75*ts))) // from a full cell to a spark
	off := (dot - blk) / 2                       // centers the shrinking block in its cell
	tint := 0.0
	if r.tinted {
		tint = easeOutCubic(clampF(ts/0.6, 0, 1))
	}
	for _, p := range pts {
		col := p.col
		if tint > 0 {
			col = lerpColor(p.col, r.tintCol, tint)
		}
		px := int(math.Round(cx+p.dx*side+p.sx*fling)) + off
		py := int(math.Round(cy+p.dy*side+p.sy*fling+droop)) + off
		fillRect(ops, image.Rect(px, py, px+blk, py+blk), withAlpha(col, alpha))
	}
}

func easeOutCubic(t float64) float64 {
	u := 1 - clampF(t, 0, 1)
	return 1 - u*u*u
}

// fwLogoPt is one particle of a logo: its offset from the center in [-0.5,
// 0.5]², its scatter velocity and its color.
type fwLogoPt struct {
	dx, dy float64
	sx, sy float64
	col    colorN
}

var (
	fwLogoPoints    = sync.OnceValue(func() []fwLogoPt { return sampleLogoPoints(natsIconPNG, 42) })
	fwSynadiaPoints = sync.OnceValue(func() []fwLogoPt { return sampleLogoPoints(synadiaIconPNG, 43) })
)

// sampleLogoPoints samples a PNG on a fwLogoGrid² grid, a particle per mostly
// opaque sample. Each flies straight out from the center (in a random direction
// if it sits there) at a jittered speed. The seed is fixed, so the points are
// too. Nil if decoding fails.
func sampleLogoPoints(pngData []byte, seed int64) []fwLogoPt {
	img, _, err := image.Decode(bytes.NewReader(pngData))
	if err != nil {
		return nil
	}
	rng := rand.New(rand.NewSource(seed))
	b := img.Bounds()
	var pts []fwLogoPt
	for gy := range fwLogoGrid {
		for gx := range fwLogoGrid {
			px := b.Min.X + (2*gx+1)*b.Dx()/(2*fwLogoGrid)
			py := b.Min.Y + (2*gy+1)*b.Dy()/(2*fwLogoGrid)
			c := color.NRGBAModel.Convert(img.At(px, py)).(color.NRGBA)
			if c.A < 128 {
				continue
			}
			c.A = 0xff
			dx := float64(gx)/(fwLogoGrid-1) - 0.5
			dy := float64(gy)/(fwLogoGrid-1) - 0.5
			ang := math.Atan2(dy, dx)
			if math.Hypot(dx, dy) < 0.05 {
				ang = 2 * math.Pi * rng.Float64()
			}
			speed := 0.6 + 0.8*rng.Float64()
			pts = append(pts, fwLogoPt{
				dx: dx, dy: dy,
				sx: speed * math.Cos(ang), sy: speed * math.Sin(ang),
				col: c,
			})
		}
	}
	return pts
}
