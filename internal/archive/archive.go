// Package archive records a finished game on the archive stream and tears down
// its NATS resources (wired as engine.OnGameFinished).
package archive

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
)

// streamDeleteGrace is how long after the finish the game's stream and lobby
// listing are kept, for the other peers to receive the final events.
const streamDeleteGrace = 5 * time.Second

// ArchiveAndCleanup archives a finished game, unless another client got to it
// first (a CAS on the meta). It publishes the record, then copies the replay,
// which can take seconds, and after streamDeleteGrace deletes the game's
// stream, listing and chat and leaves the game. gamePlayers is the roster.
func ArchiveAndCleanup(ctx context.Context, js jetstream.JetStream, kv jetstream.KeyValue, eng *engine.Engine, lb *lobby.Lobby, gamePlayers []lobby.PlayerSummary) {
	finished := time.Now()
	gameID := eng.GameID()
	meta, metaSeq, err := natspkg.FetchGameMeta(ctx, js, gameID)
	if err != nil {
		log.Printf("archive %s: skipping, meta unavailable (stream already deleted?): %v", gameID, err)
		return
	}
	if meta.Status != config.GameStatusFinished {
		log.Printf("archive %s: skipping, meta status is %q (already archived by another instance?)", gameID, meta.Status)
		return
	}
	meta.Status = config.GameStatusArchived
	archiveData, _ := json.Marshal(meta)
	if err := natspkg.PublishMeta(ctx, js, gameID, archiveData, metaSeq); err != nil {
		log.Printf("archive %s: another instance won the archive race: %v", gameID, err)
		return
	}

	// Each player's results: ours from the engine, the others' from their
	// game over, and for a player without one (a survivor, or a game that
	// ended on a line goal) from what the engine folded of their line clears.
	// Score is always a player's own share, on a shared board too.
	playerResults := map[string]config.PlayerResult{
		eng.PlayerID(): {
			PlayerID:   eng.PlayerID(),
			Score:      eng.OwnScore(),
			Level:      eng.AchievedLevel(),
			Lines:      eng.OwnLines(),
			PieceCount: eng.PieceIdx(),
		},
	}
	playerTeams := map[string]int{eng.PlayerID(): eng.TeamIdx()}
	outAt := make(map[string]time.Time) // when the stream got a player's game over
	evtCh, evtCancel, err := natspkg.NewOrderedConsumer(ctx, js, natspkg.OrderedConsumerConfig{
		Stream:        config.GameStream(gameID),
		FilterSubject: config.EventsSubjectFilter(gameID),
	})
	if err == nil {
		// The finish was decided from these events, so they are all on the
		// stream: nothing pending means done. The timeout is for a game
		// without any event.
	drain:
		for {
			select {
			case msg, ok := <-evtCh:
				if !ok {
					break drain
				}
				md, mdErr := msg.Metadata()
				var ev engine.GameEvent
				if json.Unmarshal(msg.Data(), &ev) == nil && ev.Kind == engine.EventGameOver {
					if mdErr == nil {
						outAt[ev.PlayerID] = md.Timestamp
					}
					if _, exists := playerTeams[ev.PlayerID]; !exists {
						playerTeams[ev.PlayerID] = ev.Team
					}
					if _, exists := playerResults[ev.PlayerID]; !exists {
						playerResults[ev.PlayerID] = config.PlayerResult{
							PlayerID:   ev.PlayerID,
							Score:      ev.TotalScore, // ev.Score is the board's
							Level:      ev.Level,
							Lines:      ev.TotalLines,
							PieceCount: ev.PieceCount,
						}
					}
				}
				if mdErr == nil && md.NumPending == 0 {
					break drain
				}
			case <-time.After(time.Second):
				break drain
			}
		}
		evtCancel()
	}
	agentSeats := make(map[string]bool, len(gamePlayers))
	scores, lines := eng.PlayerScores(), eng.PlayerLines()
	for _, p := range gamePlayers {
		playerTeams[p.PlayerID] = p.Team // the roster has the last word
		agentSeats[p.PlayerID] = p.Agent
		if _, exists := playerResults[p.PlayerID]; !exists {
			playerResults[p.PlayerID] = config.PlayerResult{
				PlayerID: p.PlayerID,
				Score:    scores[p.PlayerID],
				Lines:    lines[p.PlayerID],
				Level:    engine.PlayerLevel(lines[p.PlayerID]),
			}
		}
	}

	// The verdict is this engine's, never recomputed: simultaneous top-outs
	// can only be told apart by the order it saw them in. Undecided, whoever
	// it did not see eliminated wins a competitive game, and in teams its own
	// team if it won, or nobody (a draw).
	winners, winningTeam, decided := eng.Winners()
	if !decided && meta.Mode == config.ModeTeams {
		if won, _ := eng.GameOutcome(); won {
			winningTeam = eng.TeamIdx()
		}
	}
	tallies := eng.PlayerStats()
	ended := meta.FinishedAt
	if ended.IsZero() {
		ended = finished
	}
	for id, pr := range playerResults {
		pr.Agent = agentSeats[id]
		st := tallies[id]
		if id == eng.PlayerID() {
			st.Pieces = max(st.Pieces, int(eng.PieceIdx()))
		}
		if pr.PieceCount == 0 {
			pr.PieceCount = uint64(st.Pieces)
		}
		if !meta.StartedAt.IsZero() {
			end := ended
			if at := outAt[id]; !at.IsZero() {
				end = at
			}
			st.PlayedMs = max(end.Sub(meta.StartedAt), 0).Milliseconds()
		}
		pr.Stats = &st
		if meta.Mode == config.ModeTeams {
			pr.Team = playerTeams[id]
		}
		switch {
		case decided:
			pr.Winner = winners[id]
		case meta.Mode == config.ModeTeams:
			pr.Winner = winningTeam >= 0 && pr.Team == winningTeam
		case meta.Mode == config.ModeCompetitive:
			pr.Winner = !eng.IsEliminated(id)
		}
		playerResults[id] = pr
	}

	record := config.ArchiveRecord{
		Version:      config.ArchiveRecordVersion,
		GameID:       gameID,
		Mode:         meta.Mode,
		PlayerCount:  meta.PlayerCount,
		StartedAt:    meta.StartedAt,
		FinishedAt:   meta.FinishedAt,
		Players:      slices.Collect(maps.Values(playerResults)),
		TeamCount:    meta.Teams(),
		TeamSize:     meta.TeamSize,
		TeamNames:    meta.TeamNames,
		ExtraColumns: meta.ExtraColumns,
		ExtraRows:    meta.ExtraRows,
		LineGoal:     meta.LineGoal,
		Scoring:      meta.Scoring,
		Survival:     meta.SurvivalTier(),
		BoardRows:    meta.BoardHeight(),
		WinningTeam:  winningTeam,
		Chat:         gameChatHistory(lb, gameID),
	}
	if meta.Mode == config.ModeCooperative && !meta.IndividualScoring() {
		record.TotalScore = eng.Score()
		record.FinalLevel = eng.AchievedLevel()
	}
	if meta.Mode == config.ModeTeams {
		record.TeamScores = eng.TeamScores()
		record.TeamLevels = eng.TeamLevels()
	}
	record.Boards = buildBoardPictures(ctx, js, meta, record.Players)

	data, _ := json.Marshal(record)
	if _, err := js.Publish(ctx, config.ArchiveSubject, data); err != nil {
		// Without a record the game would be lost: leave its stream to the
		// startup cleanup.
		log.Printf("archive: publish: %v", err)
		return
	}
	maybeArchiveReplay(ctx, js, kv, record)

	select {
	case <-time.After(streamDeleteGrace - time.Since(finished)):
	case <-ctx.Done():
		return
	}
	_ = natspkg.DeleteGameStream(ctx, js, gameID)
	_ = kv.Delete(ctx, config.LobbyGameKey(gameID))
	_ = natspkg.PurgeGameChat(ctx, js, gameID)
	if lb != nil {
		_ = lb.LeaveGame(ctx, gameID)
	}
}

// gameChatHistory returns the end of the game's chat, from the lobby's log.
// The record is all that is left of it after the purge.
func gameChatHistory(lb *lobby.Lobby, gameID string) []config.ChatLine {
	if lb == nil {
		return nil
	}
	var out []config.ChatLine
	for _, m := range lb.ChatLog() {
		if m.GameID == gameID {
			out = append(out, config.ChatLine{
				Name:      m.Name,
				Text:      m.Text,
				Timestamp: m.Timestamp,
				Spectator: m.Spectator,
			})
		}
	}
	return out[max(0, len(out)-config.ArchiveChatCap):]
}

// buildBoardPictures reads the final state of the game's boards off its
// stream: one board for a crew, one per team, or one per player. A board that
// cannot be read is left out.
func buildBoardPictures(ctx context.Context, js jetstream.JetStream, meta config.GameMeta, players []config.PlayerResult) []config.BoardPicture {
	var out []config.BoardPicture
	capture := func(width, height int, label string, idx int, subjectFor func(row, col int) string) {
		pic := config.BoardPicture{Label: label, Idx: idx, Width: width, Height: height - config.VisibleRowStart}
		var err error
		if pic.Cells, err = visibleCells(ctx, js, meta.GameID, width, height, subjectFor); err != nil {
			log.Printf("archive: capture board %q: %v", label, err)
			return
		}
		out = append(out, pic)
	}
	switch meta.Mode {
	case config.ModeCooperative:
		capture(meta.BoardWidth(), meta.BoardHeight(), "", -1,
			func(r, c int) string { return config.CoopCellSubject(meta.GameID, r, c) })
	case config.ModeTeams:
		for t := range meta.Teams() {
			capture(meta.BoardWidth(), meta.BoardHeight(), "Team "+meta.TeamName(t), t,
				func(r, c int) string { return config.TeamCellSubject(meta.GameID, t, r, c) })
		}
	default:
		// In ID order, for stable coloring.
		ids := make([]string, len(players))
		for i, p := range players {
			ids[i] = p.PlayerID
		}
		slices.Sort(ids)
		for i, id := range ids {
			capture(config.StandardWidth, config.StandardHeight, id, i,
				func(r, c int) string { return config.CompetitiveCellSubject(meta.GameID, id, r, c) })
		}
	}
	return out
}

// visibleCells returns a board's non-blank visible cells, row 0 being the
// first visible one.
func visibleCells(ctx context.Context, js jetstream.JetStream, gameID string, width, height int, subjectFor func(row, col int) string) ([]config.BoardCell, error) {
	var subjects []string
	for r := config.VisibleRowStart; r < height; r++ {
		for c := range width {
			subjects = append(subjects, subjectFor(r, c))
		}
	}
	msgs, err := natspkg.FetchPlayfieldState(ctx, js, gameID, subjects)
	if err != nil {
		return nil, err
	}
	var cells []config.BoardCell
	for _, m := range msgs {
		cell, err := game.UnmarshalCell(m.Payload)
		if err != nil || !cell.Occupied && !cell.Active && !cell.Adversarial {
			continue
		}
		cells = append(cells, config.BoardCell{Row: m.Row - config.VisibleRowStart, Col: m.Col, Data: m.Payload})
	}
	return cells, nil
}
