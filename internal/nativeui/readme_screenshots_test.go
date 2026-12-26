package nativeui

// Captures the README's screenshots from a real 2v2 teams game on an embedded
// server: four player engines and a spectator, frozen as Team A clears a double
// and the garbage row it sends lands on Team B. Skipped unless FW_SNAPSHOT_DIR
// is set (needs a GPU):
//
//	FW_SNAPSHOT_DIR=. go test ./internal/nativeui/ -run TestCaptureREADMEScreenshots
//
// It writes Jetris-screenshot-1.png (the spectator's view) and
// Jetris-screenshot-2.png (a player's).

import (
	"context"
	"encoding/json"
	"image"
	"image/png"
	"math/rand"
	"os"
	"testing"
	"time"

	"gioui.org/gpu/headless"
	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
	"jetris/internal/testutil"
)

const shotW, shotH = 2400, 1640 // 1200x820 dp at 2x

// The staged moment: Alice (team A, player 0) has dropped an O piece into the
// slot at clearCol, completing the two rows above team A's garbage. A double is
// the smallest clear that attacks.
const (
	clearCol   = 8 // the slot's first column
	clearWidth = 2 // the slot is two columns wide...
	clearRows  = 2
)

// The width a teams game gets from the create wizard's defaults.
const shotExtraCols = config.DefaultExtraColumns

func shotBoardWidth() int { return config.TeamBoardWidth(2, shotExtraCols) }

// raise is one garbage attack on a team board: rows rows sent by player by. Its
// rows share their hole column.
type raise struct{ by, rows int }

func raisedRows(raises []raise) int {
	n := 0
	for _, r := range raises {
		n += r.rows
	}
	return n
}

func publishCell(t *testing.T, js jetstream.JetStream, gameID string, team, row, col int, c game.Cell) {
	t.Helper()
	data, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(context.Background(), config.TeamCellSubject(gameID, team, row, col), data); err != nil {
		t.Fatal(err)
	}
}

// prefillTeamBoard publishes a mid-game state onto one team board: garbage
// raises at the bottom (the most recent first, in the attacker's color) and a
// ragged stack above them, owned by the team's two players (roster indices
// team*2 and team*2+1). No stack row is complete: with slot set, the bottom
// clearRows rows miss only the slot, which stays open all the way up; without
// it, the floor row has a forced hole.
func prefillTeamBoard(t *testing.T, js jetstream.JetStream, gameID string, team int, raises []raise, slot bool, rng *rand.Rand) {
	t.Helper()
	width := shotBoardWidth()
	row := config.TotalRows - 1 // the bottom row
	prevHole := -1
	for _, r := range raises {
		// One hole column per raise, never the one right below it, and outside
		// the slot, so that the staged piece lands on garbage.
		hole := rng.Intn(width)
		for hole == prevHole || (slot && hole >= clearCol && hole < clearCol+clearWidth) {
			hole = rng.Intn(width)
		}
		prevHole = hole
		for k := 0; k < r.rows; k++ {
			for col := 0; col < width; col++ {
				if col == hole {
					continue
				}
				publishCell(t, js, gameID, team, row, col, game.Cell{
					Occupied: true, PieceType: game.PieceO, Adversarial: true, PlayerIdx: r.by,
				})
			}
			row--
		}
	}
	floor := row // the lowest stack row
	forcedHole := rng.Intn(width)
	for col := 0; col < width; col++ {
		if slot && col >= clearCol && col < clearCol+clearWidth {
			continue
		}
		h := 3 + rng.Intn(5) // stack height 3..7
		for d := 0; d < h; d++ {
			switch {
			case slot && d < clearRows:
				// The rows the O piece completes: no holes.
			case d == 0 && col == forcedHole, rng.Intn(100) < 18:
				continue // holes keep the rows incomplete and the stack ragged
			}
			publishCell(t, js, gameID, team, floor-d, col, game.Cell{
				Occupied:  true,
				PieceType: game.PieceType(rng.Intn(7)),
				PlayerIdx: team*2 + rng.Intn(2),
			})
		}
	}
}

// boardOf is an engine's replica of one team's board. The spectator's engine
// follows team 0 as its own.
func boardOf(e *engine.Engine, team int) (engine.BoardSnapshot, bool) {
	if team == e.TeamIdx() {
		return e.Snapshot(), true
	}
	snap, ok := e.OpponentSnapshots()[engine.TeamBoardKey(team)]
	return snap, ok
}

// garbageRowsOf counts a replica's garbage rows, -1 while it has not loaded.
func garbageRowsOf(e *engine.Engine, team int) int {
	snap, ok := boardOf(e, team)
	if !ok {
		return -1
	}
	return adversarialRows(snap)
}

// completedRowsOf lists the complete rows of a board replica.
func completedRowsOf(e *engine.Engine, team int) []int {
	snap, ok := boardOf(e, team)
	if !ok {
		return nil
	}
	return game.CompletedRows(&game.Playfield{Width: snap.Width, Height: snap.Height, Rows: snap.Rows})
}

// waitFor polls cond until it holds, failing the test after ten seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// frameCtx is the 2x context of a frame drawn at now, with a live input source
// (see snapshotPNGSized).
func frameCtx(ops *op.Ops, now time.Time) layout.Context {
	return layout.Context{
		Ops:         ops,
		Metric:      unit.Metric{PxPerDp: 2, PxPerSp: 2},
		Constraints: layout.Exact(image.Pt(shotW, shotH)),
		Now:         now,
		Source:      new(input.Router).Source(),
	}
}

// layoutOnly runs a layout pass without rendering it, for the per-frame
// detection of landed garbage to see the board.
func layoutOnly(a *App, now time.Time) {
	var ops op.Ops
	a.layout(frameCtx(&ops, now))
}

// shootApp renders the app as of now at 2x to dir/name.
func shootApp(t *testing.T, w *headless.Window, a *App, now time.Time, dir, name string) {
	t.Helper()
	var ops op.Ops
	a.layout(frameCtx(&ops, now))
	if err := w.Frame(&ops); err != nil {
		t.Fatalf("frame %s: %v", name, err)
	}
	img := image.NewRGBA(image.Rect(0, 0, shotW, shotH))
	if err := w.Screenshot(img); err != nil {
		t.Fatalf("screenshot %s: %v", name, err)
	}
	f, err := os.Create(dir + "/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureREADMEScreenshots(t *testing.T) {
	dir := os.Getenv("FW_SNAPSHOT_DIR")
	if dir == "" {
		t.Skip("set FW_SNAPSHOT_DIR to capture README screenshots")
	}

	url, _ := testutil.StartServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	gameID := "readme-shots"
	if err := natspkg.CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}
	meta := config.GameMeta{
		GameID: gameID, Mode: config.ModeTeams, PlayerCount: 4, TeamSize: 2,
		ExtraColumns: shotExtraCols,
		NextCount:    3, // for the HUD's NEXT panel
		GarbageHoles: 1, GuidelineGarbage: true,
		Seed: 7, Status: config.GameStatusInProgress,
		CreatorID: "Alice", CreatedAt: time.Now(), StartedAt: time.Now(),
	}
	data, _ := json.Marshal(meta)
	if err := natspkg.PublishMeta(ctx, js, gameID, data, 0); err != nil {
		t.Fatal(err)
	}

	// Garbage of earlier exchanges, bottom up. Team B's is all Chris's, so that
	// the row landing from Alice stands out in her color.
	garbageA := []raise{{3, 1}, {2, 1}, {3, 2}}
	garbageB := []raise{{1, 1}, {1, 2}}
	rng := rand.New(rand.NewSource(3))
	prefillTeamBoard(t, js, gameID, 0, garbageA, true, rng)
	prefillTeamBoard(t, js, gameID, 1, garbageB, false, rng)
	height := config.TotalRows
	floorA := height - 1 - raisedRows(garbageA) // the slot's bottom row

	// Four player engines and a spectator's, all on the real game stream.
	specs := []struct {
		id              string
		idx, team, slot int
	}{
		{"Alice", 0, 0, 0},
		{"Chris", 1, 0, 1},
		{"Bob", 2, 1, 0},
		{"David", 3, 1, 1},
	}
	engines := make([]*engine.Engine, len(specs))
	for i, s := range specs {
		e := engine.New(js, gameID, s.id, "", config.ModeTeams, engine.ModePlayer, s.idx, s.team, s.slot)
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Stop)
		engines[i] = e
	}
	spec := engine.New(js, gameID, "watcher", "", config.ModeTeams, engine.ModeSpectator, 0, 0, 0)
	if err := spec.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spec.Stop)
	bob := engines[2]

	// The engines share the game's seed, so everyone starts with the same
	// piece: hard-drop some to get different ones in flight, then move them
	// apart.
	time.Sleep(1500 * time.Millisecond)
	engines[0].HardDrop()
	engines[2].HardDrop()
	time.Sleep(600 * time.Millisecond)
	engines[3].HardDrop()
	engines[0].HardDrop() // Alice again: two locks put her on piece index 2
	time.Sleep(600 * time.Millisecond)
	for round := 0; round < 3; round++ {
		for i, e := range engines {
			if (i+round)%2 == 0 {
				e.RotateCW()
			}
			for d := 0; d <= i%3; d++ {
				e.MoveDown()
			}
			if i%2 == 0 {
				e.MoveLeft()
			} else {
				e.MoveRight()
			}
		}
		time.Sleep(400 * time.Millisecond)
	}
	time.Sleep(800 * time.Millisecond)

	// Every replica must hold the boards from before the attack, and no row may
	// be complete: one here means the seed changed.
	rowsA, rowsB := raisedRows(garbageA), raisedRows(garbageB)
	waitFor(t, "pre-attack boards", func() bool {
		return garbageRowsOf(spec, 0) == rowsA && garbageRowsOf(spec, 1) == rowsB &&
			garbageRowsOf(bob, 0) == rowsA && garbageRowsOf(bob, 1) == rowsB
	})
	for team := 0; team < config.DefaultTeamCount; team++ {
		if rows := completedRowsOf(spec, team); len(rows) > 0 {
			t.Fatalf("team %d prefill produced complete rows %v before the staged clear", team, rows)
		}
	}

	players := []lobby.PlayerSummary{
		{PlayerID: "Alice", Name: "Alice", Team: 0, TeamSlot: 0},
		{PlayerID: "Chris", Name: "Chris", Team: 0, TeamSlot: 1},
		{PlayerID: "Bob", Name: "Bob", Team: 1, TeamSlot: 0},
		{PlayerID: "David", Name: "David", Team: 1, TeamSlot: 1},
	}
	chat := []lobby.ChatMessage{
		{Name: "Erin", Text: "who's winning?"}, // a lobby line, shown as @lobby
		{Name: "Alice", Text: "we are :)", GameID: gameID},
		{Name: "Bob", Text: "not for long", GameID: gameID},
		{Name: "David", Text: "ouch!", GameID: gameID},
	}
	// Two points a line (one per teammate) and a level every ten lines: team A
	// is 34 lines in, team B 27.
	teamScores := []int{68, 54}
	teamLevels := []int{3, 2}

	w, err := headless.NewWindow(shotW, shotH)
	if err != nil {
		t.Fatalf("headless window: %v", err)
	}
	defer w.Release()

	// The spectator's app and Bob's. A layout pass shows each the boards before
	// the attack, so that it strobes only the row about to land.
	specApp := newTestApp()
	specApp.eng = spec
	specApp.screen = screenGame
	specApp.gameStatus = string(config.GameStatusInProgress)
	specApp.gamePlayers = players
	specApp.teamScores = teamScores
	specApp.teamLevels = teamLevels
	specApp.chatLog = chat
	layoutOnly(specApp, time.Now())

	bobApp := newTestApp()
	bobApp.eng = bob
	bobApp.screen = screenGame
	bobApp.gameStatus = string(config.GameStatusInProgress)
	bobApp.gamePlayers = players
	bobApp.teamScores = teamScores
	bobApp.teamLevels = teamLevels
	bobApp.level = teamLevels[1] // a team board's level is the team's
	bobApp.rtt = 2500 * time.Microsecond
	bobApp.chatLog = chat
	layoutOnly(bobApp, time.Now())

	// The moment: the O piece's cells land locked and complete both rows, and
	// team B's garbage register advances by the row a double sends, which its
	// engines raise on their own.
	for d := 0; d < clearRows; d++ {
		for col := clearCol; col < clearCol+clearWidth; col++ {
			publishCell(t, js, gameID, 0, floorA-d, col, game.Cell{Occupied: true, PieceType: game.PieceO, PlayerIdx: 0})
		}
	}
	attack := game.AttackRows(clearRows, meta.GuidelineGarbage)
	reg, _ := json.Marshal(engine.GarbageRegister{Total: attack, By: 0})
	if _, err := js.Publish(ctx, config.TeamGarbageSubject(gameID, 1), reg); err != nil {
		t.Fatal(err)
	}
	landedB := rowsB + attack
	waitFor(t, "the clear and the landed garbage row on every replica", func() bool {
		return len(completedRowsOf(spec, 0)) == clearRows && len(completedRowsOf(bob, 0)) == clearRows &&
			garbageRowsOf(spec, 1) == landedB && garbageRowsOf(bob, 1) == landedB
	})

	// The spectator's view, drawn at the start of the landed row's strobe, when
	// it is lit. A spectator's screen does not strobe a line clear, so that is
	// staged for the picture.
	layoutOnly(specApp, time.Now())
	specApp.mu.Lock()
	landed, ok := specApp.specRowStrobes[1][height-1]
	if ok {
		cleared := make(map[int]rowStrobe, clearRows)
		for d := 0; d < clearRows; d++ {
			cleared[floorA-d] = rowStrobe{start: landed.start, col: colStrobe}
		}
		specApp.specRowStrobes[0] = cleared
	}
	specApp.mu.Unlock()
	if !ok {
		t.Fatal("spectator screen did not strobe the landed garbage row")
	}
	shootApp(t, w, specApp, landed.start, dir, "Jetris-screenshot-1.png")

	// Bob's view at the impact, with the strobe lit and the shake at its zero
	// crossing, so the well sits straight.
	layoutOnly(bobApp, time.Now())
	bobApp.mu.Lock()
	impact := bobApp.shakeStart
	bobApp.mu.Unlock()
	if impact.IsZero() {
		t.Fatal("player screen did not register the landed garbage row")
	}
	shootApp(t, w, bobApp, impact, dir, "Jetris-screenshot-2.png")
}
