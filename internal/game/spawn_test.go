package game

import "testing"

// A piece shows once it falls past the headroom: all types must do so on the
// same gravity step.
func TestSpawnLowestCellRowConsistent(t *testing.T) {
	want := -1
	for pt := PieceI; pt <= PieceL; pt++ {
		p := SpawnPiece(pt, 10)
		lowest := -1
		for _, c := range p.Cells() {
			if c[0] > lowest {
				lowest = c[0]
			}
		}
		if want == -1 {
			want = lowest
		} else if lowest != want {
			t.Errorf("piece %d spawns with lowest cell at row %d, want %d (all pieces must align)", pt, lowest, want)
		}
	}
}
