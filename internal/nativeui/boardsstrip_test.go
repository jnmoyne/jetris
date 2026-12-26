package nativeui

import (
	"testing"

	"gioui.org/widget"

	"jetris/internal/engine"
	"jetris/internal/game"
)

func stripBoards(n, rows, cols int) []labeledBoard {
	out := make([]labeledBoard, n)
	for i := range out {
		r := make([]game.Row, rows)
		for j := range r {
			r[j] = game.NewRow(cols)
		}
		out[i] = labeledBoard{label: "p", idx: i, snap: engine.BoardSnapshot{Width: cols, Height: rows, Rows: r}}
	}
	return out
}

// Boards of any height fit the room they are given: an old archive's are taller
// than config.VisibleRows.
func TestBoardsStripFitsItsBoards(t *testing.T) {
	a := newTestApp()
	for _, rows := range []int{20, 26, 30} {
		for _, n := range []int{1, 2, 6} {
			for _, sz := range [][2]int{{1200, 820}, {1200, 500}, {1000, 300}, {390, 560}} {
				gtx := looseCtx(sz[0], sz[1])
				d := a.boardsStrip(gtx, new(widget.List), stripBoards(n, rows, 10))
				if d.Size.Y > sz[1] || d.Size.X > sz[0] {
					t.Errorf("%d board(s) of %d rows in a %dx%d window: strip is %v", n, rows, sz[0], sz[1], d.Size)
				}
			}
		}
	}
}

// A shorter board gets the bigger cell where the height settles it.
func TestBoardsStripCellFollowsTheRows(t *testing.T) {
	a := newTestApp()
	gtx := looseCtx(1000, 400)
	short := a.boardsStrip(gtx, new(widget.List), stripBoards(2, 20, 10))
	tall := a.boardsStrip(gtx, new(widget.List), stripBoards(2, 30, 10))
	if short.Size.X <= tall.Size.X {
		t.Errorf("20-row boards drawn %v, 30-row boards %v: the shorter pair should get the bigger cell", short.Size, tall.Size)
	}
}

// A bigger window draws the boards bigger, up to boardCellMaxDp.
func TestBoardsStripGrowsWithTheWindow(t *testing.T) {
	a := newTestApp()
	last := 0
	for _, sz := range [][2]int{{1200, 820}, {2560, 1440}, {3840, 2160}} {
		gtx := looseCtx(sz[0], sz[1])
		d := a.boardsStrip(gtx, new(widget.List), stripBoards(2, 20, 10))
		if d.Size.Y <= last {
			t.Fatalf("%dx%d window: strip is %v, want taller than the %d px of the smaller window", sz[0], sz[1], d.Size, last)
		}
		if d.Size.Y > sz[1] || d.Size.X > sz[0] {
			t.Fatalf("%dx%d window: strip is %v, past the window", sz[0], sz[1], d.Size)
		}
		last = d.Size.Y
	}
	// A 10-wide board at a 16 dp cell is 16×82/8 px across, with 16 px of
	// margin.
	gtx := looseCtx(2560, 1440)
	d := a.boardsStrip(gtx, new(widget.List), stripBoards(2, 20, 10))
	if old := 2 * (16*82/8 + 16); d.Size.X <= old {
		t.Fatalf("2560x1440 window: strip is %d px wide, want past the %d px of the old 16 dp cap", d.Size.X, old)
	}
}
