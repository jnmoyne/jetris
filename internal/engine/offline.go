package engine

import (
	"jetris/internal/config"
	"jetris/internal/game"
	"jetris/internal/rng"
)

// OfflineGame is a game to show that nobody is playing.
type OfflineGame struct {
	GameID, PlayerID string
	Mode             config.GameMode
	// The board with its active piece, config.TotalRows high.
	Board *game.Playfield
	Rules config.GameRules
	// The piece sequence of the NEXT well.
	Seed uint64
	// nil: empty hold slot
	Held *game.PieceType
}

// Offline builds an engine with no transport for the How to play tour. It is never
// started; every accessor a screen calls answers as in a live one-seat game.
func Offline(g OfflineGame) *Engine {
	e := New(nil, g.GameID, g.PlayerID, "", g.Mode, ModePlayer, 0, 0, 0)
	if g.Board != nil {
		e.playfield = g.Board
		e.ackedField = e.playfield
	}
	e.visibleRowStart = config.VisibleRowStart
	e.playerCount = 1
	rules := g.Rules.Normalized(g.Mode, config.SurvivalNone)
	e.nextCount = rules.NextCount
	e.noGhost = !rules.Ghost
	e.showHeadroom = rules.ShowHeadroom
	e.hold = rules.Hold
	e.bag = rules.Bag
	e.seq.Store(rng.NewBag(g.Seed, nil, e.bag))
	if g.Held != nil {
		e.heldPiece, e.hasHeld = *g.Held, true
	}
	return e
}
