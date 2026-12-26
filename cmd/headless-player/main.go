// Command headless-player is a diagnostic tool: a player without a UI on the
// app's own lobby and engine, to reproduce how they get along with the
// agents. It creates a game, starts it once everyone is ready, and plays it
// crudely.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/archive"
	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
)

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	server := flag.String("server", "nats://127.0.0.1:4333", "NATS server URL")
	dropEvery := flag.Duration("drop-every", 2*time.Second, "cadence of the move+hard-drop cycle")
	seed := flag.Int64("seed", time.Now().UnixNano(), "RNG seed for the crude move generator")
	mode := flag.String("mode", "teams", "game to create: teams (2v2, three agent seats) or cooperative (2 seats, one agent)")
	teams := flag.Int("teams", config.DefaultTeamCount, "teams mode: how many teams play each other (2-6)")
	extraCols := flag.Int("extra-cols", config.DefaultExtraColumns, "shared-board width: columns every seat beyond the first adds to the standard 10")
	splitPieces := flag.Bool("split-pieces", false, "teams: deal the seven piece types out between the teammates, each seat playing only its own ration")
	bag := flag.String("bag", "", "piece randomizer: the 7-bag (empty, the default), double (two of each type per bag of fourteen) or none (every piece an independent draw)")
	extraRows := flag.Int("extra-rows", config.DefaultExtraRows, "shared-board height: rows every seat beyond the first adds below the standard 20 (0-10)")
	lineGoal := flag.Int("line-goal", 0, "the game's length in lines: the first playfield to clear this many wins (0 = until top out)")
	individual := flag.Bool("individual", false, "cooperative: score every seat on its own (the top score wins) instead of the crew together")
	survival := flag.String("survival", "", "cooperative: the rising floor and its tier — too_easy, super_easy, very_easy, easy, normal or hard (garbage rows rise on a clock that quickens with the level until the crew tops out; no line goal)")
	name := flag.String("name", "", "name the game: the name becomes its ID, so its stream is JETRIS_GAME_<name> (empty = a generated ID)")
	flag.Parse()

	ctx := context.Background()
	rng := rand.New(rand.NewSource(*seed))

	nc, err := nats.Connect(*server)
	if err != nil {
		log.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		log.Fatal(err)
	}

	if err := natspkg.EnsureChatStream(ctx, js); err != nil {
		log.Fatal(err)
	}
	if err := natspkg.EnsureArchiveStream(ctx, js); err != nil {
		log.Fatal(err)
	}
	if err := natspkg.EnsureReplayStream(ctx, js); err != nil {
		log.Fatal(err)
	}
	kv, err := natspkg.EnsureLobbyKV(ctx, js)
	if err != nil {
		log.Fatal(err)
	}

	const playerID = "headless-native"
	lb := lobby.New(js, kv, playerID, "Headless")
	if err := lb.Start(ctx); err != nil {
		log.Fatal(err)
	}
	defer lb.Stop()
	if err := lb.WaitForInitialLoad(ctx); err != nil {
		log.Fatal(err)
	}

	// The agents can take every seat but ours (in teams their limit is
	// per team).
	gameMode, teamCount, teamSize, maxAgents := config.ModeTeams, config.NormalizeTeamCount(*teams), 2, 2
	playerCount := teamCount * teamSize
	if *mode == "cooperative" {
		gameMode, playerCount, teamCount, teamSize, maxAgents = config.ModeCooperative, 2, 0, 0, 1
	}
	scoring := config.ScoringShared
	if *individual {
		scoring = config.ScoringIndividual
	}
	gameID, err := lb.CreateGame(ctx, config.GameSpec{
		Name:         *name,
		Mode:         gameMode,
		PlayerCount:  playerCount,
		TeamCount:    teamCount,
		TeamSize:     teamSize,
		ExtraColumns: *extraCols,
		ExtraRows:    *extraRows,
		LineGoal:     *lineGoal,
		Scoring:      scoring,
		Survival:     config.Survival(*survival),
		MaxAgents:    maxAgents,
		SplitPieces:  *splitPieces,
		Rules:        config.GameRules{NextCount: config.MaxNextCount, Ghost: true, Bag: config.Bag(*bag)},
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("created %s game %s", gameMode, gameID)

	res, err := lb.JoinGame(ctx, gameID, 0)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("joined as playerIdx=%d team=%d slot=%d", res.PlayerIdx, res.Team, res.TeamSlot)

	e := engine.New(lb.GetJS(), gameID, playerID, "", gameMode, engine.ModePlayer, res.PlayerIdx, res.Team, res.TeamSlot)
	e.OnGameFinished = func() {
		archive.ArchiveAndCleanup(context.Background(), js, kv, e, lb, lb.Games()[gameID].Players)
	}
	go func() {
		for u := range e.Updates {
			switch u.Kind {
			case engine.UpdateGameStatus:
				log.Printf("game status: %s", u.GameStatus)
			case engine.UpdateGameOver:
				log.Printf("game over for us: won=%v", u.Won)
			case engine.UpdatePlayerEliminated:
				log.Printf("eliminated: %s", u.EliminatedPlayerID)
			}
		}
	}()
	if err := e.Start(); err != nil {
		log.Fatal(err)
	}
	defer e.Stop()

	if err := lb.SetReady(ctx, gameID, true); err != nil {
		log.Fatal(err)
	}

	// The app's countdown and start, once the roster is full and ready.
	for {
		g, ok := lb.Games()[gameID]
		if ok && len(g.Players) >= g.PlayerCount &&
			!slices.ContainsFunc(g.Players, func(p lobby.PlayerSummary) bool { return !p.Ready }) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	log.Print("all ready; running countdown")
	for i := 3; i >= 0; i-- {
		_, _ = js.Publish(ctx, config.CountdownSubject(gameID), fmt.Appendf(nil, `{"seconds":%d}`, i))
		time.Sleep(700 * time.Millisecond)
	}
	lb.StartGame(ctx, gameID)
	log.Print("game started; playing")

	// Dumb enough for a human's speed, smart enough to fill rows.
	ticker := time.NewTicker(*dropEvery)
	defer ticker.Stop()
	for range ticker.C {
		if _, over := e.GameOutcome(); over {
			break
		}
		if e.Mode() != engine.ModePlayer {
			// Out: the engine watches the rest, and archives if
			// need be.
			continue
		}
		pf := e.Playfield()
		p := pf.ActivePieceForPlayer(e.PlayerIdx())
		if p == nil {
			continue
		}
		target := shallowestColumn(pf, rng)
		steps := target - p.Col
		for range max(steps, -steps) {
			if steps < 0 {
				e.MoveLeft()
			} else {
				e.MoveRight()
			}
			time.Sleep(50 * time.Millisecond)
		}
		if rng.Intn(3) == 0 {
			e.RotateCW()
			time.Sleep(50 * time.Millisecond)
		}
		e.HardDrop()
	}
	log.Print("game over; lingering 20s for archive/teardown")
	time.Sleep(20 * time.Second)
}

// shallowestColumn returns the column with the lowest stack, ties broken at
// random.
func shallowestColumn(pf *game.Playfield, rng *rand.Rand) int {
	best, bestH := 0, pf.Height+1
	for c := range pf.Width {
		h := 0
		for r := range pf.Height {
			cc := pf.Rows[r].Cells[c]
			if cc.Occupied && !cc.Active {
				h = pf.Height - r
				break
			}
		}
		if h < bestH || (h == bestH && rng.Intn(2) == 0) {
			best, bestH = c, h
		}
	}
	return best
}
