package nativeui

import (
	"image"
	"maps"
	"math"
	"time"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/render"
)

// Client-local arcade effects, derived from committed board state: nothing here
// is published or changes the game.

// The garbage impact judder: a horizontal sine wobble decaying to rest.
const (
	shakeDur    = 420 * time.Millisecond
	shakeCycles = 4
)

// boardShakeOffset is the judder's X offset (px) at `since` past its epoch,
// starting at a third of a cell. Zero outside the window.
func boardShakeOffset(cellPx int, since time.Duration) int {
	if since < 0 || since >= shakeDur {
		return 0
	}
	t := float64(since) / float64(shakeDur)
	amp := float64(cellPx) / 3 * (1 - t)
	return int(amp * math.Sin(2*math.Pi*shakeCycles*t))
}

// A rejected write's recoil. The piece flies back from where the lost step
// wanted it, accelerating for casSnapDur, then buzzes for casKickDur with a
// slow decay: 12 swings a second is as fast as 60 Hz frames resolve. It follows
// the piece wherever the board draws it meanwhile. casWantBlink is the period
// of the outline blinking where the lost step wanted the piece, lit for the
// first half.
const (
	casSnapDur    = 160 * time.Millisecond
	casKickDur    = 1000 * time.Millisecond
	casKickCycles = 12
	casKickAmp    = 6.0 // the buzz's swing is a cell over this
	casRecoilDur  = casSnapDur + casKickDur
	casWantBlink  = 150 * time.Millisecond
)

// casRecoilOffset is the recoil's paint offset (px) at `since` past the kick.
// from is where the lost step wanted the piece relative to where it stands, in
// cells (columns, rows): the piece flies back from there and buzzes along that
// line. A zero from (a lost spawn, lock or gravity step) goes straight to the
// buzz. Zero outside the window.
func casRecoilOffset(cellPx int, from [2]float64, since time.Duration) image.Point {
	if since < 0 {
		return image.Point{}
	}
	if from == ([2]float64{}) {
		return casVibration(cellPx, 1, 0.5, since)
	}
	if since < casSnapDur {
		t := float64(since) / float64(casSnapDur)
		k := 1 - t*t // accelerating all the way
		return image.Pt(int(math.Round(from[0]*float64(cellPx)*k)), int(math.Round(from[1]*float64(cellPx)*k)))
	}
	n := math.Hypot(from[0], from[1])
	return casVibration(cellPx, from[0]/n, from[1]/n, since-casSnapDur)
}

// casVibration is the buzz along (dx, dy) at `since` past its start, beginning
// and ending at rest. Zero outside the window.
func casVibration(cellPx int, dx, dy float64, since time.Duration) image.Point {
	if since < 0 || since >= casKickDur {
		return image.Point{}
	}
	t := float64(since) / float64(casKickDur)
	swing := float64(cellPx) / casKickAmp * math.Sqrt(1-t) * math.Sin(2*math.Pi*casKickCycles*t)
	return image.Pt(int(math.Round(swing*dx)), int(math.Round(swing*dy)))
}

// trackRecoil returns the cells to paint at the recoil's offset: the local
// piece as the board draws it this frame, nil once the recoil is over.
func (a *App) trackRecoil(gtx C, snap engine.BoardSnapshot, localIdx int, kickAt time.Time) map[[2]int]bool {
	if kickAt.IsZero() || gtx.Now.Sub(kickAt) >= casRecoilDur {
		return nil
	}
	cells := activePieceCells(snap, localIdx)
	if cells != nil {
		animate(gtx)
	}
	return cells
}

// cellsDisplacement is from's centroid relative to to's, in cells (columns,
// rows).
func cellsDisplacement(from, to map[[2]int]bool) [2]float64 {
	centroid := func(cells map[[2]int]bool) (x, y float64) {
		for rc := range cells {
			x += float64(rc[1])
			y += float64(rc[0])
		}
		n := float64(len(cells))
		return x / n, y / n
	}
	fx, fy := centroid(from)
	tx, ty := centroid(to)
	return [2]float64{fx - tx, fy - ty}
}

// activePieceCells is the player's falling piece as the drawn board has it, nil
// when there is none.
func activePieceCells(snap engine.BoardSnapshot, playerIdx int) map[[2]int]bool {
	var cells map[[2]int]bool
	for r, row := range snap.Rows {
		for c, cell := range row.Cells {
			if cell.Active && cell.PlayerIdx == playerIdx {
				if cells == nil {
					cells = make(map[[2]int]bool, 4)
				}
				cells[[2]int{r, c}] = true
			}
		}
	}
	return cells
}

// ghostCells is the landing position of the player's falling piece, nil when
// there is no piece or it already rests there. It follows the real hard drop's
// collision rules, the shared boards' included.
func ghostCells(snap engine.BoardSnapshot, playerIdx int, gmode config.GameMode) map[[2]int]game.PieceType {
	pf := &game.Playfield{Width: snap.Width, Height: snap.Height, Rows: snap.Rows}
	p := pf.ActivePieceForPlayer(playerIdx)
	if p == nil {
		return nil
	}
	var dest game.Piece
	if gmode == config.ModeCompetitive {
		dest = game.HardDropDestination(*p, pf)
	} else {
		dest = game.HardDropDestinationCoop(*p, pf, playerIdx)
	}
	if dest.Row == p.Row {
		return nil
	}
	cells := make(map[[2]int]game.PieceType, 4)
	for _, rc := range dest.Cells() {
		cells[rc] = p.Type
	}
	return cells
}

// landedGarbage strobes the rows that arrived since prev garbage rows were
// seen, each in its attacker's color. New garbage always fills the bottom rows.
// Nil when none landed.
func landedGarbage(snap engine.BoardSnapshot, prev, cur int, now time.Time) map[int]rowStrobe {
	if cur <= prev {
		return nil
	}
	rows := make(map[int]rowStrobe, cur-prev)
	for r := snap.Height - (cur - prev); r < snap.Height; r++ {
		rows[r] = rowStrobe{start: now, col: render.PlayerColorRGBA(garbageAttacker(snap.Rows[r]))}
	}
	return rows
}

func adversarialRows(snap engine.BoardSnapshot) int {
	pf := game.Playfield{Width: snap.Width, Height: snap.Height, Rows: snap.Rows}
	return pf.AdversarialRowCount()
}

// detectGarbage strobes the garbage that landed on the own board since the last
// frame and starts the impact shake. The first look at a game only seeds the
// count: a rejoin must not celebrate the stack it finds.
func (a *App) detectGarbage(gtx C, snap engine.BoardSnapshot) {
	now, cur := time.Now(), adversarialRows(snap)
	a.mu.Lock()
	defer a.mu.Unlock()
	prev, seen := a.garbageRows, a.garbageSeen
	a.garbageRows, a.garbageSeen = cur, true
	if rows := landedGarbage(snap, prev, cur, now); seen && rows != nil {
		maps.Copy(a.rowStrobes, rows)
		a.shakeStart = now
		animate(gtx)
	}
}

// detectGarbageOn is detectGarbage for a spectator's board (a player index or a
// team), without the shake.
func (a *App) detectGarbageOn(gtx C, board int, snap engine.BoardSnapshot) {
	cur := adversarialRows(snap)
	a.mu.Lock()
	defer a.mu.Unlock()
	prev, seen := a.specGarbageRows[board]
	a.specGarbageRows[board] = cur
	if rows := landedGarbage(snap, prev, cur, time.Now()); seen && rows != nil {
		if a.specRowStrobes[board] == nil {
			a.specRowStrobes[board] = map[int]rowStrobe{}
		}
		maps.Copy(a.specRowStrobes[board], rows)
		animate(gtx)
	}
}

// garbageAttacker is the PlayerIdx on the row's adversarial cells.
func garbageAttacker(row game.Row) int {
	for _, c := range row.Cells {
		if c.Adversarial {
			return c.PlayerIdx
		}
	}
	return 0
}
