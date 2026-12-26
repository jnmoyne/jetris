package game

import (
	"testing"

	"jetris/internal/config"
)

func TestPieceCells(t *testing.T) {
	p := Piece{Type: PieceI, Orientation: 0, Row: 0, Col: 0}
	cells := p.Cells()
	if len(cells) != 4 {
		t.Fatalf("I piece should have 4 cells, got %d", len(cells))
	}
	expected := [][2]int{{1, 0}, {1, 1}, {1, 2}, {1, 3}}
	for i, c := range cells {
		if c != expected[i] {
			t.Errorf("I[0] cell %d: got %v, want %v", i, c, expected[i])
		}
	}

	p = Piece{Type: PieceO, Orientation: 0, Row: 5, Col: 3}
	cells = p.Cells()
	if len(cells) != 4 {
		t.Fatalf("O piece should have 4 cells, got %d", len(cells))
	}

	for pt := PieceI; pt <= PieceL; pt++ {
		for orient := 0; orient < 4; orient++ {
			p := Piece{Type: pt, Orientation: orient, Row: 10, Col: 3}
			cells := p.Cells()
			if len(cells) != 4 {
				t.Errorf("Piece %d orient %d: got %d cells, want 4", pt, orient, len(cells))
			}
		}
	}
}

func TestCanPlace(t *testing.T) {
	pf := NewPlayfield(config.StandardWidth)

	p := Piece{Type: PieceT, Orientation: 0, Row: 10, Col: 4}
	if !CanPlace(p, pf) {
		t.Error("T piece should be placeable in empty field")
	}

	p = Piece{Type: PieceI, Orientation: 0, Row: 10, Col: -1}
	if CanPlace(p, pf) {
		t.Error("piece at col -1 should not be placeable")
	}

	p = Piece{Type: PieceI, Orientation: 0, Row: 10, Col: 8}
	if CanPlace(p, pf) {
		t.Error("I piece at col 8 orient 0 should overflow right")
	}

	pf.Rows[10].Cells[5] = Cell{Occupied: true, PieceType: PieceT}
	p = Piece{Type: PieceT, Orientation: 0, Row: 9, Col: 4}
	// T cells: (9,5), (10,4), (10,5), (10,6).
	if CanPlace(p, pf) {
		t.Error("piece overlapping locked cell should not be placeable")
	}
}

func TestHardDropDestination(t *testing.T) {
	pf := NewPlayfield(config.StandardWidth)
	p := Piece{Type: PieceI, Orientation: 0, Row: 0, Col: 3}
	dest := HardDropDestination(p, pf)
	// The I's cells are one row below its anchor.
	expectedRow := config.TotalRows - 2
	if dest.Row != expectedRow {
		t.Errorf("hard drop destination: got row %d, want %d", dest.Row, expectedRow)
	}

	lastRow := config.TotalRows - 1
	for c := 0; c < 10; c++ {
		pf.Rows[lastRow].Cells[c] = Cell{Occupied: true, PieceType: PieceO}
	}
	dest = HardDropDestination(p, pf)
	if dest.Row != expectedRow-1 {
		t.Errorf("hard drop with locked bottom: got row %d, want %d", dest.Row, expectedRow-1)
	}
}

func TestCompletedRows(t *testing.T) {
	pf := NewPlayfield(config.StandardWidth)
	lastRow := config.TotalRows - 1
	for c := 0; c < 10; c++ {
		pf.Rows[lastRow].Cells[c] = Cell{Occupied: true, PieceType: PieceO}
	}
	rows := CompletedRows(pf)
	if len(rows) != 1 || rows[0] != lastRow {
		t.Errorf("completed rows: got %v, want [%d]", rows, lastRow)
	}

	pf.Rows[lastRow-1].Cells[0] = Cell{Active: true}
	for c := 1; c < 10; c++ {
		pf.Rows[lastRow-1].Cells[c] = Cell{Occupied: true, PieceType: PieceO}
	}
	rows = CompletedRows(pf)
	if len(rows) != 1 {
		t.Errorf("row with active cell should not be complete, got %v", rows)
	}
}

func TestLevel(t *testing.T) {
	for _, tc := range []struct{ lines, want int }{
		{-5, 1}, {0, 1}, {9, 1}, {10, 2}, {19, 2}, {20, 3}, {139, 14}, {140, 15}, {200, 15},
	} {
		if got := Level(tc.lines); got != tc.want {
			t.Errorf("Level(%d) = %d, want %d", tc.lines, got, tc.want)
		}
	}
}

func TestCellMarshalRoundTrip(t *testing.T) {
	c := Cell{Active: true, PieceType: PieceI, Orientation: 1, AnchorRow: 5, AnchorCol: 7}
	data, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	c2, err := UnmarshalCell(data)
	if err != nil {
		t.Fatal(err)
	}
	if c2 != c {
		t.Errorf("round trip mismatch: got %+v, want %+v", c2, c)
	}

	// The payload that vacates a cell.
	data, err = Cell{}.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{}" {
		t.Errorf("empty cell encodes as %q, want {}", data)
	}
	c2, err = UnmarshalCell(data)
	if err != nil {
		t.Fatal(err)
	}
	if c2 != (Cell{}) {
		t.Errorf("empty cell round trip: got %+v", c2)
	}
}

func TestPlayfieldApply(t *testing.T) {
	pf := NewPlayfield(config.StandardWidth)
	pf.Apply(5, 0, Cell{Occupied: true, PieceType: PieceI}, 42)
	if pf.CellLastSeq(5, 0) != 42 {
		t.Errorf("CellLastSeq(5,0) = %d, want 42", pf.CellLastSeq(5, 0))
	}
	if !pf.Rows[5].Cells[0].Occupied {
		t.Error("row 5 cell 0 should be occupied after Apply")
	}
	pf.Apply(5, 0, Cell{}, 42)
	if !pf.Rows[5].Cells[0].Occupied {
		t.Error("same-sequence apply should be a no-op")
	}
	pf.Apply(5, 0, Cell{}, 43)
	if pf.Rows[5].Cells[0].Occupied {
		t.Error("higher-sequence apply should overwrite")
	}
}

func TestRotateSRS(t *testing.T) {
	pf := NewPlayfield(config.StandardWidth)
	p := Piece{Type: PieceT, Orientation: 0, Row: 10, Col: 4}
	rotated, _, ok := RotateKick(p, TurnCW, pf)
	if !ok {
		t.Fatal("T piece should rotate CW in open field")
	}
	if rotated.Orientation != 1 {
		t.Errorf("expected orientation 1, got %d", rotated.Orientation)
	}

	p = Piece{Type: PieceO, Orientation: 0, Row: 10, Col: 4}
	_, _, ok = RotateKick(p, TurnCW, pf)
	if ok {
		t.Error("O piece should not rotate")
	}

	p = Piece{Type: PieceI, Orientation: 0, Row: 10, Col: 0}
	if _, _, ok = RotateKick(p, TurnCW, pf); !ok {
		t.Fatal("I piece against left wall should wall-kick")
	}
}
