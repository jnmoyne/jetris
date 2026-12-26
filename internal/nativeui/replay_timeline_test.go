package nativeui

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
)

// replayFeed builds a timeline as the loader does, from messages in stream order
// with the times they were recorded at.
type replayFeed struct {
	b  *replayBuilder
	t0 time.Time
}

func newReplayFeed(rec config.ArchiveRecord, t0 time.Time) *replayFeed {
	return &replayFeed{b: newReplayBuilder(rec, rec.BoardHeight()), t0: t0}
}

func (f *replayFeed) at(off time.Duration, subject string, v any) {
	f.batch(off, subject, v, "")
}

// batch is at for a message of an atomic batch.
func (f *replayFeed) batch(off time.Duration, subject string, v any, id string) {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	f.b.add(subject, data, f.t0.Add(off), id)
}

func lockedCell() game.Cell { return game.Cell{Occupied: true, PieceType: game.PieceL} }

// The timeline starts at the countdown, not in the lobby wait before it.
func TestReplayTimelineBuild(t *testing.T) {
	const id = "g1"
	rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCompetitive, PlayerCount: 2,
		Players: []config.PlayerResult{{PlayerID: "alice"}, {PlayerID: "bob"}}}
	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFeed(rec, t0)

	// Four minutes in the lobby, then the countdown, the start, and two cells.
	f.at(-4*time.Minute, replayMetaSubject(id), config.GameMeta{GameID: id, Status: config.GameStatusCreated})
	f.at(-3*time.Minute, config.ReplayCopySubject(id, config.RosterSubject(id, "alice")), map[string]string{"player_id": "alice"})
	f.at(-time.Minute, replayMetaSubject(id), config.GameMeta{GameID: id, Status: config.GameStatusStarting})
	for i, n := range []int{3, 2, 1, 0} {
		f.at(time.Duration(i)*time.Second, replayCountdownSubject(id), map[string]int{"seconds": n})
	}
	f.at(4700*time.Millisecond, replayMetaSubject(id), config.GameMeta{GameID: id, Status: config.GameStatusInProgress})
	f.at(5*time.Second, config.ReplayCopySubject(id, config.CompetitiveCellSubject(id, "alice", 6, 2)), lockedCell())
	f.at(6*time.Second, config.ReplayCopySubject(id, config.CompetitiveCellSubject(id, "bob", 7, 3)), lockedCell())
	// A garbage register is not a cell.
	f.at(7*time.Second, config.ReplayCopySubject(id, config.CompetitiveGarbageSubject(id, "alice")), map[string]int{"rows": 2})
	tl := f.b.finish()

	if len(tl.counts) != 4 || tl.counts[0].off != 0 || tl.counts[0].n != 3 {
		t.Fatalf("counts = %+v, want 3-2-1-GO from zero", tl.counts)
	}
	if got, want := tl.counts[3].off, 3*time.Second; got != want {
		t.Errorf("GO! at %v, want %v", got, want)
	}
	if got, want := tl.startOff, 4700*time.Millisecond; got != want {
		t.Errorf("startOff = %v, want %v", got, want)
	}
	if len(tl.cells) != 2 {
		t.Fatalf("cells = %d, want the two playfield writes (the roster, metas and garbage are not cells)", len(tl.cells))
	}
	if got, want := tl.cells[0].off, 5*time.Second; got != want {
		t.Errorf("first cell at %v, want %v", got, want)
	}
	if tl.cells[0].board != 0 || tl.cells[1].board != 1 {
		t.Errorf("cells landed on boards %d and %d, want alice's then bob's", tl.cells[0].board, tl.cells[1].board)
	}
	if got, want := tl.dur, 6*time.Second; got != want {
		t.Errorf("duration = %v, want %v (the last cell)", got, want)
	}

	for _, tc := range []struct {
		head time.Duration
		n    int
		ok   bool
	}{
		{-time.Second, -1, false},
		{0, 3, true},
		{1500 * time.Millisecond, 2, true},
		{3 * time.Second, 0, true},
		{4500 * time.Millisecond, 0, true},
		{tl.startOff, -1, false},
		{5 * time.Second, -1, false},
	} {
		n, ok := tl.countdownAt(tc.head)
		if n != tc.n || ok != tc.ok {
			t.Errorf("countdownAt(%v) = (%d, %v), want (%d, %v)", tc.head, n, ok, tc.n, tc.ok)
		}
	}
}

// Without an in_progress meta, as in an old copy, the first cell starts the game.
func TestReplayTimelineStartsAtFirstCell(t *testing.T) {
	const id = "g2"
	rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCooperative, PlayerCount: 2}
	f := newReplayFeed(rec, time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	f.at(0, replayCountdownSubject(id), map[string]int{"seconds": 1})
	f.at(time.Second, replayCountdownSubject(id), map[string]int{"seconds": 0})
	f.at(2*time.Second, config.ReplayCopySubject(id, config.CoopCellSubject(id, 8, 1)), lockedCell())
	tl := f.b.finish()
	if got, want := tl.startOff, 2*time.Second; got != want {
		t.Fatalf("startOff = %v, want the first cell at %v", got, want)
	}
	if _, ok := tl.countdownAt(2 * time.Second); ok {
		t.Error("the countdown outlived the first cell of the game")
	}
}

func TestReplaySeek(t *testing.T) {
	const id = "g3"
	rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCooperative, PlayerCount: 2}
	f := newReplayFeed(rec, time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	f.at(0, replayCountdownSubject(id), map[string]int{"seconds": 0})
	cellSubj := func(r, c int) string { return config.ReplayCopySubject(id, config.CoopCellSubject(id, r, c)) }
	f.at(time.Second, cellSubj(10, 4), lockedCell())
	f.at(2*time.Second, cellSubj(11, 5), lockedCell())
	f.at(3*time.Second, cellSubj(10, 4), game.Cell{})

	rv := newReplayView(rec)
	rv.tl = f.b.finish()
	occupied := func(r, c int) bool { return rv.boards[0].rows[r].Cells[c].Occupied }

	for _, tc := range []struct {
		head       time.Duration
		a, b       bool
		wantCursor int
	}{
		{0, false, false, 0},
		{1500 * time.Millisecond, true, false, 1},
		{2500 * time.Millisecond, true, true, 2},
		{4 * time.Second, false, true, 3},         // forwards over the vacate
		{1500 * time.Millisecond, true, false, 1}, // backwards
		{0, false, false, 0},
		{time.Hour, false, true, 3}, // past the end
	} {
		rv.seek(tc.head)
		if occupied(10, 4) != tc.a || occupied(11, 5) != tc.b || rv.cursor != tc.wantCursor {
			t.Errorf("seek(%v): cells (%v,%v) cursor %d, want (%v,%v) cursor %d",
				tc.head, occupied(10, 4), occupied(11, 5), rv.cursor, tc.a, tc.b, tc.wantCursor)
		}
	}
}

// The playhead never shows a part of an atomic batch, whose messages were recorded
// a little apart: told by its id or, in a copy without ids, by their pace.
func TestReplaySeekPaintsABatchWhole(t *testing.T) {
	for _, ids := range []bool{true, false} {
		const id = "g3"
		rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCooperative, PlayerCount: 2}
		f := newReplayFeed(rec, time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
		f.at(0, replayCountdownSubject(id), map[string]int{"seconds": 0})
		cellSubj := func(r, c int) string { return config.ReplayCopySubject(id, config.CoopCellSubject(id, r, c)) }
		batchID := func(name string) string {
			if ids {
				return name
			}
			return ""
		}
		// A lock of three cells, and a millisecond later the clear: a cell
		// written below, the row vacated.
		const step = 100 * time.Microsecond
		for c := 0; c < 3; c++ {
			f.batch(time.Second+time.Duration(c)*step, cellSubj(10, c), lockedCell(), batchID("lock"))
		}
		clear := time.Second + time.Millisecond
		f.batch(clear, cellSubj(11, 0), lockedCell(), batchID("clear"))
		for c := 0; c < 3; c++ {
			f.batch(clear+time.Duration(c+1)*step, cellSubj(10, c), game.Cell{}, batchID("clear"))
		}

		rv := newReplayView(rec)
		rv.tl = f.b.finish()
		picture := func() string {
			var s []byte
			for _, at := range [][2]int{{10, 0}, {10, 1}, {10, 2}, {11, 0}} {
				if rv.boards[0].rows[at[0]].Cells[at[1]].Occupied {
					s = append(s, '#')
				} else {
					s = append(s, '.')
				}
			}
			return string(s)
		}
		const before, locked, cleared = "....", "###.", "...#"
		for head := time.Second - time.Millisecond; head <= clear+time.Millisecond; head += 50 * time.Microsecond {
			rv.seek(head)
			want := before
			if head >= time.Second {
				want = locked
			}
			if head >= clear {
				want = cleared
			}
			if got := picture(); got != want {
				t.Fatalf("batch ids %v: seek(%v) paints %q, want %q", ids, head, got, want)
			}
		}
		for i := 1; i < len(rv.tl.cells); i++ {
			if rv.tl.cells[i].off < rv.tl.cells[i-1].off {
				t.Fatalf("batch ids %v: the cells are no longer sorted by time at %d", ids, i)
			}
		}
	}
}

// A line_clear event marks when, how many lines, and whose color.
func TestReplayClearMarksFromEvents(t *testing.T) {
	const id = "g4"
	rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCooperative, PlayerCount: 2}
	f := newReplayFeed(rec, time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	f.at(0, replayCountdownSubject(id), map[string]int{"seconds": 0})
	ev := func(pid string, idx, lines int) any {
		return engine.GameEvent{Kind: engine.EventLineClear, PlayerID: pid, PlayerIdx: idx, LinesCleared: lines}
	}
	subj := func(pid string) string {
		return config.ReplayCopySubject(id, config.EventKindSubject(id, string(engine.EventLineClear), pid))
	}
	f.at(10*time.Second, subj("alice"), ev("alice", 0, 2))
	f.at(20*time.Second, subj("bob"), ev("bob", 1, 4))
	// Not a clear.
	f.at(30*time.Second, config.ReplayCopySubject(id, config.EventKindSubject(id, string(engine.EventGameOver), "bob")),
		engine.GameEvent{Kind: engine.EventGameOver, PlayerID: "bob"})
	tl := f.b.finish()

	want := []clearMark{{off: 10 * time.Second, color: 0, lines: 2}, {off: 20 * time.Second, color: 1, lines: 4}}
	if len(tl.marks) != len(want) {
		t.Fatalf("marks = %+v, want %+v", tl.marks, want)
	}
	for i, m := range tl.marks {
		if m != want[i] {
			t.Errorf("mark %d = %+v, want %+v", i, m, want[i])
		}
	}
}

// The clears of an old competitive recording, which has no line_clear events, are
// read off its boards.
func TestDetectClearsFromBoards(t *testing.T) {
	board := newReplayBoard("p1", 0, config.StandardWidth, 8, 0)
	var cells []replayCell
	at := func(off time.Duration, row, col int, c game.Cell) {
		cells = append(cells, replayCell{off: off, board: 0, row: int32(row), col: int32(col), cell: c})
	}
	locked := lockedCell()
	active := game.Cell{Occupied: true, Active: true, PieceType: game.PieceI}
	garbage := game.Cell{Occupied: true, Adversarial: true}

	// t=1s: nine cells lock.
	for c := 0; c < 9; c++ {
		at(time.Second, 7, c, locked)
	}
	// t=5s: a piece is falling.
	at(5*time.Second, 3, 4, active)
	at(5100*time.Millisecond, 3, 4, game.Cell{})
	at(5200*time.Millisecond, 3, 5, active)
	// t=10s: the piece locks into the last hole and the row goes.
	at(10*time.Second, 7, 9, locked)
	at(10010*time.Millisecond, 3, 5, game.Cell{})
	for c := 0; c < config.StandardWidth; c++ {
		at(10020*time.Millisecond, 7, c, game.Cell{})
	}
	// t=20s: it fills and clears again, and a batch later garbage rises and
	// pushes a cell off the top. That is no clear, nor may it hide the one
	// beside it.
	for c := 0; c < config.StandardWidth; c++ {
		at(20*time.Second, 7, c, locked)
	}
	at(20500*time.Millisecond, 0, 3, locked)
	for c := 0; c < config.StandardWidth; c++ {
		at(21*time.Second, 7, c, game.Cell{}) // the clear
	}
	at(21002*time.Millisecond, 0, 3, game.Cell{}) // the raise: pushed off the top
	for c := 0; c < config.StandardWidth; c++ {
		at(21002*time.Millisecond+time.Duration(c)*time.Microsecond, 7, c, garbage)
	}

	marks := detectClears(cells, []*replayBoard{board})
	if len(marks) != 2 {
		t.Fatalf("marks = %+v, want the clears at 10s and 21s", marks)
	}
	for _, m := range marks {
		if m.lines != 1 || m.color != 0 {
			t.Errorf("mark = %+v, want one line in board 0's color", m)
		}
	}
	if got := marks[0].off; got < 10*time.Second || got > 10100*time.Millisecond {
		t.Errorf("first mark at %v, want the batch that cleared (≈10s)", got)
	}
	if got := marks[1].off; got < 21*time.Second || got > 21001*time.Millisecond {
		t.Errorf("second mark at %v, want the batch that cleared (≈21s)", got)
	}
}

// Every seat's announced totals make a score mark on its board (its team's, in
// teams), and count at the end of the recording. A clear's marker has that
// board's color.
func TestReplayScoreMarksFromEvents(t *testing.T) {
	const id = "g5"
	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	evSubj := func(kind engine.EventKind, pid string) string {
		return config.ReplayCopySubject(id, config.EventKindSubject(id, string(kind), pid))
	}
	rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCompetitive, PlayerCount: 2,
		Players: []config.PlayerResult{{PlayerID: "bob"}, {PlayerID: "alice"}}}
	f := newReplayFeed(rec, t0)
	f.at(0, replayCountdownSubject(id), map[string]int{"seconds": 0})
	f.at(5*time.Second, config.ReplayCopySubject(id, config.CompetitiveCellSubject(id, "alice", 6, 2)), lockedCell())
	f.at(5*time.Second+time.Millisecond, evSubj(engine.EventLineClear, "alice"),
		engine.GameEvent{Kind: engine.EventLineClear, PlayerID: "alice", Score: 300, LinesCleared: 1, TotalScore: 300, TotalLines: 1})
	f.at(6*time.Second, evSubj(engine.EventLineClear, "bob"),
		engine.GameEvent{Kind: engine.EventLineClear, PlayerID: "bob", Score: 40, TotalScore: 40})
	f.at(9*time.Second, evSubj(engine.EventGameOver, "alice"),
		engine.GameEvent{Kind: engine.EventGameOver, PlayerID: "alice", Score: 340, TotalScore: 340, TotalLines: 1})
	tl := f.b.finish()

	want := []scoreMark{
		{off: 5*time.Second + time.Millisecond, player: "alice", board: 0, score: 300, lines: 1},
		{off: 6 * time.Second, player: "bob", board: 1, score: 40},
		{off: 9 * time.Second, player: "alice", board: 0, score: 340, lines: 1},
	}
	if !slices.Equal(tl.scores, want) {
		t.Errorf("scores = %+v, want %+v", tl.scores, want)
	}
	if len(tl.marks) != 1 || tl.marks[0].color != 0 || tl.marks[0].lines != 1 || tl.marks[0].off != 5*time.Second+time.Millisecond {
		t.Errorf("marks = %+v, want alice's one clear in her board's color (0)", tl.marks)
	}
	if tl.dur != 9*time.Second {
		t.Errorf("dur = %v, want the game_over's 9s", tl.dur)
	}

	teams := config.ArchiveRecord{GameID: id, Mode: config.ModeTeams, PlayerCount: 2, TeamCount: 2, TeamSize: 1,
		Players: []config.PlayerResult{{PlayerID: "alice"}, {PlayerID: "bob", Team: 1}}}
	f = newReplayFeed(teams, t0)
	f.at(0, replayCountdownSubject(id), map[string]int{"seconds": 0})
	f.at(time.Second, evSubj(engine.EventLineClear, "bob"),
		engine.GameEvent{Kind: engine.EventLineClear, PlayerID: "bob", Team: 1, Score: 300, LinesCleared: 2, TotalScore: 300, TotalLines: 2})
	tl = f.b.finish()
	if len(tl.scores) != 1 || tl.scores[0].board != 1 || len(tl.marks) != 1 || tl.marks[0].color != 1 {
		t.Errorf("teams: scores = %+v, marks = %+v, want bob's on team B's board (1)", tl.scores, tl.marks)
	}

	// An old recording's events have no totals.
	old := newReplayFeed(rec, t0)
	old.at(0, replayCountdownSubject(id), map[string]int{"seconds": 0})
	old.at(time.Second, evSubj(engine.EventLineClear, "alice"), engine.GameEvent{Kind: engine.EventLineClear, PlayerID: "alice", LinesCleared: 1})
	if tl := old.b.finish(); len(tl.scores) != 0 || len(tl.marks) != 1 {
		t.Errorf("old recording: scores = %+v, marks = %+v, want no totals and the one clear", tl.scores, tl.marks)
	}
}

// Seeking back over a score event with no cell beside it takes it back too.
func TestReplaySeekFollowsScores(t *testing.T) {
	rec := config.ArchiveRecord{GameID: "g6", Mode: config.ModeCompetitive, PlayerCount: 2,
		Players: []config.PlayerResult{{PlayerID: "alice"}, {PlayerID: "bob"}}}
	rv := newReplayView(rec)
	rv.tl = &replayTimeline{dur: 10 * time.Second, scores: []scoreMark{
		{off: 2 * time.Second, player: "alice", score: 300, lines: 1},
		{off: 4 * time.Second, player: "bob", board: 1, score: 40},
		{off: 8 * time.Second, player: "alice", score: 340, lines: 1},
	}}
	for _, tc := range []struct {
		head       time.Duration
		alice, bob int
		bobSeated  bool
	}{
		{3 * time.Second, 300, 0, false},
		{9 * time.Second, 340, 40, true},
		{5 * time.Second, 300, 40, true}, // backwards
		{time.Second, 0, 0, false},
		{10 * time.Second, 340, 40, true},
	} {
		rv.seek(tc.head)
		bob, seated := rv.scores["bob"]
		if rv.scores["alice"].score != tc.alice || bob.score != tc.bob || seated != tc.bobSeated {
			t.Errorf("seek(%v): scores = %+v, want alice %d, bob %d (seated %v)", tc.head, rv.scores, tc.alice, tc.bob, tc.bobSeated)
		}
	}
}

// A competitive board's clears come from its line_clear events if it announced
// any, else off the board: never both.
func TestCompetitiveClearMarksPreferEvents(t *testing.T) {
	const id = "g7"
	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCompetitive, PlayerCount: 2,
		Players: []config.PlayerResult{{PlayerID: "alice"}, {PlayerID: "bob"}}}
	cell := func(pid string, r, c int) string {
		return config.ReplayCopySubject(id, config.CompetitiveCellSubject(id, pid, r, c))
	}
	// On both boards a row fills at 1s and goes at 2s; only alice's announces it.
	feed := func(announce bool) *replayTimeline {
		f := newReplayFeed(rec, t0)
		f.at(0, replayCountdownSubject(id), map[string]int{"seconds": 0})
		for _, pid := range []string{"alice", "bob"} {
			for c := 0; c < config.StandardWidth; c++ {
				f.at(time.Second+time.Duration(c)*time.Microsecond, cell(pid, 7, c), lockedCell())
			}
			for c := 0; c < config.StandardWidth; c++ {
				f.at(2*time.Second+time.Duration(c)*time.Microsecond, cell(pid, 7, c), game.Cell{})
			}
		}
		if announce {
			f.at(2*time.Second+time.Millisecond, config.ReplayCopySubject(id, config.EventKindSubject(id, string(engine.EventLineClear), "alice")),
				engine.GameEvent{Kind: engine.EventLineClear, PlayerID: "alice", Score: 100, LinesCleared: 1, TotalScore: 100, TotalLines: 1})
		}
		return f.b.finish()
	}
	for _, announce := range []bool{true, false} {
		tl := feed(announce)
		if len(tl.marks) != 2 {
			t.Fatalf("announce=%v: marks = %+v, want one per board", announce, tl.marks)
		}
		byBoard := map[int]clearMark{}
		for _, m := range tl.marks {
			byBoard[m.color] = m
		}
		if len(byBoard) != 2 || byBoard[0].lines != 1 || byBoard[1].lines != 1 {
			t.Errorf("announce=%v: marks = %+v, want one line on each board", announce, tl.marks)
		}
		if announce && byBoard[0].off != 2*time.Second+time.Millisecond {
			t.Errorf("alice's marker at %v, want the event's time", byBoard[0].off)
		}
		if byBoard[1].off < 2*time.Second || byBoard[1].off > 2*time.Second+100*time.Microsecond {
			t.Errorf("announce=%v: bob's marker at %v, want the board's collapse (≈2s)", announce, byBoard[1].off)
		}
	}
}

// A copy with batch ids is cut into transactions by them; a meta or an event is
// one of its own, however close behind a batch.
func TestReplayTransactionsFromBatchIDs(t *testing.T) {
	const id = "g1"
	rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCompetitive, PlayerCount: 2,
		Players: []config.PlayerResult{{PlayerID: "alice"}, {PlayerID: "bob"}}}
	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFeed(rec, t0)
	cell := func(r, c int) string {
		return config.ReplayCopySubject(id, config.CompetitiveCellSubject(id, "alice", r, c))
	}
	f.at(0, replayCountdownSubject(id), map[string]int{"seconds": 0})
	f.at(time.Second, replayMetaSubject(id), config.GameMeta{GameID: id, Status: config.GameStatusInProgress})
	for c := 0; c < 4; c++ {
		f.batch(2*time.Second+time.Duration(c)*time.Microsecond, cell(10, c), lockedCell(), "batch-1")
	}
	f.at(2*time.Second+50*time.Microsecond, config.ReplayCopySubject(id, config.EventKindSubject(id, string(engine.EventLineClear), "alice")),
		engine.GameEvent{PlayerID: "alice", LinesCleared: 1, TotalScore: 100, TotalLines: 1})
	for c := 0; c < 7; c++ {
		f.batch(3*time.Second+time.Duration(c)*time.Microsecond, cell(11, c), lockedCell(), "batch-2")
	}
	tl := f.b.finish()

	if len(tl.msgs) != 14 {
		t.Fatalf("%d messages kept, want all 14", len(tl.msgs))
	}
	sizes := func(txns []replayTxn) []int {
		var out []int
		for _, x := range txns {
			out = append(out, x.end-x.start)
		}
		return out
	}
	if got, want := sizes(tl.txns), []int{1, 1, 4, 1, 7}; !slices.Equal(got, want) {
		t.Fatalf("transactions = %v messages each, want %v", got, want)
	}
	for i, x := range tl.txns {
		if x.idx != i {
			t.Errorf("transaction %d carries idx %d", i, x.idx)
		}
		if x.off != tl.msgs[x.start].off {
			t.Errorf("transaction %d at %v, its first message at %v", i, x.off, tl.msgs[x.start].off)
		}
	}
	if tl.txns[2].batch != "batch-1" || tl.txns[4].batch != "batch-2" || tl.txns[3].batch != "" {
		t.Errorf("batch ids = %q %q %q, want batch-1, none, batch-2", tl.txns[2].batch, tl.txns[3].batch, tl.txns[4].batch)
	}

	before, after := tl.txnsAround(2*time.Second+10*time.Microsecond, 5)
	if got, want := sizes(before), []int{1, 1, 4}; !slices.Equal(got, want) {
		t.Errorf("before the playhead: %v, want %v", got, want)
	}
	if got, want := sizes(after), []int{1, 7}; !slices.Equal(got, want) {
		t.Errorf("after the playhead: %v, want %v", got, want)
	}
	before, after = tl.txnsAround(2*time.Second+10*time.Microsecond, 2)
	if len(before) != 2 || len(after) != 2 || before[0].idx != 1 || after[1].idx != 4 {
		t.Errorf("capped at 2: before %+v, after %+v", before, after)
	}
	if before, after := tl.txnsAround(-1, 5); len(before) != 0 || len(after) != 5 {
		t.Errorf("before the recording: %d before, %d after, want 0 and 5", len(before), len(after))
	}
	if before, after := tl.txnsAround(time.Hour, 5); len(before) != 5 || len(after) != 0 {
		t.Errorf("past the recording: %d before, %d after, want 5 and 0", len(before), len(after))
	}
}

// A copy without batch ids is cut by the pace of its cells.
func TestReplayTransactionsFromThePace(t *testing.T) {
	const id = "g1"
	rec := config.ArchiveRecord{GameID: id, Mode: config.ModeCooperative, PlayerCount: 1,
		Players: []config.PlayerResult{{PlayerID: "alice"}}}
	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFeed(rec, t0)
	cell := func(r, c int) string { return config.ReplayCopySubject(id, config.CoopCellSubject(id, r, c)) }
	for c := 0; c < 4; c++ {
		f.at(time.Second+time.Duration(c)*20*time.Microsecond, cell(10, c), lockedCell())
	}
	f.at(time.Second+100*time.Microsecond, replayMetaSubject(id), config.GameMeta{GameID: id, Status: config.GameStatusInProgress})
	f.at(time.Second+150*time.Microsecond, cell(12, 0), lockedCell())
	f.at(time.Second+170*time.Microsecond, cell(12, 1), lockedCell())
	for c := 0; c < 3; c++ {
		f.at(time.Second+5*time.Millisecond+time.Duration(c)*20*time.Microsecond, cell(11, c), lockedCell())
	}
	tl := f.b.finish()
	var got []int
	for _, x := range tl.txns {
		got = append(got, x.end-x.start)
	}
	if want := []int{4, 1, 2, 3}; !slices.Equal(got, want) {
		t.Fatalf("transactions = %v messages each, want %v", got, want)
	}
	for _, x := range tl.txns {
		if x.batch != "" {
			t.Errorf("a transaction read off the pace carries batch id %q", x.batch)
		}
	}
}
