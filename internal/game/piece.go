package game

// PieceType identifies one of the seven pieces.
type PieceType int

const (
	PieceI PieceType = iota
	PieceO
	PieceT
	PieceS
	PieceZ
	PieceJ
	PieceL
)

// String returns the piece's letter.
func (p PieceType) String() string {
	if p < PieceI || p > PieceL {
		return "?"
	}
	return "IOTSZJL"[p : p+1]
}

// Piece is a tetromino somewhere on the board. Row and Col are its anchor, the
// top-left corner of its bounding box; row 0 is the top of the headroom.
type Piece struct {
	Type        PieceType
	Orientation int // clockwise quarter turns from the spawn orientation
	Row         int
	Col         int
}

// cellOffsets is [type][orientation] -> (row, col) offsets from the anchor, in
// row-major order (ProjectShrinkCascade relies on it).
var cellOffsets = [7][4][][2]int{
	// PieceI
	{
		{{1, 0}, {1, 1}, {1, 2}, {1, 3}},
		{{0, 2}, {1, 2}, {2, 2}, {3, 2}},
		{{2, 0}, {2, 1}, {2, 2}, {2, 3}},
		{{0, 1}, {1, 1}, {2, 1}, {3, 1}},
	},
	// PieceO
	{
		{{0, 0}, {0, 1}, {1, 0}, {1, 1}},
		{{0, 0}, {0, 1}, {1, 0}, {1, 1}},
		{{0, 0}, {0, 1}, {1, 0}, {1, 1}},
		{{0, 0}, {0, 1}, {1, 0}, {1, 1}},
	},
	// PieceT
	{
		{{0, 1}, {1, 0}, {1, 1}, {1, 2}},
		{{0, 1}, {1, 1}, {1, 2}, {2, 1}},
		{{1, 0}, {1, 1}, {1, 2}, {2, 1}},
		{{0, 1}, {1, 0}, {1, 1}, {2, 1}},
	},
	// PieceS
	{
		{{0, 1}, {0, 2}, {1, 0}, {1, 1}},
		{{0, 1}, {1, 1}, {1, 2}, {2, 2}},
		{{1, 1}, {1, 2}, {2, 0}, {2, 1}},
		{{0, 0}, {1, 0}, {1, 1}, {2, 1}},
	},
	// PieceZ
	{
		{{0, 0}, {0, 1}, {1, 1}, {1, 2}},
		{{0, 2}, {1, 1}, {1, 2}, {2, 1}},
		{{1, 0}, {1, 1}, {2, 1}, {2, 2}},
		{{0, 1}, {1, 0}, {1, 1}, {2, 0}},
	},
	// PieceJ
	{
		{{0, 0}, {1, 0}, {1, 1}, {1, 2}},
		{{0, 1}, {0, 2}, {1, 1}, {2, 1}},
		{{1, 0}, {1, 1}, {1, 2}, {2, 2}},
		{{0, 1}, {1, 1}, {2, 0}, {2, 1}},
	},
	// PieceL
	{
		{{0, 2}, {1, 0}, {1, 1}, {1, 2}},
		{{0, 1}, {1, 1}, {2, 1}, {2, 2}},
		{{1, 0}, {1, 1}, {1, 2}, {2, 0}},
		{{0, 0}, {0, 1}, {1, 1}, {2, 1}},
	},
}

// Cells returns the (row, col) of each of the piece's cells, in row-major
// order.
func (p Piece) Cells() [][2]int {
	offsets := cellOffsets[p.Type][p.Orientation%4]
	cells := make([][2]int, len(offsets))
	for i, off := range offsets {
		cells[i] = [2]int{p.Row + off[0], p.Col + off[1]}
	}
	return cells
}

// SpawnPiece creates a piece in the middle of the top of the visible area. One
// anchor row fits all: every spawn orientation has its lowest cell in offset
// row 1, so all types become visible on the same gravity step.
func SpawnPiece(pt PieceType, width int) Piece {
	return Piece{Type: pt, Row: 2, Col: max((width-4)/2, 0)}
}
