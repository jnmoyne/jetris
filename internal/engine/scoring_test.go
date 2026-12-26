package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

func TestAccountLockComboAndBackToBack(t *testing.T) {
	e := New(nil, "g", "p", "", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	stacked := []game.Row{{Cells: []game.Cell{{Occupied: true, PieceType: game.PieceJ}}}} // a board with something left on it
	empty := []game.Row{{Cells: []game.Cell{{}}}}

	steps := []struct {
		name   string
		lines  int
		award  lockAward
		after  []game.Row
		want   game.Clear
		points int
	}{
		{"a lock that clears nothing: its drop points only", 0, lockAward{dropPoints: 10}, stacked, game.Clear{}, 10},
		{"a single opens a combo run", 1, lockAward{}, stacked, game.Clear{Lines: 1}, 100},
		{"a jetris right after: combo 1, not b2b (a single came before)", 4, lockAward{dropPoints: 4}, stacked, game.Clear{Lines: 4, Combo: 1}, 854},
		{"another jetris: combo 2, back-to-back", 4, lockAward{}, stacked, game.Clear{Lines: 4, Combo: 2, BackToBack: true}, 1300},
		{"nothing cleared: the combo ends, the chain stays", 0, lockAward{}, stacked, game.Clear{}, 0},
		{"a t-spin with no lines scores and keeps the chain", 0, lockAward{spin: game.TSpinFull}, stacked, game.Clear{Spin: game.TSpinFull}, 400},
		{"a t-spin double: back-to-back after the jetris", 2, lockAward{spin: game.TSpinFull}, stacked, game.Clear{Lines: 2, Spin: game.TSpinFull, BackToBack: true}, 1800},
		{"a plain single breaks the chain (combo 1)", 1, lockAward{}, stacked, game.Clear{Lines: 1, Combo: 1}, 150},
		{"a mini t-spin single that empties the board: perfect, not b2b", 1, lockAward{spin: game.TSpinMini}, empty, game.Clear{Lines: 1, Spin: game.TSpinMini, Combo: 2, Perfect: true}, 1100},
		{"a jetris: back-to-back after the mini", 4, lockAward{}, stacked, game.Clear{Lines: 4, Combo: 3, BackToBack: true}, 1350},
	}
	for _, st := range steps {
		clear, points := e.accountLock(st.lines, st.award, st.after, 1)
		if clear != st.want {
			t.Errorf("%s: clear = %+v, want %+v", st.name, clear, st.want)
		}
		if points != st.points {
			t.Errorf("%s: points = %d, want %d", st.name, points, st.points)
		}
	}
	// The level multiplies the clear, not the drop.
	fresh := New(nil, "g", "q", "", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	if _, points := fresh.accountLock(1, lockAward{dropPoints: 7}, stacked, 5); points != 500+7 {
		t.Errorf("single at level 5 with 7 drop points = %d, want 507", points)
	}

}

// A T-Spin Double, then a quad: 1200 points and four rows of garbage, then Back-to-Back
// (800 × 1.5), a combo of one, and four rows plus two. Seed 0: a T, then an I.
func TestTSpinDoubleThenBackToBackQuad(t *testing.T) {
	gameID := "tspin-b2b"
	js, engines := setupCompetitiveGameWith(t, gameID, 2,
		func(m *config.GameMeta) { m.GuidelineGarbage = true; m.Seed = 0 }, nil)
	a, b := engines[0], engines[1]
	bottom := config.TotalRows - 1
	locked := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}

	// Bottom up: four rows open at column 5 for the I, the T-slot's nub row open at column 4, its bar
	// row at columns 3-5, and an overhang cell, the spin's third corner.
	for r := bottom - 3; r <= bottom; r++ {
		for c := 0; c < config.StandardWidth; c++ {
			if c != 5 {
				publishCompetitiveCell(t, js, gameID, "p1", r, c, locked)
			}
		}
	}
	for c := 0; c < config.StandardWidth; c++ {
		if c != 4 {
			publishCompetitiveCell(t, js, gameID, "p1", bottom-4, c, locked)
		}
		if c < 3 || c > 5 {
			publishCompetitiveCell(t, js, gameID, "p1", bottom-5, c, locked)
		}
	}
	publishCompetitiveCell(t, js, gameID, "p1", bottom-6, 3, locked)
	waitUntil(t, 3*time.Second, func() bool {
		pf := a.Playfield()
		return pf.Rows[bottom-6].Cells[3].Occupied && pf.Rows[bottom].Cells[0].Occupied && pf.Rows[bottom-5].Cells[0].Occupied
	}, "the stack to apply on a's replica")

	spawned := *a.Playfield().ActivePieceForPlayer(0)
	if spawned.Type != game.PieceT {
		t.Fatalf("seed 0 should deal a T first, got %v", spawned.Type)
	}
	a.RotateCW()
	waitUntil(t, 3*time.Second, func() bool {
		p := a.Playfield().ActivePieceForPlayer(0)
		return p != nil && p.Orientation == 1
	}, "the T to turn vertical")
	// It rests with its anchor on the overhang's row.
	restRow := bottom - 6
	fallen := restRow - spawned.Row
	for i := 0; i < fallen; i++ {
		a.MoveDown()
	}
	waitUntil(t, 3*time.Second, func() bool {
		p := a.Playfield().ActivePieceForPlayer(0)
		return p != nil && p.Row == restRow
	}, "the T to soft-drop into the slot")
	a.RotateCW()
	waitUntil(t, 3*time.Second, func() bool {
		p := a.Playfield().ActivePieceForPlayer(0)
		return p != nil && p.Orientation == 2 && p.Row == restRow
	}, "the T to turn into the slot")

	// One point per soft-dropped row, less those a gravity tick took (allow two).
	tsd := game.Clear{Lines: 2, Spin: game.TSpinFull}.Points(1)
	waitUntil(t, 3*time.Second, func() bool { return a.Score() >= tsd }, "the T-spin double to score")
	if got := a.Score(); got < tsd+fallen-2 || got > tsd+fallen {
		t.Fatalf("score after the T-spin double = %d, want %d plus %d soft-drop points (less a gravity tick or two)", got, tsd, fallen)
	}
	if lines := a.OwnLines(); lines != 2 {
		t.Fatalf("own lines = %d, want 2", lines)
	}
	waitUntil(t, 5*time.Second, func() bool { return b.Playfield().AdversarialRowCount() == 4 }, "b's board to gain the T-spin double's four rows")
	afterTSD := a.Score()

	// The I drops down column 5.
	waitUntil(t, 3*time.Second, func() bool {
		p := a.Playfield().ActivePieceForPlayer(0)
		return p != nil && p.Type == game.PieceI
	}, "the I to spawn")
	a.RotateCW()
	waitUntil(t, 3*time.Second, func() bool {
		p := a.Playfield().ActivePieceForPlayer(0)
		return p != nil && p.Orientation == 1
	}, "the I to turn vertical")
	vertical := *a.Playfield().ActivePieceForPlayer(0)
	fell := game.HardDropDestination(vertical, a.Playfield()).Row - vertical.Row
	a.HardDrop()
	jetris := game.Clear{Lines: 4, BackToBack: true, Combo: 1}.Points(1) // 1250
	waitUntil(t, 3*time.Second, func() bool { return a.Score() >= afterTSD+jetris }, "the back-to-back jetris to score")
	if got, want := a.Score()-afterTSD, jetris+game.DropPoints(0, fell); got < want-4 || got > want {
		t.Fatalf("the jetris scored %d, want %d (1200 back-to-back + 50 combo + 2 a cell dropped, less a gravity tick or two)", got, want)
	}
	if lines := a.OwnLines(); lines != 6 {
		t.Fatalf("own lines = %d, want 6", lines)
	}
	// Six lines: still level 1.
	if a.Level() != 1 || a.AchievedLevel() != 1 {
		t.Fatalf("level = %d/%d, want 1 after 6 lines", a.Level(), a.AchievedLevel())
	}

	waitUntil(t, 5*time.Second, func() bool { return b.Playfield().AdversarialRowCount() == 10 }, "b's board to gain the jetris' four rows and the back-to-back bonus of two")
	time.Sleep(300 * time.Millisecond)
	if got := b.Playfield().AdversarialRowCount(); got != 10 {
		t.Fatalf("b has %d adversarial rows, want exactly 10 (4 + 4 + 2)", got)
	}
	reg, _ := fetchGarbageRegister(t, js, gameID, config.CompetitiveGarbageSubject(gameID, "p2"))
	if reg.Total != 10 {
		t.Fatalf("b's garbage register = %+v, want total 10", reg)
	}
}

// A lock that only scores is announced like a clear, with lines_cleared 0, so the crew's score
// converges.
func TestScoreOnlyLockReachesTeammate(t *testing.T) {
	gameID := "coop-score-only"
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 2, Seed: 5})
	a := start(t, New(js, gameID, "p0", "", config.ModeCooperative, ModePlayer, 0, 0, 0))
	b := start(t, New(js, gameID, "p1", "", config.ModeCooperative, ModePlayer, 1, 0, 0))
	waitUntil(t, 3*time.Second, func() bool {
		return a.Playfield().ActivePieceForPlayer(0) != nil && b.Playfield().ActivePieceForPlayer(1) != nil
	}, "both first pieces to spawn")

	p := *a.Playfield().ActivePieceForPlayer(0)
	fell := game.HardDropDestination(p, a.Playfield()).Row - p.Row
	a.HardDrop()
	want := game.DropPoints(0, fell)
	waitUntil(t, 3*time.Second, func() bool { return a.Score() > 0 }, "a's drop to score")
	if got := a.Score(); got < want-2 || got > want {
		t.Fatalf("a's score = %d, want %d (two points a cell, less a gravity tick)", got, want)
	}
	if a.OwnLines() != 0 {
		t.Fatalf("a cleared %d lines, want none", a.OwnLines())
	}
	waitUntil(t, 3*time.Second, func() bool { return b.Score() == a.Score() }, "b to fold a's drop points off the score-only line_clear event")
	if b.Level() != 1 || a.Level() != 1 {
		t.Fatalf("levels = %d/%d, want 1/1: no line was cleared", a.Level(), b.Level())
	}
}
