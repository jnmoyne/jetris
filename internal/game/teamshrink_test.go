package game

import "testing"

func TestAdversarialRowCount(t *testing.T) {
	pf := NewPlayfieldWithHeight(20, 12)
	if got := pf.AdversarialRowCount(); got != 0 {
		t.Fatalf("empty board: AdversarialRowCount = %d, want 0", got)
	}

	for r := pf.Height - 2; r < pf.Height; r++ {
		for c := range pf.Rows[r].Cells {
			pf.Rows[r].Cells[c] = Cell{Occupied: true, Adversarial: true, PlayerIdx: 1}
		}
	}
	if got := pf.AdversarialRowCount(); got != 2 {
		t.Fatalf("AdversarialRowCount = %d, want 2", got)
	}

	// One garbage cell is enough, whatever fills the holes.
	pf.Rows[pf.Height-1].Cells[3] = Cell{}
	pf.Rows[pf.Height-1].Cells[4] = Cell{Occupied: true, PieceType: PieceT, PlayerIdx: 0}
	if got := pf.AdversarialRowCount(); got != 2 {
		t.Fatalf("AdversarialRowCount with holes = %d, want 2", got)
	}

	// A row without garbage ends the count.
	for c := range pf.Rows[pf.Height-3].Cells {
		pf.Rows[pf.Height-3].Cells[c] = Cell{Occupied: true, PieceType: PieceL}
	}
	if got := pf.AdversarialRowCount(); got != 2 {
		t.Fatalf("AdversarialRowCount with stack above = %d, want 2", got)
	}
}
