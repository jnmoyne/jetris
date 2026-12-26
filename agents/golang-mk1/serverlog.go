package main

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// The server log (the GUI's config.LogStream), shown in the lobby's SERVER LOG
// tab. Agents are not journaled; the one entry an agent writes is the start of
// a game whose countdown it ran. The stream config must equal the GUI's:
// whoever reaches a server first creates it.
const (
	logStream          = "JETRIS_LOG"
	logSubjectPrefix   = "jetris.log."
	logMaxAge          = 100 * 24 * time.Hour
	logDuplicateWindow = 2 * time.Minute

	logGameStarted = "game.started"
)

func (a *Agent) ensureLogStream(ctx context.Context) error {
	_, err := a.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       logStream,
		Subjects:   []string{logSubjectPrefix + ">"},
		Storage:    jetstream.FileStorage,
		Replicas:   1,
		MaxAge:     logMaxAge,
		Duplicates: logDuplicateWindow,
	})
	return err
}

// journal appends a game entry to the server log, best effort.
func (a *Agent) journal(ctx context.Context, kind, gameID string, mode, players int) {
	e := map[string]any{"kind": kind, "player_id": a.name, "name": a.name, "agent": true, "time": nowRFC(),
		"game_id": gameID, "mode": mode, "player_count": players}
	b, _ := json.Marshal(e)
	if _, err := a.js.Publish(ctx, logSubjectPrefix+kind, b); err != nil {
		log.Printf("server log %s: %v", kind, err)
	}
}
