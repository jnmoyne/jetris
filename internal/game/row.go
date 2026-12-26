package game

import (
	"encoding/json"
	"slices"
)

// Cell is one cell of the board, and the wire payload of a cell message: its
// JSON names are frozen.
type Cell struct {
	Occupied    bool      `json:"o,omitempty"`
	PieceType   PieceType `json:"t,omitempty"`
	Active      bool      `json:"a,omitempty"` // part of a falling piece
	Orientation int       `json:"r,omitempty"`
	AnchorRow   int       `json:"ar,omitempty"`
	AnchorCol   int       `json:"ac,omitempty"`
	PlayerIdx   int       `json:"pi,omitempty"` // whose piece it is or was; for garbage, who sent it
	Adversarial bool      `json:"g,omitempty"`  // garbage
}

// locked reports whether the cell belongs to the stack.
func (c Cell) locked() bool { return c.Occupied && !c.Active }

// setActive makes the cell part of the falling piece p, leaving Occupied and
// Adversarial as they are.
func (c *Cell) setActive(p Piece, playerIdx int) {
	c.Active = true
	c.PieceType = p.Type
	c.Orientation = p.Orientation
	c.AnchorRow, c.AnchorCol = p.Row, p.Col
	c.PlayerIdx = playerIdx
}

// Marshal encodes the cell as JSON; an empty cell is "{}", the payload that
// vacates one.
func (c Cell) Marshal() ([]byte, error) {
	return json.Marshal(c)
}

// UnmarshalCell decodes a cell from JSON.
func UnmarshalCell(data []byte) (Cell, error) {
	var c Cell
	err := json.Unmarshal(data, &c)
	return c, err
}

// CellPos is a cell's position, row 0 at the top.
type CellPos struct {
	Row int
	Col int
}

// Row is one row of the board, in memory only: on the wire each cell is its
// own message.
type Row struct {
	Cells []Cell `json:"cells"`
}

// NewRow creates an empty row.
func NewRow(width int) Row {
	return Row{Cells: make([]Cell, width)}
}

// Clone returns a deep copy of the row.
func (r Row) Clone() Row {
	return Row{Cells: slices.Clone(r.Cells)}
}

// CloneRows returns deep copies of rows.
func CloneRows(rows []Row) []Row {
	out := make([]Row, len(rows))
	for i, r := range rows {
		out[i] = r.Clone()
	}
	return out
}

// IsFull reports whether the row can clear: every cell locked and at least
// one of them a player's. A solid garbage row is permanent; one raised with
// holes clears once they are filled.
func (r Row) IsFull() bool {
	player := false
	for _, c := range r.Cells {
		if !c.locked() {
			return false
		}
		player = player || !c.Adversarial
	}
	return player
}
