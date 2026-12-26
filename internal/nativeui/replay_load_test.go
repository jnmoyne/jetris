package nativeui

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
	"jetris/internal/testutil"
)

// loadReplay loads a game's replay as the screen does.
func loadReplay(t *testing.T, js jetstream.JetStream, rec config.ArchiveRecord) *replayView {
	t.Helper()
	a := newTestApp()
	a.js = js
	rv := newReplayView(rec)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	rv.cancel = cancel
	go a.runReplayLoad(ctx, rv)
	waitUntil(t, time.Minute, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		if rv.err != "" {
			t.Fatalf("load failed: %s", rv.err)
		}
		return rv.tl != nil
	}, "the replay to load")
	return rv
}

// A real engine plays a countdown, a piece and a line clear, the game is copied
// to the replay stream as the archiver does, and the screen's load gives back the
// same game.
func TestReplayLoadsRealGame(t *testing.T) {
	const gameID = "g-replay-load"
	url, _ := testutil.StartServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := natspkg.CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}

	// Seed 5's first piece is a horizontal I (cols 3-6): one hard drop into a
	// row pre-filled everywhere else completes it.
	meta := config.GameMeta{GameID: gameID, Mode: config.ModeCompetitive, PlayerCount: 2,
		Seed: 5, Status: config.GameStatusStarting, CreatorID: "p1", CreatedAt: time.Now()}
	data, _ := json.Marshal(meta)
	if err := natspkg.PublishMeta(ctx, js, gameID, data, 0); err != nil {
		t.Fatal(err)
	}
	bottom := config.TotalRows - 1
	for c := 0; c < config.StandardWidth; c++ {
		if c >= 3 && c <= 6 {
			continue
		}
		payload, _ := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}.Marshal()
		if _, err := natspkg.PublishCellsAtomicallyNoCAS(ctx, js, []natspkg.CellUpdate{{
			Subject: config.CompetitiveCellSubject(gameID, "p1", bottom, c), Payload: payload,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	const gap = 200 * time.Millisecond // a fifth of the countdown's real pace
	for _, n := range []int{3, 2, 1, 0} {
		payload, _ := json.Marshal(map[string]int{"seconds": n})
		if _, err := js.Publish(ctx, config.CountdownSubject(gameID), payload); err != nil {
			t.Fatal(err)
		}
		time.Sleep(gap)
	}
	_, metaSeq, err := natspkg.FetchGameMeta(ctx, js, gameID)
	if err != nil {
		t.Fatal(err)
	}
	meta.Status, meta.StartedAt = config.GameStatusInProgress, time.Now()
	data, _ = json.Marshal(meta)
	if err := natspkg.PublishMeta(ctx, js, gameID, data, metaSeq); err != nil {
		t.Fatal(err)
	}
	e := engine.New(js, gameID, "p1", "", config.ModeCompetitive, engine.ModePlayer, 0, 0, 0)
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool { return e.Playfield().ActivePieceForPlayer(0) != nil }, "the first piece")
	e.HardDrop()
	waitUntil(t, 5*time.Second, func() bool {
		return e.Score() > 0 && len(game.CompletedRows(e.Playfield())) == 0
	}, "the line clear")
	time.Sleep(300 * time.Millisecond) // let the clear's writes settle before the copy
	e.Stop()
	final := e.Playfield()

	if err := natspkg.CopyGameToReplayStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}

	rv := loadReplay(t, js, config.ArchiveRecord{GameID: gameID, Mode: config.ModeCompetitive, PlayerCount: 2,
		StartedAt: meta.StartedAt, FinishedAt: time.Now(), WinningTeam: -1,
		Players: []config.PlayerResult{{PlayerID: "p1", Winner: true}, {PlayerID: "p2"}}})

	tl := rv.tl
	if rv.total == 0 || rv.loaded != rv.total {
		t.Errorf("loaded %d of %d messages, want the marker's whole count", rv.loaded, rv.total)
	}
	if !rv.playing {
		t.Error("a loaded replay does not start playing")
	}

	// Every message is there, cut into transactions by the copy's batch ids.
	if len(tl.msgs) != rv.total {
		t.Errorf("%d messages kept, want the copy's %d", len(tl.msgs), rv.total)
	}
	batches := 0
	for _, x := range tl.txns {
		if x.batch != "" && x.end-x.start > 1 {
			batches++
		}
	}
	if batches == 0 {
		t.Errorf("no multi-message transaction with a batch id among %d transactions: the copy lost the ids", len(tl.txns))
	}

	if len(tl.counts) != 4 {
		t.Fatalf("countdown = %+v, want 3-2-1-GO", tl.counts)
	}
	for i, want := range []int{3, 2, 1, 0} {
		if tl.counts[i].n != want {
			t.Errorf("countdown[%d] = %d, want %d", i, tl.counts[i].n, want)
		}
	}
	if got := tl.counts[3].off; got < 3*gap-50*time.Millisecond {
		t.Errorf("GO! at %v, want the recorded ≈%v after the first number", got, 3*gap)
	}
	if tl.startOff <= tl.counts[3].off || tl.startOff > tl.dur {
		t.Errorf("startOff %v is not between GO! (%v) and the end (%v)", tl.startOff, tl.counts[3].off, tl.dur)
	}
	if _, ok := tl.countdownAt(0); !ok {
		t.Error("the replay does not open on the countdown")
	}
	if _, ok := tl.countdownAt(tl.dur); ok {
		t.Error("the countdown is still showing at the end of the replay")
	}

	if len(tl.marks) != 1 {
		t.Fatalf("clear markers = %+v, want the one line the hard drop cleared", tl.marks)
	}
	if m := tl.marks[0]; m.lines != 1 || m.color != 0 || m.off < tl.startOff || m.off > tl.dur {
		t.Errorf("marker = %+v, want one line on board 0 inside the game", m)
	}

	// At the end the replay has the board the engine finished with.
	rv.seek(tl.dur)
	for r := 0; r < final.Height; r++ {
		for c := 0; c < final.Width; c++ {
			want := final.Rows[r].Cells[c]
			got := rv.boards[0].rows[r].Cells[c]
			if !lockedEq(want, got) {
				t.Fatalf("replayed board differs from the engine's at row %d col %d: %+v, want %+v", r, c, got, want)
			}
		}
	}
	// Rewound, it has the pre-filled row back.
	rv.seek(0)
	for r := 0; r < final.Height; r++ {
		for c := 0; c < final.Width; c++ {
			want := r == bottom && (c < 3 || c > 6)
			if got := rv.boards[0].rows[r].Cells[c].Occupied; got != want {
				t.Fatalf("rewound to the start, row %d col %d occupied = %v, want %v", r, c, got, want)
			}
		}
	}
}

// lockedEq compares two cells of a settled board. Where want is still falling,
// anything goes: the recording had ended.
func lockedEq(want, got game.Cell) bool {
	if want.Occupied && want.Active {
		return true
	}
	return want.Occupied == got.Occupied && want.PieceType == got.PieceType && want.Adversarial == got.Adversarial
}

func waitUntil(t *testing.T, d time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The boards are as tall as the recording says: here a two-player game's cells go
// down to row 32, taller than today's boards, and its record says nothing.
func TestReplayBoardHeightComesFromTheStream(t *testing.T) {
	const gameID = "g-replay-tall"
	const bottom = 32 // the last row the game wrote: a 33-row board
	url, _ := testutil.StartServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := natspkg.CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}
	meta := config.GameMeta{GameID: gameID, Mode: config.ModeCompetitive, PlayerCount: 2,
		Seed: 5, Status: config.GameStatusInProgress, CreatorID: "p1", CreatedAt: time.Now(), StartedAt: time.Now()}
	data, _ := json.Marshal(meta)
	if err := natspkg.PublishMeta(ctx, js, gameID, data, 0); err != nil {
		t.Fatal(err)
	}
	payload, _ := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}.Marshal()
	for _, rc := range [][2]int{{config.TotalRows - 1, 0}, {bottom, 7}} {
		if _, err := natspkg.PublishCellsAtomicallyNoCAS(ctx, js, []natspkg.CellUpdate{{
			Subject: config.CompetitiveCellSubject(gameID, "p2", rc[0], rc[1]), Payload: payload,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := natspkg.CopyGameToReplayStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}

	rv := loadReplay(t, js, config.ArchiveRecord{GameID: gameID, Mode: config.ModeCompetitive, PlayerCount: 2,
		StartedAt: meta.StartedAt, FinishedAt: time.Now(), WinningTeam: -1,
		Players: []config.PlayerResult{{PlayerID: "p1", Winner: true}, {PlayerID: "p2"}}})

	if len(rv.boards) != 2 {
		t.Fatalf("boards = %d, want one per player", len(rv.boards))
	}
	for i, b := range rv.boards {
		if b.height != bottom+1 {
			t.Errorf("board %d is %d rows tall, want the %d the stream holds", i, b.height, bottom+1)
		}
	}
	if len(rv.tl.cells) != 2 {
		t.Fatalf("timeline holds %d cells, want both the game wrote", len(rv.tl.cells))
	}
	rv.seek(rv.tl.dur)
	p2 := rv.boards[rv.byPlayer["p2"]]
	if !p2.rows[bottom].Cells[7].Occupied || !p2.rows[config.TotalRows-1].Cells[0].Occupied {
		t.Error("the cells the game wrote are missing from the replayed board")
	}
	if got := p2.snapshot(false).Height; got != bottom+1-config.VisibleRowStart {
		t.Errorf("visible snapshot is %d rows, want %d", got, bottom+1-config.VisibleRowStart)
	}
}
