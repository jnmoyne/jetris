package main

import "encoding/json"

// obj is a lobby or meta record as raw field bytes: a read-modify-write keeps
// unknown fields and the 64-bit seed's exact digits (jetris-agent-guide.md §4).
type obj map[string]json.RawMessage

func toObj(b []byte) obj {
	o := obj{}
	_ = json.Unmarshal(b, &o)
	return o
}

// field is the zero value for a field that is absent or of another type.
func field[T any](o obj, k string) (v T) {
	_ = json.Unmarshal(o[k], &v)
	return v
}

func (o obj) has(k string) bool   { _, ok := o[k]; return ok }
func (o obj) str(k string) string { return field[string](o, k) }
func (o obj) u64(k string) uint64 { return field[uint64](o, k) }
func (o obj) int(k string) int    { return field[int](o, k) }
func (o obj) boolv(k string) bool { return field[bool](o, k) }
func (o obj) set(k string, v any) {
	b, _ := json.Marshal(v)
	o[k] = b
}
func (o obj) bytes() []byte {
	b, _ := json.Marshal(o)
	return b
}

type playerSummary struct {
	PlayerID string `json:"player_id"`
	Name     string `json:"name"`
	Ready    bool   `json:"ready"`
	Seat     int    `json:"seat"` // stable; zero in listings older than the field (normalizeSeats)
	Team     int    `json:"team"`
	TeamSlot int    `json:"team_slot"`
	Agent    bool   `json:"agent"`
}

// normalizeSeats keeps the recorded seats when they are unique, and falls back
// to roster positions for a listing older than the field.
func normalizeSeats(ps []playerSummary) []playerSummary {
	out := append([]playerSummary(nil), ps...)
	seen := map[int]bool{}
	for _, p := range out {
		if seen[p.Seat] {
			for i := range out {
				out[i].Seat = i
			}
			return out
		}
		seen[p.Seat] = true
	}
	return out
}

func (o obj) players() []playerSummary {
	return normalizeSeats(field[[]playerSummary](o, "players"))
}

// wireCell is one playfield cell. Zero-valued fields are dropped, so an empty
// cell marshals to "{}".
type wireCell struct {
	T  int  `json:"t,omitempty"` // piece type
	O  bool `json:"o,omitempty"`
	A  bool `json:"a,omitempty"`
	R  int  `json:"r,omitempty"`  // orientation
	Ar int  `json:"ar,omitempty"` // active anchor row
	Ac int  `json:"ac,omitempty"` // active anchor col
	Pi int  `json:"pi,omitempty"` // owning player index
	G  bool `json:"g,omitempty"`  // garbage
}

// anchor is the falling piece an active cell belongs to.
func (c wireCell) anchor() active { return active{c.T, c.R, c.Ar, c.Ac} }

func (c wireCell) bytes() []byte {
	b, _ := json.Marshal(c)
	return b
}

type pubAck struct {
	Seq   uint64 `json:"seq"`
	Error *struct {
		ErrCode     int    `json:"err_code"`
		Description string `json:"description"`
	} `json:"error"`
}

// isCASCode matches the server's wrong-last-sequence codes, plain and batch.
func isCASCode(code int) bool { return code == 10071 || code == 10164 }

// event is a player's game_over or line_clear. The totals are cumulative:
// receivers fold the difference.
type event struct {
	Kind       string `json:"kind"`
	PlayerID   string `json:"player_id"`
	PlayerIdx  int    `json:"player_idx"`
	Score      int    `json:"score"`
	Level      int    `json:"level"`
	PieceCount int    `json:"piece_count"` // the sender's pieces so far, the locking one included
	Team       int    `json:"team"`
	TotalScore int    `json:"total_score"`
	TotalLines int    `json:"total_lines"`

	// line_clear: the clear by the Guideline's names (guide §4.6), and the
	// cleared rows' pre-collapse indices.
	ClearedRows  []int `json:"cleared_rows,omitempty"`
	LinesCleared int   `json:"lines_cleared"`
	TSpin        int   `json:"t_spin"` // 0 none, 1 Mini, 2 T-spin, 3 a 180 spin
	BackToBack   bool  `json:"back_to_back"`
	Combo        int   `json:"combo"`
	Perfect      bool  `json:"perfect"`
}

// clear is the event's clear as clearInfo values it: a 180 spin scores as a
// full T-spin.
func (ev event) clear() clearInfo {
	c := clearInfo{lines: ev.LinesCleared, backToBack: ev.BackToBack, combo: ev.Combo, perfect: ev.Perfect}
	switch ev.TSpin {
	case 1:
		c.spin = spinMini
	case 2, 3:
		c.spin = spinFull
	}
	return c
}
