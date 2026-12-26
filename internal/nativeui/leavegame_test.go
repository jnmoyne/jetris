package nativeui

import (
	"image"
	"sync"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
)

// Leaving a game clears a.eng off the UI goroutine, under a.mu, while a frame
// may be taking its snapshot. Run with -race.
func TestSnapshotGameRacesALeave(t *testing.T) {
	a := newTestApp()
	eng := engine.New(nil, "g", "me", "me", config.ModeTeams, engine.ModePlayer, 0, 0, 0)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 20000 {
			a.mu.Lock()
			if a.eng = eng; i%2 == 0 {
				a.eng = nil
			}
			a.mu.Unlock()
		}
	})
	for range 20000 {
		a.snapshotGame(time.Time{})
	}
	wg.Wait()
}

// The KV listing never advances past created/starting during a game, so the
// engine's meta status must be able to release the seat on its own.
func TestReleaseSeatOnLeave(t *testing.T) {
	const me = "me"
	seated := lobby.GameListing{
		GameID:  "g1",
		Status:  config.GameStatusStarting,
		Players: []lobby.PlayerSummary{{PlayerID: me}, {PlayerID: "other"}},
	}

	cases := []struct {
		name       string
		g          lobby.GameListing
		found      bool
		metaStatus config.GameStatus
		want       bool
	}{
		{
			// The archiver has not deleted the listing yet.
			name: "meta finished overrides live-looking listing",
			g:    seated, found: true, metaStatus: config.GameStatusFinished, want: true,
		},
		{
			name: "meta cancelled overrides live-looking listing",
			g:    seated, found: true, metaStatus: config.GameStatusCancelled, want: true,
		},
		{
			name: "listing already deleted",
			g:    lobby.GameListing{}, found: false, metaStatus: config.GameStatusInProgress, want: true,
		},
		{
			name: "listing stamped dead",
			g:    lobby.GameListing{GameID: "g1", Status: config.GameStatusArchived}, found: true,
			metaStatus: config.GameStatusInProgress, want: true,
		},
		{
			name: "not on the roster",
			g: lobby.GameListing{
				GameID:  "g1",
				Status:  config.GameStatusStarting,
				Players: []lobby.PlayerSummary{{PlayerID: "other"}},
			},
			found: true, metaStatus: config.GameStatusInProgress, want: true,
		},
		{
			// So the lobby row shows Rejoin.
			name: "live game keeps the seat",
			g:    seated, found: true, metaStatus: config.GameStatusInProgress, want: false,
		},
		{
			name: "pre-start leave keeps the seat",
			g:    seated, found: true, metaStatus: config.GameStatusStarting, want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := releaseSeatOnLeave(tc.g, tc.found, tc.metaStatus, me); got != tc.want {
				t.Errorf("releaseSeatOnLeave() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The leave dialog keeps presses off the game's bar behind it.
func TestLeaveDialogTakesThePresses(t *testing.T) {
	g := newScreenRig(t, image.Pt(1280, 820), deviceDesktop, liveEngine(t, "leave-scrim", config.ModeCompetitive))
	shown := g.a.hudVisible()
	g.a.confirmLeave = true
	g.frame()
	g.tap(barMenuX(), barCenterY())
	if g.a.hudVisible() != shown {
		t.Error("a press on the menu button went through the leave dialog")
	}
	g.a.confirmLeave = false
	g.frame()
	g.tap(barMenuX(), barCenterY())
	if g.a.hudVisible() == shown {
		t.Error("the menu button did nothing once the dialog closed")
	}
}
