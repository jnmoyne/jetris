package nativeui

// The spectator's live ending: the outcome resolved from what a spectator's
// engine knows, the provisional rank, the prize piece ladder, and the reveal
// rendering on every spectated mode.

import (
	"image"
	"testing"
	"time"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	"jetris/internal/render"
)

func outOf(ids ...string) func(string) bool {
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	return func(id string) bool { return set[id] }
}

func TestSpectatorVerdict(t *testing.T) {
	trio := []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice"}, {PlayerID: "bob", Name: "bob"}, {PlayerID: "carol", Name: "carol"}}
	// Competitive: undecided with one of three out; decided once all but one
	// are out (the survivor wins); everyone out at once is a draw.
	if d, _, _ := spectatorVerdict(config.ModeCompetitive, trio, outOf("bob"), false, 0); d {
		t.Error("competitive: one of three out resolved as decided")
	}
	d, w, team := spectatorVerdict(config.ModeCompetitive, trio, outOf("bob", "carol"), false, 0)
	if !d || !w["alice"] || len(w) != 1 || team != -1 {
		t.Errorf("competitive: two of three out → decided %v winners %v team %d, want alice alone", d, w, team)
	}
	if d, w, _ := spectatorVerdict(config.ModeCompetitive, trio, outOf("alice", "bob", "carol"), false, 0); !d || len(w) != 0 {
		t.Errorf("competitive: all out → decided %v winners %v, want a decided draw", d, w)
	}
	// Teams: decided once a team is fully out — the other team's members win.
	teams := []lobby.PlayerSummary{{PlayerID: "alice", Team: 0}, {PlayerID: "bob", Team: 0}, {PlayerID: "carol", Team: 1}, {PlayerID: "dave", Team: 1}}
	if d, _, _ := spectatorVerdict(config.ModeTeams, teams, outOf("alice", "carol"), false, 2); d {
		t.Error("teams: one out per team resolved as decided")
	}
	d, w, team = spectatorVerdict(config.ModeTeams, teams, outOf("alice", "bob"), false, 2)
	if !d || team != 1 || !w["carol"] || !w["dave"] || len(w) != 2 {
		t.Errorf("teams: team A out → decided %v team %d winners %v, want team B's members", d, team, w)
	}
	if d, w, team := spectatorVerdict(config.ModeTeams, teams, outOf("alice", "bob", "carol", "dave"), false, 2); !d || team != -1 || len(w) != 0 {
		t.Errorf("teams: both out → decided %v team %d winners %v, want a decided draw", d, team, w)
	}
	// Three teams: one team falling decides nothing — the survivors play on
	// until only one is left standing.
	trioTeams := []lobby.PlayerSummary{
		{PlayerID: "alice", Team: 0}, {PlayerID: "bob", Team: 1}, {PlayerID: "carol", Team: 2},
	}
	if d, _, _ := spectatorVerdict(config.ModeTeams, trioTeams, outOf("alice"), false, 3); d {
		t.Error("three teams: one of three out resolved as decided")
	}
	d, w, team = spectatorVerdict(config.ModeTeams, trioTeams, outOf("alice", "carol"), false, 3)
	if !d || team != 1 || !w["bob"] || len(w) != 1 {
		t.Errorf("three teams: A and C out → decided %v team %d winners %v, want team B", d, team, w)
	}
	if d, w, team := spectatorVerdict(config.ModeTeams, trioTeams, outOf("alice", "bob", "carol"), false, 3); !d || team != -1 || len(w) != 0 {
		t.Errorf("three teams: all out → decided %v team %d winners %v, want a decided draw", d, team, w)
	}
	// Co-op: the shared game over decides, and the crew shares the board.
	if d, _, _ := spectatorVerdict(config.ModeCooperative, trio, outOf(), false, 0); d {
		t.Error("co-op: resolved as decided before the game over")
	}
	if d, w, team := spectatorVerdict(config.ModeCooperative, trio, outOf(), true, 0); !d || len(w) != 3 || team != -1 {
		t.Errorf("co-op game over → decided %v winners %v team %d, want the whole crew", d, w, team)
	}
}

func TestLiveVerdictAndBanner(t *testing.T) {
	duo := []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice"}, {PlayerID: "bob", Name: "bob"}}
	cases := []struct {
		gmode   config.GameMode
		winners map[string]bool
		team    int
		score   int
		want    string
	}{
		{config.ModeCompetitive, map[string]bool{"alice": true}, -1, 0, "ALICE WINS!"},
		{config.ModeCompetitive, map[string]bool{"alice": true, "bob": true}, -1, 0, "ALICE & BOB WIN!"},
		{config.ModeCompetitive, nil, -1, 0, "DRAW"},
		{config.ModeTeams, nil, 1, 0, "TEAM B WINS!"},
		{config.ModeTeams, nil, -1, 0, "DRAW"},
		{config.ModeCooperative, nil, -1, 5200, "FINAL SCORE 5200"},
	}
	for _, tc := range cases {
		if got := liveVerdict(tc.gmode, false, nil, duo, tc.winners, tc.team, tc.score); got != tc.want {
			t.Errorf("liveVerdict(%v, %v, %d, %d) = %q, want %q", tc.gmode, tc.winners, tc.team, tc.score, got, tc.want)
		}
	}
	for gmode, want := range map[config.GameMode]string{config.ModeCompetitive: "WINNER", config.ModeTeams: "WINNERS", config.ModeCooperative: "GAME OVER"} {
		if got := liveBanner(gmode, false); got != want {
			t.Errorf("liveBanner(%v) = %q, want %q", gmode, got, want)
		}
	}
}

// A player's own screen resolves the outcome from the engine's verdict: the
// competitive winner alone, the whole winning team (an early-eliminated
// member included, once the win reaches them), the co-op crew at the shared
// game over — and nothing on a beaten player's screen, or while a
// topped-out teams player waits for their team.
func TestPlayerVerdict(t *testing.T) {
	trio := []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice"}, {PlayerID: "bob", Name: "bob"}, {PlayerID: "carol", Name: "carol"}}
	if d, w, team := playerVerdict(config.ModeCompetitive, gameView{players: trio, gameOver: true, won: true}, "alice", 0); !d || !w["alice"] || len(w) != 1 || team != -1 {
		t.Errorf("competitive win → decided %v winners %v team %d, want alice alone", d, w, team)
	}
	for _, view := range []gameView{{players: trio}, {players: trio, gameOver: true}, {players: trio, won: true}} {
		if d, w, _ := playerVerdict(config.ModeCompetitive, view, "alice", 0); d || len(w) != 0 {
			t.Errorf("competitive %+v → decided %v winners %v, want nothing", view, d, w)
		}
	}
	teams := []lobby.PlayerSummary{{PlayerID: "alice", Team: 0}, {PlayerID: "bob", Team: 0}, {PlayerID: "carol", Team: 1}, {PlayerID: "dave", Team: 1}}
	d, w, team := playerVerdict(config.ModeTeams, gameView{players: teams, gameOver: true, won: true}, "carol", 1)
	if !d || team != 1 || !w["carol"] || !w["dave"] || len(w) != 2 {
		t.Errorf("teams win → decided %v team %d winners %v, want team B's members", d, team, w)
	}
	if d, w, _ := playerVerdict(config.ModeTeams, gameView{players: teams, gameOver: true, status: string(config.GameStatusInProgress)}, "carol", 1); d || len(w) != 0 {
		t.Errorf("teams, out while the team plays on → decided %v winners %v, want nothing yet", d, w)
	}
	if d, _, _ := playerVerdict(config.ModeTeams, gameView{players: teams, gameOver: true}, "alice", 0); d {
		t.Error("teams loss resolved as decided")
	}
	if d, w, team := playerVerdict(config.ModeCooperative, gameView{players: trio, gameOver: true}, "alice", 0); !d || len(w) != 3 || team != -1 {
		t.Errorf("co-op game over → decided %v winners %v team %d, want the whole crew", d, w, team)
	}
	if d, _, _ := playerVerdict(config.ModeCooperative, gameView{players: trio}, "alice", 0); d {
		t.Error("co-op resolved as decided before the game over")
	}
}

// The provisional record ranks like the archive's will: the same headline
// score, bucket (agent seats) and winners.
func TestLiveRecordRanksLikeTheArchive(t *testing.T) {
	now := time.Now()
	roster := []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Agent: true}, {PlayerID: "bob", Name: "bob", Team: 1}}
	eng := engine.New(nil, "g1", "spec", "", config.ModeCompetitive, engine.ModeSpectator, 0, 0, 0)
	oc := liveOutcome{decided: true, winners: map[string]bool{"alice": true}, winTeam: -1, scores: map[string]int{"alice": 4200, "bob": 3100}}
	rec := liveRecord(eng, gameView{players: roster}, oc, config.ModeCompetitive, now)
	if rec.GameID != "g1" || rec.HeadlineScore() != 4200 || !rec.HasAgents() || len(rec.Players) != 2 {
		t.Errorf("competitive provisional record = %+v, want g1, headline 4200, agent seats, two players", rec)
	}
	for _, p := range rec.Players {
		if p.Winner != (p.PlayerID == "alice") || p.Score != oc.scores[p.PlayerID] {
			t.Errorf("player %+v: winner/score do not match the outcome", p)
		}
	}
	teamsOC := liveOutcome{decided: true, winTeam: 1, winners: map[string]bool{"bob": true}}
	rec = liveRecord(eng, gameView{players: roster, teamScores: []int{3100, 4200}}, teamsOC, config.ModeTeams, now)
	if rec.HeadlineScore() != 4200 || rec.WinningTeam != 1 || len(rec.TeamScores) != config.DefaultTeamCount {
		t.Errorf("teams provisional record = %+v, want headline 4200, team B", rec)
	}
	rec = liveRecord(eng, gameView{players: roster, score: 5200}, liveOutcome{decided: true, winTeam: -1}, config.ModeCooperative, now)
	if rec.HeadlineScore() != 5200 || rec.TotalScore != 5200 {
		t.Errorf("co-op provisional record = %+v, want the shared total", rec)
	}
	// The record ranks in its own bucket only, like the archive record will.
	others := []config.ArchiveRecord{
		{GameID: "h1", Mode: config.ModeCompetitive, Players: []config.PlayerResult{{PlayerID: "x", Score: 9000}}},              // all-human: another bucket
		{GameID: "a1", Mode: config.ModeCompetitive, Players: []config.PlayerResult{{PlayerID: "x", Score: 5000, Agent: true}}}, // beats it
		{GameID: "a2", Mode: config.ModeCompetitive, Players: []config.PlayerResult{{PlayerID: "x", Score: 1000, Agent: true}}},
	}
	rec = liveRecord(eng, gameView{players: roster}, oc, config.ModeCompetitive, now)
	if rank, of := config.ReplayRank(others, rec); rank != 2 || of != 3 {
		t.Errorf("provisional rank = %d of %d, want 2 of 3 (the mixed bucket)", rank, of)
	}
}

// The prize piece follows the internet's worst-to-best ladder down the ranks.
func TestPrizePieceLadder(t *testing.T) {
	want := map[int]game.PieceType{1: game.PieceI, 2: game.PieceT, 3: game.PieceL, 4: game.PieceJ, 6: game.PieceJ,
		7: game.PieceO, 10: game.PieceO, 11: game.PieceS, 20: game.PieceS, 21: game.PieceZ, 99: game.PieceZ}
	for rank, pt := range want {
		if got := prizePiece(rank); got != pt {
			t.Errorf("rank %d: piece %v, want %v", rank, got, pt)
		}
	}
	if fx := newWinnerFX(time.Now(), 1, 5, "WINNER"); fx.piece != game.PieceI || fx.tier != tierLegendary {
		t.Errorf("winnerFX for #1 = %+v, want the I piece on a legendary cup", fx)
	}
}

// A spectated co-op game: nothing until the shared game over; then the
// decision is stamped once (the show's clock holds across frames), the crew
// wins, and — with no lobby to rank against — the game stands alone. A
// co-op player's own screen resolves the crew's game over the same way. The
// finished screens render.
func TestResolveOutcomeStampsTheDecision(t *testing.T) {
	a := newTestApp()
	eng := engine.New(nil, "g1", "spec", "", config.ModeCooperative, engine.ModeSpectator, 0, 0, 0)
	roster := []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice"}, {PlayerID: "bob", Name: "bob"}}
	a.eng, a.gamePlayers, a.screen = eng, roster, screenGame
	t0 := time.Now()
	if oc := a.resolveOutcome(eng, a.snapshotGame(t0), config.ModeCooperative, t0); oc.decided {
		t.Fatalf("undecided co-op resolved as %+v", oc)
	}
	a.mu.Lock()
	a.gameOver, a.score = true, 5200
	a.mu.Unlock()
	oc := a.resolveOutcome(eng, a.snapshotGame(t0), config.ModeCooperative, t0)
	if !oc.decided || !oc.at.Equal(t0) || oc.banner != "GAME OVER" || oc.verdict != "FINAL SCORE 5200" || len(oc.winners) != 2 || oc.rank != 1 || oc.of != 1 {
		t.Fatalf("decided co-op = %+v, want GAME OVER at t0, the crew winning, #1 of 1", oc)
	}
	if later := a.resolveOutcome(eng, a.snapshotGame(t0.Add(5*time.Second)), config.ModeCooperative, t0.Add(5*time.Second)); !later.at.Equal(t0) {
		t.Errorf("the show's clock moved: %v, want %v", later.at, t0)
	}
	for _, at := range []time.Duration{0, 200 * time.Millisecond, 3 * time.Second, time.Minute} {
		renderAt(t, a, t0.Add(at))
	}

	p := newTestApp()
	peng := engine.New(nil, "g1", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
	p.eng, p.gamePlayers, p.screen = peng, roster, screenGame
	if oc := p.resolveOutcome(peng, p.snapshotGame(t0), config.ModeCooperative, t0); oc.decided {
		t.Fatalf("a co-op player's screen resolved an outcome before the game over: %+v", oc)
	}
	p.mu.Lock()
	p.gameOver, p.score = true, 5200
	p.mu.Unlock()
	if oc := p.resolveOutcome(peng, p.snapshotGame(t0), config.ModeCooperative, t0); !oc.decided || !oc.at.Equal(t0) || oc.banner != "GAME OVER" || len(oc.winners) != 2 || oc.rank != 1 {
		t.Fatalf("a co-op player's decided screen = %+v, want the crew's GAME OVER at t0, #1", oc)
	}
	for _, at := range []time.Duration{0, 200 * time.Millisecond, 3 * time.Second, time.Minute} {
		renderAt(t, p, t0.Add(at))
	}
}

// A winning player's own screen: the engine's win (competitive, and teams —
// for a member topped out earlier too) resolves the outcome, stamped on the
// frame it first showed, with the fireworks up the board wears the crown on
// top of them (crownBoardOnTop), and every frame of the show renders; a
// beaten player's screen resolves nothing.
func TestWinningPlayerScreenWearsTheCrown(t *testing.T) {
	t0 := time.Now()
	cases := []struct {
		name   string
		gmode  config.GameMode
		team   int
		roster []lobby.PlayerSummary
		banner string
		wins   []string
	}{
		{"competitive", config.ModeCompetitive, 0,
			[]lobby.PlayerSummary{{PlayerID: "alice", Name: "alice"}, {PlayerID: "bob", Name: "bob"}}, "WINNER", []string{"alice"}},
		{"teams", config.ModeTeams, 1,
			[]lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Team: 1}, {PlayerID: "bob", Name: "bob", Team: 0},
				{PlayerID: "carol", Name: "carol", Team: 1}, {PlayerID: "dave", Name: "dave", Team: 0}}, "WINNERS", []string{"alice", "carol"}},
	}
	for _, tc := range cases {
		a := newTestApp()
		eng := engine.New(nil, "g1", "alice", "bob", tc.gmode, engine.ModePlayer, 0, tc.team, 0)
		a.eng, a.gamePlayers, a.screen = eng, tc.roster, screenGame
		a.mu.Lock()
		a.gameOver = true // topped out: a loss so far
		a.mu.Unlock()
		if oc := a.resolveOutcome(eng, a.snapshotGame(t0), tc.gmode, t0); oc.decided {
			t.Fatalf("%s: a beaten player's screen resolved %+v", tc.name, oc)
		}
		renderAt(t, a, t0)
		a.mu.Lock()
		a.won, a.fireworks = true, newFireworksShow(t0) // the win lands (teams: re-emitted to the topped-out member)
		a.mu.Unlock()
		oc := a.resolveOutcome(eng, a.snapshotGame(t0), tc.gmode, t0)
		if !oc.decided || !oc.at.Equal(t0) || oc.banner != tc.banner || oc.rank != 1 || oc.of != 1 || len(oc.winners) != len(tc.wins) {
			t.Fatalf("%s: the winner's screen resolved %+v, want %s at t0, #1 of 1, winners %v", tc.name, oc, tc.banner, tc.wins)
		}
		for _, id := range tc.wins {
			if !oc.wins(id) {
				t.Errorf("%s: %s is not on the winning side of %+v", tc.name, id, oc)
			}
		}
		if tc.gmode == config.ModeTeams && oc.winTeam != tc.team {
			t.Errorf("%s: winning team %d, want %d", tc.name, oc.winTeam, tc.team)
		}
		for _, at := range []time.Duration{0, 200 * time.Millisecond, 3 * time.Second, time.Minute} {
			renderAt(t, a, t0.Add(at)) // the crown over the fireworks, every phase of the show
		}
		if later := a.resolveOutcome(eng, a.snapshotGame(t0.Add(time.Minute)), tc.gmode, t0.Add(time.Minute)); !later.at.Equal(t0) {
			t.Errorf("%s: the show's clock moved: %v, want %v", tc.name, later.at, t0)
		}
	}
}

// The competitive and teams reveals render — the boards strip, the legend
// and the result box — from a decided outcome (the strip's boards read
// "Loading…" without a stream, which still runs the label and result paths).
func TestSpectatorRevealRenders(t *testing.T) {
	roster := []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Team: 0}, {PlayerID: "bob", Name: "bob", Team: 1, Agent: true}}
	now := time.Now()
	for _, gmode := range []config.GameMode{config.ModeCompetitive, config.ModeTeams} {
		for _, oc := range []liveOutcome{
			{decided: true, winners: map[string]bool{"alice": true}, winTeam: 0, scores: map[string]int{"alice": 4200, "bob": 3100}, banner: "WINNER", verdict: "ALICE WINS!", at: now.Add(-3 * time.Second), rank: 1, of: 12},
			{decided: true, winners: map[string]bool{}, winTeam: -1, banner: "WINNER", verdict: "DRAW", at: now, rank: 30, of: 40},
		} {
			a := newTestApp()
			eng := engine.New(nil, "g1", "spec", "", gmode, engine.ModeSpectator, 0, 0, 0)
			a.eng, a.gamePlayers, a.screen = eng, roster, screenGame
			view := a.snapshotGame(now)
			view.outcome = oc
			var ops op.Ops
			gtx := layout.Context{Ops: &ops, Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(1200, 820)), Now: now}
			if d := a.gameBoardArea(gtx, eng, view, engine.ModeSpectator, gmode); d.Size.X == 0 {
				t.Errorf("%v board area laid out nothing", gmode)
			}
			if d := a.legend(gtx, eng, view, gmode); d.Size.Y == 0 {
				t.Errorf("%v legend laid out nothing", gmode)
			}
			if d := a.spectatorResultBox(gtx, view, oc, gmode); d.Size.Y == 0 {
				t.Errorf("%v result box laid out nothing", gmode)
			}
		}
	}
}

// teamScoreLine writes every team's live score and level on one line, the
// reader's own team leading and the rest in index order — and answers 0 for a
// team whose totals have not arrived yet rather than running off the end.
func TestTeamScoreLine(t *testing.T) {
	view := gameView{teamScores: []int{10, 20, 30}, teamLevels: []int{1, 2, 3}}
	for _, tc := range []struct {
		first int
		want  string
	}{
		{-1, "TEAM A 10 (lvl 1) · TEAM B 20 (lvl 2) · TEAM C 30 (lvl 3)"},
		{0, "TEAM A 10 (lvl 1) · TEAM B 20 (lvl 2) · TEAM C 30 (lvl 3)"},
		{2, "TEAM C 30 (lvl 3) · TEAM A 10 (lvl 1) · TEAM B 20 (lvl 2)"},
	} {
		if got := teamScoreLine(view, tc.first); got != tc.want {
			t.Errorf("teamScoreLine(first=%d) = %q, want %q", tc.first, got, tc.want)
		}
	}
	// Before the first stats update the slices are empty: no line, no panic.
	if got := teamScoreLine(gameView{}, 0); got != "" {
		t.Errorf("teamScoreLine with no totals = %q, want empty", got)
	}
}

// The engine's own verdict (engine.Winners — a board scored per seat, a
// line goal, an emptied roster) settles the reveal: on a spectator's screen
// outright, on a player's only once they have won (a beaten player's screen
// still reveals nothing), and the verdict names the winners like a
// competitive game's.
func TestVerdictFromEngineWinners(t *testing.T) {
	a := newTestApp()
	now := time.Now()
	roster := []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice"}, {PlayerID: "bob", Name: "bob"}}

	spec := engine.New(nil, "g1", "watcher", "", config.ModeCooperative, engine.ModeSpectator, 0, 0, 0)
	if oc := a.resolveOutcome(spec, gameView{players: roster}, config.ModeCooperative, now); oc.decided {
		t.Fatal("an undecided game revealed an outcome")
	}
	spec.SetIndividualScoringForTest(true)
	spec.DecideOutcomeForTest(map[string]bool{"bob": true}, -1)
	oc := a.resolveOutcome(spec, gameView{players: roster, gameOver: true}, config.ModeCooperative, now)
	if !oc.decided || !oc.winners["bob"] || oc.winners["alice"] || oc.winTeam != -1 {
		t.Fatalf("spectator outcome = %+v, want bob alone", oc)
	}
	if oc.verdict != "BOB WINS!" || oc.banner != "WINNER" {
		t.Errorf("verdict %q banner %q, want BOB WINS! / WINNER", oc.verdict, oc.banner)
	}

	// A beaten player's screen: nothing; a winner's: the same verdict.
	a = newTestApp()
	alice := engine.New(nil, "g1", "alice", "", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
	alice.SetIndividualScoringForTest(true)
	alice.DecideOutcomeForTest(map[string]bool{"bob": true}, -1)
	if oc := a.resolveOutcome(alice, gameView{players: roster, gameOver: true, won: false}, config.ModeCooperative, now); oc.decided {
		t.Fatalf("a beaten player's screen revealed %+v", oc)
	}
	bob := engine.New(nil, "g1", "bob", "", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
	bob.SetIndividualScoringForTest(true)
	bob.DecideOutcomeForTest(map[string]bool{"bob": true}, -1)
	if oc := a.resolveOutcome(bob, gameView{players: roster, gameOver: true, won: true}, config.ModeCooperative, now); !oc.decided || !oc.winners["bob"] {
		t.Fatalf("the winner's screen revealed %+v", oc)
	}

	// The provisional record of a board scored per seat carries the scoring
	// and no shared total, so it ranks in its own bucket.
	rec := liveRecord(bob, gameView{players: roster, score: 900}, liveOutcome{decided: true, winTeam: -1, winners: map[string]bool{"bob": true}, scores: map[string]int{"bob": 900, "alice": 400}}, config.ModeCooperative, now)
	if rec.Scoring != config.ScoringIndividual || rec.TotalScore != 0 || rec.HeadlineScore() != 900 {
		t.Errorf("individual provisional record = %+v", rec)
	}
	if rec.SameReplayBucket(config.ArchiveRecord{Mode: config.ModeCooperative}) {
		t.Error("an individual record ranks against shared co-op runs")
	}
}

// The legend ranks a board scored per seat best first, the swatch colour
// still keyed by the seat.
func TestLegendOrderBySeatScore(t *testing.T) {
	roster := []lobby.PlayerSummary{{PlayerID: "a", Name: "a"}, {PlayerID: "b", Name: "b"}, {PlayerID: "c", Name: "c"}}
	rows := legendOrder(roster, nil)
	for i, r := range rows {
		if r.idx != i {
			t.Fatalf("roster order broken: %+v", rows)
		}
	}
	rows = legendOrder(roster, map[string]int{"a": 10, "b": 30, "c": 30})
	if rows[0].p.PlayerID != "b" || rows[0].idx != 1 || rows[1].p.PlayerID != "c" || rows[2].p.PlayerID != "a" {
		t.Fatalf("ranked order = %+v, want b, c, a with their seats", rows)
	}
	if got := rankingLine(roster, map[string]int{"a": 50, "b": 30, "c": 30}); got != "a 50 · b 30 · c 30" {
		t.Errorf("rankingLine = %q", got)
	}
	// Scored per seat: competitive, or the crew's board scored individually.
	for _, tc := range []struct {
		gmode      config.GameMode
		individual bool
		want       bool
	}{
		{config.ModeCompetitive, false, true}, {config.ModeCompetitive, true, true},
		{config.ModeCooperative, true, true}, {config.ModeCooperative, false, false},
		{config.ModeTeams, false, false}, {config.ModeTeams, true, false},
	} {
		if got := perSeatScored(tc.gmode, tc.individual); got != tc.want {
			t.Errorf("perSeatScored(%v, %v) = %v, want %v", tc.gmode, tc.individual, got, tc.want)
		}
	}
}

// A spectator's team board names who is on it: the team's members with their
// own points, in their piece colours (the roster index), left to right as
// they spawn (the team slot), a member who topped out muted and marked.
func TestTeamMembers(t *testing.T) {
	roster := []lobby.PlayerSummary{
		{PlayerID: "a", Name: "alice", Team: 0, TeamSlot: 1},
		{PlayerID: "b", Name: "bob", Team: 1, TeamSlot: 0, Agent: true},
		{PlayerID: "c", Name: "carol", Team: 0, TeamSlot: 0},
		{PlayerID: "d", Name: "dave", Team: 1, TeamSlot: 1},
	}
	scores := map[string]int{"a": 300, "b": 120, "c": 40}
	out := func(id string) bool { return id == "d" }

	got := teamMembers(roster, scores, out, 0)
	if len(got) != 2 || got[0].text != "carol 40" || got[1].text != "alice 300" {
		t.Fatalf("team A = %+v, want carol then alice, by slot", got)
	}
	if got[0].col != render.PlayerColorRGBA(2) || got[1].col != render.PlayerColorRGBA(0) {
		t.Errorf("team A colours %v %v, want the roster indices' (2, 0)", got[0].col, got[1].col)
	}
	got = teamMembers(roster, scores, out, 1)
	if len(got) != 2 || got[0].text != agentName("bob", true)+" 120" || got[1].text != "dave 0 (out)" {
		t.Fatalf("team B = %+v", got)
	}
	if got[1].col != colMuted {
		t.Errorf("a member who is out: colour %v, want muted", got[1].col)
	}
	if got := teamMembers(roster, scores, nil, 2); len(got) != 0 {
		t.Errorf("a team nobody is on lists %+v", got)
	}
}

// The members' line is laid out over the board, wraps where the board is too
// narrow for it, and the boards give it the room: a spectator's team boards
// with a roster stand a line lower than without one.
func TestSpectatorTeamBoardsListTheMembers(t *testing.T) {
	now := time.Now()
	roster := []lobby.PlayerSummary{
		{PlayerID: "a", Name: "golang-mk2-66b0-hard", Team: 0, TeamSlot: 0, Agent: true},
		{PlayerID: "b", Name: "golang-mk2-8f1c-hard", Team: 0, TeamSlot: 1, Agent: true},
		{PlayerID: "c", Name: "golang-mk1-9d5c-hard", Team: 1, TeamSlot: 0, Agent: true},
		{PlayerID: "d", Name: "golang-mk1-0a2e-hard", Team: 1, TeamSlot: 1, Agent: true},
	}
	layoutH := func(players []lobby.PlayerSummary, size image.Point) int {
		a := newTestApp()
		eng := engine.New(nil, "g1", "spec", "", config.ModeTeams, engine.ModeSpectator, 0, 0, 0)
		a.eng, a.gamePlayers, a.screen = eng, players, screenGame
		view := a.snapshotGame(now)
		var ops op.Ops
		gtx := layout.Context{Ops: &ops, Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Constraints{Max: size}, Now: now}
		return a.spectatorTeamBoards(gtx, eng, view).Size.Y
	}
	// A window the boards do not fill top to bottom: the roster adds its line.
	wide := image.Pt(2400, 400)
	bare, listed := layoutH(nil, wide), layoutH(roster, wide)
	if listed <= bare {
		t.Errorf("team boards with a roster are %d px tall, %d without: the members' line is not there", listed, bare)
	}

	a := newTestApp()
	var ops op.Ops
	gtx := layout.Context{Ops: &ops, Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Constraints{Max: image.Pt(2000, 800)}, Now: now}
	var members []layout.Widget
	for _, m := range teamMembers(roster, nil, nil, 0) {
		members = append(members, a.body(m.text, m.col))
	}
	one := rosterLines(gtx, members, 2000, 12)
	two := rosterLines(gtx, members, one.Size.X-1, 12)
	if one.Size.Y == 0 || two.Size.Y <= one.Size.Y {
		t.Errorf("the members' line: %d px tall on a wide board, %d on one too narrow for it — want it wrapped", one.Size.Y, two.Size.Y)
	}
	if two.Size.X > one.Size.X-1 {
		t.Errorf("wrapped, the members take %d px across a board of %d", two.Size.X, one.Size.X-1)
	}
	if d := rosterLines(gtx, nil, 2000, 12); d.Size != (image.Point{}) {
		t.Errorf("no members: laid out %v", d.Size)
	}
}
