package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// A shared board's transform against a teammate's piece that spawned and locked since its
// snapshot: the batch meets the footing the lock rewrote, or a cell of its landing, is rejected
// whole, and is projected again with the piece in it.

// startOneTeamEngine starts a 2v2 teams game with only p0's engine: the tests play seat 1 by hand.
func startOneTeamEngine(t *testing.T, gameID string) (jetstream.JetStream, *Engine) {
	t.Helper()
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeTeams, PlayerCount: 4, TeamSize: 2, Seed: 42})
	e := start(t, New(js, gameID, "p0", "", config.ModeTeams, ModePlayer, 0, 0, 0))
	waitUntil(t, 5*time.Second, func() bool { return e.Playfield().ActivePieceForPlayer(0) != nil }, "p0's first piece")
	return js, e
}

// teammateSpawnAndLock plays seat 1 as an engine would: an O spawns in the headroom, then locks on
// the stack whose top is row rest in one CAS batch, its footing rewritten as it is.
func teammateSpawnAndLock(t *testing.T, js jetstream.JetStream, gameID string, subject func(r, c int) string, width, rest int) {
	t.Helper()
	ctx := context.Background()
	spawn := game.Piece{Type: game.PieceO, Row: 1, Col: width - 3}
	top := 1 << 30
	for _, c := range spawn.Cells() {
		top = min(top, c[0])
		cell := game.Cell{Active: true, PieceType: spawn.Type, AnchorRow: spawn.Row, AnchorCol: spawn.Col, PlayerIdx: 1}
		data, _ := cell.Marshal()
		if _, err := js.Publish(ctx, subject(c[0], c[1]), data); err != nil {
			t.Error(err)
		}
	}
	want := map[game.CellPos]game.Cell{}
	for _, c := range spawn.Cells() {
		want[game.CellPos{Row: c[0], Col: c[1]}] = game.Cell{}
		want[game.CellPos{Row: rest - 2 + (c[0] - top), Col: c[1]}] = game.Cell{Occupied: true, PieceType: game.PieceO, PlayerIdx: 1}
	}
	foot := game.CellPos{Row: rest, Col: spawn.Cells()[0][1]}
	subjects := []string{subject(foot.Row, foot.Col)}
	for k := range want {
		subjects = append(subjects, subject(k.Row, k.Col))
	}
	msgs, err := natspkg.FetchPlayfieldState(ctx, js, gameID, subjects)
	if err != nil {
		t.Error(err)
		return
	}
	seq := map[string]uint64{}
	var footPayload []byte
	for _, m := range msgs {
		seq[m.Subject] = m.Seq
		if m.Row == foot.Row && m.Col == foot.Col {
			footPayload = m.Payload
		}
	}
	if footPayload == nil {
		t.Errorf("the teammate's landing has no footing at (%d,%d)", foot.Row, foot.Col)
		return
	}
	var batch []natspkg.CellUpdate
	for k, c := range want {
		data, _ := c.Marshal()
		batch = append(batch, natspkg.CellUpdate{Subject: subject(k.Row, k.Col), Payload: data, ExpectLastSeq: seq[subject(k.Row, k.Col)]})
	}
	batch = append(batch, natspkg.CellUpdate{Subject: subject(foot.Row, foot.Col), Payload: footPayload, ExpectLastSeq: seq[subject(foot.Row, foot.Col)]})
	if _, err := natspkg.PublishMoveAtomically(ctx, js, batch); err != nil {
		t.Errorf("the teammate's lock: %v", err)
	}
}

// fillBottomButLanding fills the bottom row but for p0's landing, so its hard drop completes it.
func fillBottomButLanding(t *testing.T, e *Engine, publishRow func(row int, cells []game.Cell)) {
	t.Helper()
	pf := e.Playfield()
	bottom := pf.Height - 1
	dest := game.HardDropDestination(*pf.ActivePieceForPlayer(0), pf)
	gap := map[int]bool{}
	for _, c := range dest.Cells() {
		if c[0] == bottom {
			gap[c[1]] = true
		}
	}
	cells := make([]game.Cell, pf.Width)
	for c := range cells {
		if !gap[c] {
			cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}
		}
	}
	publishRow(bottom, cells)
	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, c := range e.Playfield().Rows[bottom].Cells {
			if c.Occupied {
				n++
			}
		}
		return n == pf.Width-len(gap)
	}, "the bottom row to apply")
}

// bottomRowsOnStream reads the bottom rows off the stream, and draws them: 1 a settled cell of
// seat 1's, # another settled cell, a an active one.
func bottomRowsOnStream(t *testing.T, js jetstream.JetStream, gameID string, subject func(r, c int) string, width, height, rows int) (string, map[game.CellPos]game.Cell) {
	t.Helper()
	var subjects []string
	for r := height - rows; r < height; r++ {
		for c := 0; c < width; c++ {
			subjects = append(subjects, subject(r, c))
		}
	}
	msgs, err := natspkg.FetchPlayfieldState(context.Background(), js, gameID, subjects)
	if err != nil {
		t.Fatal(err)
	}
	cells := map[game.CellPos]game.Cell{}
	for _, m := range msgs {
		c, _ := game.UnmarshalCell(m.Payload)
		cells[game.CellPos{Row: m.Row, Col: m.Col}] = c
	}
	var b strings.Builder
	for r := height - rows; r < height; r++ {
		b.WriteString("  |")
		for c := 0; c < width; c++ {
			cc := cells[game.CellPos{Row: r, Col: c}]
			switch {
			case cc.Active:
				b.WriteByte('a')
			case cc.Occupied && cc.PlayerIdx == 1 && !cc.Adversarial:
				b.WriteByte('1')
			case cc.Occupied:
				b.WriteByte('#')
			default:
				b.WriteByte('.')
			}
		}
		b.WriteString("|\n")
	}
	return b.String(), cells
}

// assertTeammatePieceStands checks that seat 1's locked piece is on the stream whole, every cell
// over the floor or a settled one.
func assertTeammatePieceStands(t *testing.T, js jetstream.JetStream, gameID string, subject func(r, c int) string, e *Engine) {
	t.Helper()
	pf := e.Playfield()
	bottom := pf.Height - 1
	time.Sleep(700 * time.Millisecond) // a transform that should not have committed has, by now
	drawing, cells := bottomRowsOnStream(t, js, gameID, subject, pf.Width, pf.Height, 6)
	n := 0
	for k, c := range cells {
		if !c.Occupied || c.Active || c.Adversarial || c.PlayerIdx != 1 {
			continue
		}
		n++
		under := game.CellPos{Row: k.Row + 1, Col: k.Col}
		if under.Row <= bottom && !cells[under].Occupied {
			t.Errorf("the teammate's locked cell (%d,%d) has nothing under it: the piece hangs in the air", k.Row, k.Col)
		}
	}
	if n != 4 {
		t.Errorf("the teammate's piece has %d locked cells on the stream, want 4", n)
	}
	if t.Failed() {
		t.Logf("the stream's bottom rows (1: the teammate's piece):\n%s", drawing)
	}
}

// A collapse projected before the piece locked on the row being cleared would leave it in the air:
// the lock's footing turns it away.
func TestTeamCollapseOlderThanALock(t *testing.T) {
	const gameID = "team-collapse-older-than-lock"
	js, e := startOneTeamEngine(t, gameID)
	subject := func(r, c int) string { return config.TeamCellSubject(gameID, 0, r, c) }
	fillBottomButLanding(t, e, func(row int, cells []game.Cell) { publishTeamRowCells(t, js, gameID, 0, row, cells) })
	pf := e.Playfield()

	var once sync.Once
	projections := 0
	e.testHookBeforeGatedCommit = func(op string) {
		if op != txnOpClear {
			return
		}
		projections++
		once.Do(func() { teammateSpawnAndLock(t, js, gameID, subject, pf.Width, pf.Height-1) })
	}
	e.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return scoredClear(e, 1) }, "p0's clear to score")
	if projections < 2 {
		t.Errorf("the collapse committed off the snapshot the teammate's lock was not in (%d projection)", projections)
	}
	assertTeammatePieceStands(t, js, gameID, subject, e)
}

// The same on a crew's board (publishCoopTransform).
func TestCoopCollapseOlderThanALock(t *testing.T) {
	const gameID = "coop-collapse-older-than-lock"
	js, es := startCrewGame(t, gameID, 2, 1, 4)
	e := es[0]
	subject := func(r, c int) string { return config.CoopCellSubject(gameID, r, c) }
	fillBottomButLanding(t, e, func(row int, cells []game.Cell) { publishCoopRowCells(t, js, gameID, row, cells) })
	pf := e.Playfield()

	var once sync.Once
	e.testHookBeforeCoopClearPublish = func() {
		once.Do(func() { teammateSpawnAndLock(t, js, gameID, subject, pf.Width, pf.Height-1) })
	}
	e.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return scoredClear(e, 1) }, "p0's clear to score")
	assertTeammatePieceStands(t, js, gameID, subject, e)
}

// A raise from before the lock would write the stack through the piece: it meets the lock's
// sequences in the landing, and the piece rises whole.
func TestTeamRaiseOlderThanALock(t *testing.T) {
	const gameID = "team-raise-older-than-lock"
	js, e := startOneTeamEngine(t, gameID)
	subject := func(r, c int) string { return config.TeamCellSubject(gameID, 0, r, c) }
	pf := e.Playfield()
	bottom := pf.Height - 1
	// A low stack under the teammate's landing, clear of p0's.
	cells := make([]game.Cell, pf.Width)
	for c := pf.Width - 5; c < pf.Width; c++ {
		cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}
	}
	publishTeamRowCells(t, js, gameID, 0, bottom, cells)
	waitUntil(t, 3*time.Second, func() bool { return e.Playfield().Rows[bottom].Cells[pf.Width-1].Occupied }, "the stack to apply")

	var once sync.Once
	projections := 0
	e.testHookBeforeGatedCommit = func(op string) {
		if op != txnOpShrink {
			return
		}
		projections++
		once.Do(func() { teammateSpawnAndLock(t, js, gameID, subject, pf.Width, bottom) })
	}
	payload, _ := json.Marshal(GarbageRegister{Total: 1, By: 2})
	if _, err := js.Publish(context.Background(), config.TeamGarbageSubject(gameID, 0), payload); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool { return e.Playfield().AdversarialRowCount() == 1 }, "the raise to apply")
	if projections < 2 {
		t.Errorf("the raise committed off the snapshot the teammate's lock was not in (%d projection)", projections)
	}
	assertTeammatePieceStands(t, js, gameID, subject, e)
}

// On a private board only the gate; on a shared one every cell's snapshot sequence, but for an
// interior cell that carries the expectation of a piece left alone.
func TestGatedItemsExpectations(t *testing.T) {
	snap := game.NewPlayfieldWithHeight(10, config.TotalRows)
	bottom := snap.Height - 1
	settled := game.Cell{Occupied: true, PieceType: game.PieceL}
	snap.Apply(bottom, 0, settled, 11)   // interior: settled over it
	snap.Apply(bottom-1, 0, settled, 12) // surface: may be a lock's footing
	snap.Apply(bottom, 5, game.Cell{Active: true, PieceType: game.PieceO, AnchorRow: bottom - 1, AnchorCol: 5, PlayerIdx: 1}, 13)
	diff := map[game.CellPos]game.Cell{
		{Row: bottom, Col: 0}:     {},
		{Row: bottom - 1, Col: 0}: {},
		{Row: bottom - 2, Col: 0}: settled, // empty in the snapshot: may be a lock's landing
	}
	expect := func(e *Engine) map[game.CellPos]natspkg.CellUpdate {
		t.Helper()
		items := e.buildGatedItems(snap, diff, TxnRegister{}, 7)
		if !items[0].isTxn || items[0].u.ExpectLastSeq != 7 {
			t.Fatalf("the batch does not open with the gate at 7: %+v", items[0])
		}
		out := map[game.CellPos]natspkg.CellUpdate{}
		for _, it := range items[1:] {
			out[it.pos] = it.u
		}
		return out
	}

	own := expect(New(nil, "g", "p0", "", config.ModeCompetitive, ModePlayer, 0, 0, 0))
	for pos, u := range own {
		if u.Expect != natspkg.ExpectNone {
			t.Errorf("own board: cell %v carries an expectation", pos)
		}
	}

	team := New(nil, "g", "p0", "", config.ModeTeams, ModePlayer, 0, 0, 0)
	shared := expect(team)
	for pos, seq := range map[game.CellPos]uint64{{Row: bottom - 1, Col: 0}: 12, {Row: bottom - 2, Col: 0}: 0} {
		if u := shared[pos]; u.Expect != natspkg.ExpectOwnSubject || u.ExpectLastSeq != seq {
			t.Errorf("shared board: cell %v expects %v/%d, want its own subject at %d", pos, u.Expect, u.ExpectLastSeq, seq)
		}
	}
	if u := shared[game.CellPos{Row: bottom, Col: 0}]; u.Expect != natspkg.ExpectForSubject || u.ExpectSubject != team.cellSubject(bottom, 5) || u.ExpectLastSeq != 13 {
		t.Errorf("shared board: the interior cell's message does not carry the held piece's expectation: %+v", u)
	}
}

// An oversized batch gives up the interior expectations first, then the stack's, never the
// teammates' guards; the tail carries none.
func TestSplitGatedItemsKeepsTheGuardsThatMatter(t *testing.T) {
	items := []gatedUpdate{{isTxn: true}}
	add := func(n, rank int) {
		for i := 0; i < n; i++ {
			items = append(items, gatedUpdate{rank: rank, u: natspkg.CellUpdate{ExpectLastSeq: 9}})
		}
	}
	add(300, gatedInterior)
	add(5, gatedKeep)
	add(800, gatedStack)
	add(300, gatedInterior)
	head, tail := splitGatedItems(items)
	if len(head) != gatedBatchLimit || len(tail) != len(items)-gatedBatchLimit {
		t.Fatalf("head %d, tail %d of %d", len(head), len(tail), len(items))
	}
	kept := map[int]int{}
	for _, it := range head[1:] {
		kept[it.rank]++
		if it.u.Expect != natspkg.ExpectOwnSubject || it.u.ExpectLastSeq != 9 {
			t.Fatalf("a head message lost its expectation: %+v", it.u)
		}
	}
	if !head[0].isTxn || kept[gatedKeep] != 5 || kept[gatedStack] != 800 || kept[gatedInterior] != gatedBatchLimit-806 {
		t.Errorf("head keeps %v, want the gate, 5 guards, 800 stack cells and the rest interior", kept)
	}
	for _, it := range tail {
		if it.rank != gatedInterior || it.u.Expect != natspkg.ExpectNone || it.u.ExpectLastSeq != 0 {
			t.Fatalf("tail message %+v: want an interior cell with no expectation", it)
		}
	}

	// A private board: the gate, and plain cells either side.
	items = []gatedUpdate{{isTxn: true}}
	for i := 0; i < 1500; i++ {
		items = append(items, gatedUpdate{u: natspkg.CellUpdate{Expect: natspkg.ExpectNone}})
	}
	head, tail = splitGatedItems(items)
	if len(head) != gatedBatchLimit || len(tail) != 501 || !head[0].isTxn {
		t.Errorf("own board: head %d, tail %d", len(head), len(tail))
	}
}
