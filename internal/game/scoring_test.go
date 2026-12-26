package game

import "testing"

// tetris.wiki/Scoring, "Recent guideline compatible games".
func TestClearPointsTable(t *testing.T) {
	cases := []struct {
		name  string
		clear Clear
		want  int // at level 1
	}{
		{"nothing", Clear{}, 0},
		{"single", Clear{Lines: 1}, 100},
		{"double", Clear{Lines: 2}, 300},
		{"triple", Clear{Lines: 3}, 500},
		{"quad", Clear{Lines: 4}, 800},
		{"mini t-spin no lines", Clear{Spin: TSpinMini}, 100},
		{"t-spin no lines", Clear{Spin: TSpinFull}, 400},
		{"mini t-spin single", Clear{Lines: 1, Spin: TSpinMini}, 200},
		{"t-spin single", Clear{Lines: 1, Spin: TSpinFull}, 800},
		{"mini t-spin double", Clear{Lines: 2, Spin: TSpinMini}, 400},
		{"t-spin double", Clear{Lines: 2, Spin: TSpinFull}, 1200},
		{"t-spin triple", Clear{Lines: 3, Spin: TSpinFull}, 1600},
		{"a three-line mini is a t-spin triple", Clear{Lines: 3, Spin: TSpinMini}, 1600},
		{"a four-line mini is a quad", Clear{Lines: 4, Spin: TSpinMini}, 800},
		// Back-to-Back: × 1.5, difficult clears only.
		{"b2b jetris", Clear{Lines: 4, BackToBack: true}, 1200},
		{"b2b t-spin single", Clear{Lines: 1, Spin: TSpinFull, BackToBack: true}, 1200},
		{"b2b t-spin double", Clear{Lines: 2, Spin: TSpinFull, BackToBack: true}, 1800},
		{"b2b t-spin triple", Clear{Lines: 3, Spin: TSpinFull, BackToBack: true}, 2400},
		{"b2b mini t-spin single", Clear{Lines: 1, Spin: TSpinMini, BackToBack: true}, 300},
		{"b2b mini t-spin double", Clear{Lines: 2, Spin: TSpinMini, BackToBack: true}, 600},
		{"a single is never b2b", Clear{Lines: 1, BackToBack: true}, 100},
		{"a t-spin with no lines is never b2b", Clear{Spin: TSpinFull, BackToBack: true}, 400},
		// Combo: 50 each, from the second clear of a run.
		{"first clear of a run", Clear{Lines: 1, Combo: 0}, 100},
		{"second clear of a run", Clear{Lines: 1, Combo: 1}, 150},
		{"fifth clear of a run", Clear{Lines: 2, Combo: 4}, 500},
		{"combo needs lines", Clear{Spin: TSpinFull, Combo: 3}, 400},
		// A perfect clear adds to the clear it came with.
		{"single perfect clear", Clear{Lines: 1, Perfect: true}, 900},
		{"double perfect clear", Clear{Lines: 2, Perfect: true}, 1500},
		{"triple perfect clear", Clear{Lines: 3, Perfect: true}, 2300},
		{"jetris perfect clear", Clear{Lines: 4, Perfect: true}, 2800},
		{"b2b jetris perfect clear", Clear{Lines: 4, BackToBack: true, Perfect: true}, 4400},
		{"t-spin double perfect clear", Clear{Lines: 2, Spin: TSpinFull, Perfect: true}, 2400},
		{"perfect needs lines", Clear{Perfect: true}, 0},
		{"everything at once", Clear{Lines: 4, BackToBack: true, Combo: 2, Perfect: true}, 4500},
	}
	for _, tc := range cases {
		if got := tc.clear.Points(1); got != tc.want {
			t.Errorf("%s: Points(1) = %d, want %d", tc.name, got, tc.want)
		}
		if got := tc.clear.Points(3); got != 3*tc.want {
			t.Errorf("%s: Points(3) = %d, want %d", tc.name, got, 3*tc.want)
		}
	}
	if got := (Clear{Lines: 1}).Points(0); got != 100 {
		t.Errorf("level 0 is played as level 1: got %d", got)
	}
}

func TestClearDifficult(t *testing.T) {
	for _, tc := range []struct {
		clear Clear
		want  bool
	}{
		{Clear{Lines: 1}, false}, {Clear{Lines: 2}, false}, {Clear{Lines: 3}, false},
		{Clear{Lines: 4}, true},
		{Clear{Lines: 1, Spin: TSpinMini}, true}, {Clear{Lines: 1, Spin: TSpinFull}, true},
		{Clear{Lines: 3, Spin: TSpinFull}, true},
		{Clear{Spin: TSpinFull}, false}, {Clear{Spin: TSpinMini}, false}, {Clear{}, false},
	} {
		if got := tc.clear.Difficult(); got != tc.want {
			t.Errorf("%+v: Difficult = %v, want %v", tc.clear, got, tc.want)
		}
	}
}

// tetris.wiki/Garbage, "General Garbage System in Guideline Games", and the
// plain rule of one row per line.
func TestClearAttackRows(t *testing.T) {
	cases := []struct {
		name  string
		clear Clear
		want  int
	}{
		{"nothing", Clear{}, 0},
		{"single", Clear{Lines: 1}, 0},
		{"double", Clear{Lines: 2}, 1},
		{"triple", Clear{Lines: 3}, 2},
		{"quad", Clear{Lines: 4}, 4},
		{"mini t-spin single", Clear{Lines: 1, Spin: TSpinMini}, 0},
		{"mini t-spin double", Clear{Lines: 2, Spin: TSpinMini}, 1},
		{"t-spin single", Clear{Lines: 1, Spin: TSpinFull}, 2},
		{"t-spin double", Clear{Lines: 2, Spin: TSpinFull}, 4},
		{"t-spin triple", Clear{Lines: 3, Spin: TSpinFull}, 6},
		{"t-spin no lines", Clear{Spin: TSpinFull}, 0},
		// Back-to-Back bonus.
		{"b2b mini t-spin single", Clear{Lines: 1, Spin: TSpinMini, BackToBack: true}, 1},
		{"b2b mini t-spin double", Clear{Lines: 2, Spin: TSpinMini, BackToBack: true}, 2},
		{"b2b t-spin single", Clear{Lines: 1, Spin: TSpinFull, BackToBack: true}, 3},
		{"b2b t-spin double", Clear{Lines: 2, Spin: TSpinFull, BackToBack: true}, 6},
		{"b2b t-spin triple", Clear{Lines: 3, Spin: TSpinFull, BackToBack: true}, 9},
		{"b2b jetris", Clear{Lines: 4, BackToBack: true}, 6},
		{"a double is never b2b", Clear{Lines: 2, BackToBack: true}, 1},
		// Perfect clear: 10 more.
		{"single perfect clear", Clear{Lines: 1, Perfect: true}, 10},
		{"jetris perfect clear", Clear{Lines: 4, Perfect: true}, 14},
		{"b2b jetris perfect clear", Clear{Lines: 4, BackToBack: true, Perfect: true}, 16},
		{"combos send nothing extra", Clear{Lines: 2, Combo: 5}, 1},
		{"negative lines", Clear{Lines: -1}, 0},
	}
	for _, tc := range cases {
		if got := tc.clear.AttackRows(true); got != tc.want {
			t.Errorf("%s: AttackRows(guideline) = %d, want %d", tc.name, got, tc.want)
		}
		if got, want := tc.clear.AttackRows(false), max(tc.clear.Lines, 0); got != want {
			t.Errorf("%s: AttackRows(legacy) = %d, want %d (one row per line)", tc.name, got, want)
		}
	}
}

func TestClearName(t *testing.T) {
	for _, tc := range []struct {
		clear Clear
		want  string
	}{
		{Clear{}, ""},
		{Clear{Lines: 1}, "SINGLE"},
		{Clear{Lines: 4}, "QUAD"},
		{Clear{Spin: TSpinFull}, "T-SPIN"},
		{Clear{Spin: TSpinMini}, "MINI T-SPIN"},
		{Clear{Lines: 2, Spin: TSpinFull}, "T-SPIN DOUBLE"},
		{Clear{Lines: 1, Spin: TSpinMini}, "MINI T-SPIN SINGLE"},
		{Clear{Lines: 3, Spin: TSpinMini}, "T-SPIN TRIPLE"},
		{Clear{Lines: 4, Spin: TSpinMini}, "QUAD"},
	} {
		if got := tc.clear.Name(); got != tc.want {
			t.Errorf("%+v: Name = %q, want %q", tc.clear, got, tc.want)
		}
	}
}

func TestDropPoints(t *testing.T) {
	if got := DropPoints(3, 7); got != 17 {
		t.Errorf("DropPoints(3, 7) = %d, want 17 (1 per soft cell, 2 per hard cell)", got)
	}
	if got := DropPoints(-1, -1); got != 0 {
		t.Errorf("DropPoints(-1, -1) = %d, want 0", got)
	}
}

func TestIsPerfectClear(t *testing.T) {
	pf := NewPlayfieldWithHeight(4, 3)
	if !IsPerfectClear(pf.Rows) {
		t.Fatal("an empty board is a perfect clear")
	}
	pf.Rows[2].Cells[1] = Cell{Occupied: true, Active: true, PlayerIdx: 1}
	if !IsPerfectClear(pf.Rows) {
		t.Fatal("another player's falling piece does not spoil a perfect clear")
	}
	pf.Rows[2].Cells[0] = Cell{Occupied: true, Adversarial: true}
	if IsPerfectClear(pf.Rows) {
		t.Fatal("a garbage cell is a locked cell: not a perfect clear")
	}
	pf.Rows[2].Cells[0] = Cell{Occupied: true, PieceType: PieceI}
	if IsPerfectClear(pf.Rows) {
		t.Fatal("a locked cell: not a perfect clear")
	}
}

// tBoard draws a board: '#' is locked, 'a' another player's falling cell.
func tBoard(t *testing.T, rows ...string) *Playfield {
	t.Helper()
	pf := NewPlayfieldWithHeight(len(rows[0]), len(rows))
	for r, row := range rows {
		for c, ch := range row {
			switch ch {
			case '#':
				pf.Rows[r].Cells[c] = Cell{Occupied: true, PieceType: PieceJ}
			case 'a':
				pf.Rows[r].Cells[c] = Cell{Occupied: true, Active: true, PlayerIdx: 7}
			}
		}
	}
	return pf
}

func TestDetectTSpin(t *testing.T) {
	rotated := SpinState{Rotated: true}
	// A T-spin double slot, the T pointing down into it.
	slot := tBoard(t,
		"......",
		".#....",
		"......",
		".#.#..",
		"######",
	)
	down := Piece{Type: PieceT, Orientation: 2, Row: 1, Col: 1}
	if got := DetectTSpin(down, slot, rotated); got != TSpinFull {
		t.Errorf("T pointing down into a slot, rotated: %v, want full", got)
	}
	if got := DetectTSpin(down, slot, SpinState{}); got != TSpinNone {
		t.Errorf("the same T shifted into place: %v, want none", got)
	}
	open := tBoard(t,
		"......",
		"......",
		"......",
		".#.#..",
		"######",
	)
	if got := DetectTSpin(down, open, rotated); got != TSpinNone {
		t.Errorf("two corners: %v, want none", got)
	}
	transient := tBoard(t,
		"......",
		".a....",
		"......",
		".#.#..",
		"######",
	)
	if got := DetectTSpin(down, transient, rotated); got != TSpinNone {
		t.Errorf("a falling piece as the third corner: %v, want none", got)
	}
	// The T points up, flat on the floor, with one front corner open.
	mini := tBoard(t,
		"......",
		"......",
		".#....",
		"......",
		"######",
	)
	up := Piece{Type: PieceT, Orientation: 0, Row: 2, Col: 1}
	if got := DetectTSpin(up, mini, rotated); got != TSpinMini {
		t.Errorf("T pointing up under a one-corner overhang: %v, want mini", got)
	}
	if got := DetectTSpin(up, mini, SpinState{Rotated: true, Kick: LastKick}); got != TSpinFull {
		t.Errorf("the same Mini via the last kick: %v, want full", got)
	}
	// A half turn is a rotation too, but its table has no T-spin-triple
	// kick.
	if got := DetectTSpin(down, slot, SpinState{Rotated: true, Half: true}); got != TSpinFull {
		t.Errorf("T half-turned into the slot: %v, want full", got)
	}
	if got := DetectTSpin(up, mini, SpinState{Rotated: true, Kick: LastKick, Half: true}); got != TSpinMini {
		t.Errorf("the Mini via a half turn's kick %d: %v, want mini", LastKick, got)
	}
	// Its front corners are the left pair.
	left := Piece{Type: PieceT, Orientation: 3, Row: 2, Col: 0}
	walled := tBoard(t,

		"......",
		"......",
		"#.....",
		"......",
		"#.#...",
	)
	if got := DetectTSpin(left, walled, rotated); got != TSpinFull {
		t.Errorf("T pointing left with both left corners filled: %v, want full", got)
	}
	// The box's bottom row is below the floor: both front corners are
	// filled.
	floor := tBoard(t,
		"......",
		"......",
		"......",
		"#.#...",
		"......",
	)
	if got := DetectTSpin(Piece{Type: PieceT, Orientation: 2, Row: 3, Col: 0}, floor, rotated); got != TSpinFull {
		t.Errorf("the floor as the front corners: %v, want full", got)
	}
	if got := DetectTSpin(Piece{Type: PieceL, Orientation: 2, Row: 1, Col: 1}, slot, rotated); got != TSpinNone {
		t.Errorf("an L: %v, want none", got)
	}
}

func TestRotateKickReportsTheKick(t *testing.T) {
	pf := NewPlayfieldWithHeight(10, 6)
	p := Piece{Type: PieceT, Orientation: 0, Row: 1, Col: 3}
	if _, kick, ok := RotateKick(p, TurnCW, pf); !ok || kick != 0 {
		t.Fatalf("free rotation: kick %d ok %v, want kick 0 ok true", kick, ok)
	}
	// In place, its bar would stick out at column -1.
	wall := Piece{Type: PieceT, Orientation: 1, Row: 1, Col: -1}
	if _, kick, ok := RotateKick(wall, TurnCCW, pf); !ok || kick != 1 {
		t.Fatalf("wall kick: kick %d ok %v, want kick 1 ok true", kick, ok)
	}
	if _, _, ok := RotateKick(Piece{Type: PieceO, Row: 1, Col: 1}, TurnCW, pf); ok {
		t.Fatal("the O never rotates")
	}
}

// A 180 spin counts as a full T-spin; four lines are a quad whatever turned
// the piece.
func TestClear180Spin(t *testing.T) {
	for _, c := range []struct {
		clear  Clear
		points int
		name   string
		rows   int
	}{
		{Clear{Spin: TSpin180}, 400, "180 SPIN", 0},
		{Clear{Lines: 1, Spin: TSpin180}, 800, "180 SPIN SINGLE", 2},
		{Clear{Lines: 2, Spin: TSpin180}, 1200, "180 SPIN DOUBLE", 4},
		{Clear{Lines: 3, Spin: TSpin180}, 1600, "180 SPIN TRIPLE", 6},
		{Clear{Lines: 2, Spin: TSpin180, BackToBack: true}, 1800, "180 SPIN DOUBLE", 6},
		{Clear{Lines: 4, Spin: TSpin180}, 800, "QUAD", 4},
	} {
		if got := c.clear.Points(1); got != c.points {
			t.Errorf("%+v: Points = %d, want %d", c.clear, got, c.points)
		}
		if got := c.clear.Name(); got != c.name {
			t.Errorf("%+v: Name = %q, want %q", c.clear, got, c.name)
		}
		if got := c.clear.AttackRows(true); got != c.rows {
			t.Errorf("%+v: AttackRows = %d, want %d", c.clear, got, c.rows)
		}
	}
	if !(Clear{Lines: 1, Spin: TSpin180}).Difficult() || (Clear{Spin: TSpin180}).Difficult() {
		t.Error("a 180 spin that cleared lines is difficult; one that cleared nothing is not")
	}
}

// After a half turn, any piece that cannot shift left, right or up is a 180
// spin; after a quarter turn only a T spins.
func TestDetectSpin(t *testing.T) {
	half := SpinState{Rotated: true, Half: true}
	// Nothing to the S's left or right, and an overhang above.
	wedged := tBoard(t,
		"......",
		"##....",
		"#..###",
		"#..###",
		"######",
	)
	s := Piece{Type: PieceS, Orientation: 0, Row: 1, Col: 1} // cells (1,2),(1,3),(2,1),(2,2)
	if !CanPlace(s, wedged) {
		t.Fatal("setup: the S must fit its slot")
	}
	if got := DetectSpin(s, wedged, half); got != TSpin180 {
		t.Errorf("S wedged after a half turn: %v, want a 180 spin", got)
	}
	if got := DetectSpin(s, wedged, SpinState{Rotated: true}); got != TSpinNone {
		t.Errorf("the same S after a quarter turn: %v, want none (only a T spins by the corner rule)", got)
	}
	if got := DetectSpin(s, wedged, SpinState{}); got != TSpinNone {
		t.Errorf("the same S shifted into place: %v, want none", got)
	}
	open := tBoard(t,
		"......",
		"......",
		"......",
		"#..###",
		"######",
	)
	if got := DetectSpin(s, open, half); got != TSpinNone {
		t.Errorf("S with room beside it after a half turn: %v, want none", got)
	}
	// Three corners filled.
	slot := tBoard(t,
		"......",
		".#....",
		"......",
		".#.#..",
		"######",
	)
	down := Piece{Type: PieceT, Orientation: 2, Row: 1, Col: 1}
	if got := DetectSpin(down, slot, SpinState{Rotated: true}); got != TSpinFull {
		t.Errorf("T in its slot after a quarter turn: %v, want full", got)
	}
	if got := DetectSpin(down, slot, half); got != TSpin180 {
		t.Errorf("T in its slot after a half turn: %v, want a 180 spin", got)
	}
}
