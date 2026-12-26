package lobby

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
)

// Lobby is one player's view of the lobby, kept current by Start's goroutines,
// and their actions in it.
type Lobby struct {
	playerID        string
	name            string
	isAgent         bool
	kv              jetstream.KeyValue
	js              jetstream.JetStream
	Updates         chan LobbyUpdate // lossy pings, see emitUpdate
	mu              sync.RWMutex     // guards the state below, but departed
	players         map[string]PlayerPresence
	games           map[string]GameListing
	abandoned       map[string]bool      // game IDs, as of the last check
	touched         map[string]time.Time // when each game's listing last changed
	archives        []config.ArchiveRecord
	topRanked       map[string]bool // archived game IDs marked TOP 10
	replays         map[string]bool // archived game IDs that have a replay
	pins            map[string]bool // game IDs whose replay is pinned
	replayKick      chan struct{}   // asks for a re-list of the replays
	chatLog         []ChatMessage   // in stream order
	logEntries      []config.LogEntry
	departed        bool // our disconnection is journaled; guarded by presenceMu
	status          PresenceStatus
	currentGameID   string
	presenceMu      sync.Mutex            // serializes presence writes with their state read
	invites         map[string]Invitation // by inviteKey, everyone's
	cancelFn        context.CancelFunc
	initialLoadDone chan struct{}
}

func New(
	js jetstream.JetStream,
	kv jetstream.KeyValue,
	playerID string,
	name string,
) *Lobby {
	return &Lobby{
		playerID: playerID,
		name:     name,
		kv:       kv,
		js:       js,
		// Room for the backlogs replayed before the UI starts draining.
		Updates:         make(chan LobbyUpdate, 256),
		players:         make(map[string]PlayerPresence),
		games:           make(map[string]GameListing),
		abandoned:       make(map[string]bool),
		touched:         make(map[string]time.Time),
		topRanked:       make(map[string]bool),
		replays:         make(map[string]bool),
		pins:            make(map[string]bool),
		replayKick:      make(chan struct{}, 1),
		invites:         make(map[string]Invitation),
		status:          StatusInLobby,
		initialLoadDone: make(chan struct{}),
	}
}

// SetAgent marks this player as an agent. Call before Start.
func (l *Lobby) SetAgent(isAgent bool) {
	l.isAgent = isAgent
}

func (l *Lobby) Players() map[string]PlayerPresence {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return maps.Clone(l.players)
}

func (l *Lobby) Games() map[string]GameListing {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return maps.Clone(l.games)
}

func (l *Lobby) AbandonedGames() map[string]bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return maps.Clone(l.abandoned)
}

// ArchiveFor returns a finished game's record, once the lobby has it.
func (l *Lobby) ArchiveFor(gameID string) (config.ArchiveRecord, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, r := range l.archives {
		if r.GameID == gameID {
			return r, true
		}
	}
	return config.ArchiveRecord{}, false
}

func (l *Lobby) Archives() []config.ArchiveRecord {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.archives)
}

func (l *Lobby) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	l.cancelFn = cancel

	// A presence key already under our name is an earlier session that never
	// deleted it. Clear it, so the others see that one leave and this one
	// arrive rather than a heartbeat.
	if _, err := l.kv.Get(ctx, config.LobbyPlayerKey(l.playerID)); err == nil {
		_ = l.kv.Delete(ctx, config.LobbyPlayerKey(l.playerID))
	}

	go l.runKVWatcher(ctx)
	go l.runLogConsumer(ctx)
	go l.runConnWatch(ctx)
	l.journal(ctx, l.selfEntry(config.LogKindConnected), "")
	go l.runChatConsumer(ctx)
	go l.runArchiveConsumer(ctx)
	go l.runReplayRefresher(ctx)
	go l.runReplayMarkerConsumer(ctx)
	l.kickReplayRefresh()
	go l.runHeartbeat(ctx)
	go l.runAbandonedChecker(ctx)
	l.startEventListener(ctx)

	return nil
}

// startEventListener repaints the UI on other players' lobby events, sooner
// than the KV watcher would. The state itself still comes from the KV.
func (l *Lobby) startEventListener(ctx context.Context) {
	conn := l.js.Conn()
	if conn == nil {
		return
	}
	sub, err := conn.Subscribe(config.LobbyEventsFilter, func(msg *nats.Msg) {
		var ev LobbyEvent
		if err := json.Unmarshal(msg.Data, &ev); err != nil {
			return
		}
		if ev.PlayerID == l.playerID {
			return
		}
		switch ev.Kind {
		case EventGameCreated, EventGameJoined, EventGameLeft:
			l.emitUpdate(LobbyUpdateGames)
			// Joining or leaving changes a player's availability too.
			l.emitUpdate(LobbyUpdatePlayers)
		case EventInviteSent, EventInviteRetracted, EventInviteDeclined:
			l.emitUpdate(LobbyUpdateInvite)
		}
	})
	if err != nil {
		log.Printf("lobby event listener: %v", err)
		return
	}
	context.AfterFunc(ctx, func() { _ = sub.Unsubscribe() })
}

// publishEvent sends a lobby event, best effort. targetID and team are for
// invite events.
func (l *Lobby) publishEvent(kind, gameID, targetID string, team int) {
	conn := l.js.Conn()
	if conn == nil {
		return
	}
	data, _ := json.Marshal(LobbyEvent{
		Kind:     kind,
		GameID:   gameID,
		PlayerID: l.playerID,
		TargetID: targetID,
		Team:     team,
		Time:     time.Now(),
	})
	_ = conn.Publish(config.LobbyEventSubject(kind), data)
}

// WaitForInitialLoad blocks until the KV's existing entries are read.
func (l *Lobby) WaitForInitialLoad(ctx context.Context) error {
	select {
	case <-l.initialLoadDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Lobby) Stop() {
	if l.cancelFn != nil {
		l.cancelFn()
	}
}

func (l *Lobby) runKVWatcher(ctx context.Context) {
	watcher, err := l.kv.WatchAll(ctx)
	if err != nil {
		log.Printf("KV watcher error: %v", err)
		return
	}
	defer func() { _ = watcher.Stop() }()

	for {
		select {
		case <-ctx.Done():
			return
		case entry, ok := <-watcher.Updates():
			if !ok {
				return
			}
			if entry == nil {
				// Sent once, after the initial values.
				close(l.initialLoadDone)
				continue
			}
			l.handleKVUpdate(entry)
		}
	}
}

func (l *Lobby) handleKVUpdate(entry jetstream.KeyValueEntry) {
	switch kind, id, _ := strings.Cut(entry.Key(), "."); kind {
	case "players":
		l.handlePlayerUpdate(id, entry)
	case "games":
		l.handleGameUpdate(id, entry)
	case "invites":
		l.handleInviteUpdate(id, entry)
	case "pins":
		l.handlePinUpdate(id, entry)
	}
}

func (l *Lobby) handlePinUpdate(gameID string, entry jetstream.KeyValueEntry) {
	l.mu.Lock()
	if entry.Operation() == jetstream.KeyValuePut {
		l.pins[gameID] = true
	} else {
		delete(l.pins, gameID)
	}
	l.mu.Unlock()
	l.emitUpdate(LobbyUpdateArchive)
}

// IsPinned reports whether a game's replay is kept until unpinned.
func (l *Lobby) IsPinned(gameID string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.pins[gameID]
}

// PinReplay pins a game's replay in this player's name. IsPinned follows once
// the watcher delivers it.
func (l *Lobby) PinReplay(ctx context.Context, gameID string) error {
	return natspkg.PinReplay(ctx, l.kv, gameID, l.name)
}

func (l *Lobby) UnpinReplay(ctx context.Context, gameID string) error {
	return natspkg.UnpinReplay(ctx, l.kv, gameID)
}

func (l *Lobby) handlePlayerUpdate(playerID string, entry jetstream.KeyValueEntry) {
	var p PlayerPresence
	put := entry.Operation() == jetstream.KeyValuePut
	if put && json.Unmarshal(entry.Value(), &p) != nil {
		return
	}
	l.mu.Lock()
	prev, known := l.players[playerID]
	if put {
		l.players[playerID] = p
	} else {
		delete(l.players, playerID)
	}
	l.mu.Unlock()
	l.emitUpdate(LobbyUpdatePlayers)

	// Tell the chat of arrivals and departures: not of who was already here,
	// except ourselves, nor of agents.
	loaded := false
	select {
	case <-l.initialLoadDone:
		loaded = true
	default:
	}
	self := playerID == l.playerID
	switch {
	case put && !known && self:
		l.systemChat("You joined the lobby as " + p.Name)
	case put && !known && loaded && !p.Agent:
		l.systemChat(p.Name + " joined the lobby")
	case !put && known && loaded && !self && !prev.Agent:
		l.systemChat(prev.Name + " left the lobby")
		// A purge is the server expiring the key: that client never journaled
		// its departure, so every lobby does, under one message ID.
		if entry.Operation() == jetstream.KeyValuePurge {
			e := config.LogEntry{Kind: config.LogKindDisconnected, PlayerID: prev.PlayerID, Name: prev.Name}
			go l.journal(context.Background(), e, fmt.Sprintf("expired-%s-%d", playerID, entry.Revision()))
		}
	}
}

func (l *Lobby) handleGameUpdate(gameID string, entry jetstream.KeyValueEntry) {
	var g GameListing
	put := entry.Operation() == jetstream.KeyValuePut
	if put && json.Unmarshal(entry.Value(), &g) != nil {
		return
	}
	l.mu.Lock()
	if put {
		l.games[gameID] = g
		l.touched[gameID] = entry.Created()
	} else {
		delete(l.games, gameID)
		delete(l.abandoned, gameID)
		delete(l.touched, gameID)
	}

	// Only the archiving client leaves a finished game by LeaveGame: when ours
	// dies, reset our presence here or it stays "in game".
	heal := (!put || isOver(g.Status)) && l.currentGameID == gameID && l.status != StatusInLobby
	if heal {
		l.status = StatusInLobby
		l.currentGameID = ""
	}
	l.mu.Unlock()

	if heal {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		l.publishPresence(ctx)
		cancel()
	}

	l.emitUpdate(LobbyUpdateGames)
}

// hasStarted reports a game in progress or over.
func hasStarted(s config.GameStatus) bool {
	return s != config.GameStatusCreated && s != config.GameStatusStarting
}

func isOver(s config.GameStatus) bool {
	return s == config.GameStatusFinished || s == config.GameStatusArchived || s == config.GameStatusCancelled
}

const chatLogCap = 200

// runChatConsumer reads the lobby's chat and every game's; the UI filters.
func (l *Lobby) runChatConsumer(ctx context.Context) {
	l.consume(ctx, "chat", natspkg.OrderedConsumerConfig{Stream: config.ChatStream}, func(msg jetstream.Msg) {
		var cm ChatMessage
		if err := json.Unmarshal(msg.Data(), &cm); err != nil {
			return
		}
		cm.GameID = config.GameIDFromChatSubject(msg.Subject())
		l.addChat(cm)
	})
}

// consume passes an ordered consumer's messages to handle until ctx ends.
func (l *Lobby) consume(ctx context.Context, name string, cfg natspkg.OrderedConsumerConfig, handle func(jetstream.Msg)) {
	ch, cancel, err := natspkg.NewOrderedConsumer(ctx, l.js, cfg)
	if err != nil {
		log.Printf("%s consumer error: %v", name, err)
		return
	}
	defer cancel()
	for msg := range ch {
		handle(msg)
	}
}

func (l *Lobby) addChat(cm ChatMessage) {
	l.mu.Lock()
	l.chatLog = appendCapped(l.chatLog, cm, chatLogCap)
	l.mu.Unlock()
	l.emitUpdate(LobbyUpdateChat)
}

func (l *Lobby) systemChat(text string) {
	l.addChat(ChatMessage{Text: text, Timestamp: time.Now(), System: true})
}

// appendCapped appends v to s, dropping the oldest past limit.
func appendCapped[T any](s []T, v T, limit int) []T {
	s = append(s, v)
	return s[max(len(s)-limit, 0):]
}

// ChatLog returns a snapshot of the latest lobby and game chat.
func (l *Lobby) ChatLog() []ChatMessage {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.chatLog)
}

func (l *Lobby) runArchiveConsumer(ctx context.Context) {
	l.consume(ctx, "archive", natspkg.OrderedConsumerConfig{
		Stream:        config.ArchiveStream,
		FilterSubject: config.ArchiveSubject,
	}, func(msg jetstream.Msg) {
		var rec config.ArchiveRecord
		if err := json.Unmarshal(msg.Data(), &rec); err != nil {
			return
		}
		rec.Normalize() // for a record from before the 1-based levels
		l.mu.Lock()
		l.archives = append(l.archives, rec)
		l.topRanked = config.ReplayTopRankedCut(l.archives)
		l.mu.Unlock()
		l.emitUpdate(LobbyUpdateArchive)
	})
}

// IsTopRanked reports whether the history marks a game TOP 10, by
// config.ReplayTopRankedCut.
func (l *Lobby) IsTopRanked(gameID string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.topRanked[gameID]
}

func (l *Lobby) HasReplay(gameID string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.replays[gameID]
}

// runReplayMarkerConsumer follows the copy-complete markers of the replays. An
// archiver publishes one after purging the replays the game displaced, so each
// adds a replay and asks for a re-list, which drops the displaced.
func (l *Lobby) runReplayMarkerConsumer(ctx context.Context) {
	l.consume(ctx, "replay marker", natspkg.OrderedConsumerConfig{
		Stream:        config.ReplayStream,
		FilterSubject: config.ReplayMarkerFilter,
	}, func(msg jetstream.Msg) {
		id := config.GameIDFromReplayMarker(msg.Subject())
		if id == "" {
			return
		}
		l.mu.Lock()
		l.replays[id] = true
		l.mu.Unlock()
		l.emitUpdate(LobbyUpdateArchive)
		l.kickReplayRefresh()
	})
}

func (l *Lobby) kickReplayRefresh() {
	select {
	case l.replayKick <- struct{}{}:
	default:
	}
}

// runReplayRefresher re-lists the replays on every kick. The delay makes one
// listing of the start-up burst of markers, and tolerates an archiver that
// purges after its marker.
func (l *Lobby) runReplayRefresher(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.replayKick:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
		select {
		case <-l.replayKick: // one that came during the delay
		default:
		}
		ids, err := natspkg.ListReplayGameIDs(ctx, l.js)
		if err != nil {
			log.Printf("replay listing: %v", err)
			continue
		}
		fresh := make(map[string]bool, len(ids))
		for _, id := range ids {
			fresh[id] = true
		}
		l.mu.Lock()
		changed := !maps.Equal(fresh, l.replays)
		l.replays = fresh
		l.mu.Unlock()
		if changed {
			l.emitUpdate(LobbyUpdateArchive)
		}
	}
}

// runAbandonedChecker flags the abandoned games, which the lobby offers to
// delete.
func (l *Lobby) runAbandonedChecker(ctx context.Context) {
	ticker := time.NewTicker(config.AbandonedCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.checkAbandoned(ctx)
		}
	}
}

func (l *Lobby) checkAbandoned(ctx context.Context) {
	now := time.Now()
	fresh := make(map[string]bool)
	for id, g := range l.Games() {
		if l.isAbandoned(ctx, g, now) {
			fresh[id] = true
		}
	}

	l.mu.Lock()
	changed := !maps.Equal(fresh, l.abandoned)
	l.abandoned = fresh
	l.mu.Unlock()

	if changed {
		l.emitUpdate(LobbyUpdateGames)
	}
}

// isAbandoned applies the abandonment rules: an unstarted game by its age, a
// started one by its stream's silence — at once when the stream is gone — and
// an open game, started or not, by the time since anything happened to it.
func (l *Lobby) isAbandoned(ctx context.Context, g GameListing, now time.Time) bool {
	switch g.Status {
	case config.GameStatusCreated, config.GameStatusStarting:
		if !g.InviteOnly {
			return now.Sub(l.lastActivity(g, time.Time{})) > config.AbandonedOpenTimeout
		}
		return now.Sub(g.CreatedAt) > config.AbandonedUnstartedTimeout
	case config.GameStatusInProgress:
		s, err := l.js.Stream(ctx, config.GameStream(g.GameID))
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			return true
		}
		if err != nil {
			return false // can't tell
		}
		played := s.CachedInfo().State.LastTime
		if !g.InviteOnly {
			return now.Sub(l.lastActivity(g, played)) > config.AbandonedOpenTimeout
		}
		return now.Sub(played) > config.AbandonedIdleTimeout
	}
	return false
}

func (l *Lobby) IsAbandoned(ctx context.Context, g GameListing) bool {
	return l.isAbandoned(ctx, g, time.Now())
}

// lastActivity is the latest of the game's creation, its listing's last change
// and played, its stream's last message.
func (l *Lobby) lastActivity(g GameListing, played time.Time) time.Time {
	l.mu.RLock()
	touched := l.touched[g.GameID]
	l.mu.RUnlock()
	return slices.MaxFunc([]time.Time{g.CreatedAt, touched, played}, time.Time.Compare)
}

// DeleteGame removes a game's stream, chat and listing.
func (l *Lobby) DeleteGame(ctx context.Context, gameID string) error {
	if err := natspkg.DeleteGameStream(ctx, l.js, gameID); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return err
	}
	if err := natspkg.PurgeGameChat(ctx, l.js, gameID); err != nil {
		log.Printf("delete game %s: purge chat: %v", gameID, err)
	}
	if err := l.kv.Delete(ctx, config.LobbyGameKey(gameID)); err != nil {
		return err
	}
	l.mu.Lock()
	delete(l.abandoned, gameID)
	l.mu.Unlock()
	return nil
}

// emitUpdate pings the UI, or drops the ping when it is not draining: the UI
// re-reads the snapshots, so that only delays a repaint.
func (l *Lobby) emitUpdate(kind LobbyUpdateKind) {
	select {
	case l.Updates <- LobbyUpdate{Kind: kind}:
	default:
	}
}

// CreateGame creates a game — stream, meta, listing — and returns its ID: the
// spec's name, made legal, or a generated one. The name of another game is
// refused with ErrGameNameTaken, a reserved one with ErrGameNameReserved.
func (l *Lobby) CreateGame(ctx context.Context, spec config.GameSpec) (string, error) {
	spec = spec.Normalized()

	gameID := spec.Name
	if gameID == "" {
		gameID = uuid.NewString()
	} else {
		if config.GameNameReserved(gameID) {
			return "", fmt.Errorf("%w: %s", ErrGameNameReserved, gameID)
		}
		// An archived game may still be listed with its stream gone, which
		// nothing below would catch.
		if _, err := l.kv.Get(ctx, config.LobbyGameKey(gameID)); err == nil {
			return "", fmt.Errorf("%w: %s", ErrGameNameTaken, gameID)
		}
	}
	// Never reconfigures a stream already there: an identical one passes, and
	// the meta below decides.
	err := natspkg.CreateGameStream(ctx, l.js, gameID)
	if errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return "", fmt.Errorf("%w: %s", ErrGameNameTaken, gameID)
	} else if err != nil {
		return "", err
	}

	meta := spec.Meta(gameID, l.playerID, uint64(time.Now().UnixNano()), time.Now())
	data, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	// The claim on the name: the meta lands only on a stream without one.
	err = natspkg.PublishMeta(ctx, l.js, gameID, data, 0)
	if errors.Is(err, natspkg.ErrCASFailure) {
		return "", fmt.Errorf("%w: %s", ErrGameNameTaken, gameID)
	} else if err != nil {
		return "", err
	}

	listing := GameListing{
		GameID:             gameID,
		Mode:               spec.Mode,
		Status:             config.GameStatusCreated,
		PlayerCount:        spec.PlayerCount,
		TeamCount:          spec.TeamCount,
		TeamSize:           spec.TeamSize,
		TeamNames:          spec.TeamNames,
		ExtraColumns:       spec.ExtraColumns,
		MaxAgents:          spec.MaxAgents,
		AgentsPauseAlone:   spec.AgentsPauseAlone,
		NextCount:          spec.Rules.NextCount,
		NoGhost:            !spec.Rules.Ghost,
		Hold:               spec.Rules.Hold,
		GarbageHoles:       spec.Rules.GarbageHoles,
		RandomGarbageHoles: spec.Rules.RandomGarbageHoles,
		GuidelineGarbage:   spec.Rules.GuidelineGarbage,
		SplitPieces:        spec.SplitPieces,
		Bag:                spec.Rules.Bag,
		ShowHeadroom:       spec.Rules.ShowHeadroom,
		ExtraRows:          spec.ExtraRows,
		LineGoal:           spec.LineGoal,
		Scoring:            spec.Scoring,
		Survival:           spec.Survival,
		InviteOnly:         spec.InviteOnly,
		CreatorID:          l.playerID,
		CreatedAt:          meta.CreatedAt,
	}
	listingData, _ := json.Marshal(listing)
	if _, err := l.kv.Put(ctx, config.LobbyGameKey(gameID), listingData); err != nil {
		return "", err
	}

	l.publishEvent(EventGameCreated, gameID, "", 0)
	e := l.selfEntry(config.LogKindGameCreated)
	e.GameID, e.Mode, e.PlayerCount = gameID, spec.Mode, spec.PlayerCount
	l.journal(ctx, e, "")
	return gameID, nil
}

// Refusals by CreateGame, JoinGame and UnjoinGame.
var (
	ErrGameNameTaken    = errors.New("a game by that name already exists")
	ErrGameNameReserved = errors.New("that name is reserved") // the lobby's own channels use it
	ErrTeamFull         = errors.New("team is full")
	ErrAgentsNotAllowed = errors.New("game does not allow agent players")
	ErrAgentSlotsFull   = errors.New("game's agent seats are already taken") // the team's, in teams mode
	ErrNotInvited       = errors.New("game is invite-only")
	ErrGameFull         = errors.New("game is full")
	ErrGameStarted      = errors.New("game has already started")
	ErrGameOver         = errors.New("game is over") // though still listed
)

// JoinResult is a player's place in a game, see PlayerSummary.
type JoinResult struct {
	PlayerIdx int // the seat
	Team      int
	TeamSlot  int
}

// JoinGame takes a seat in a game — on the given team in teams mode — or
// returns the one already held. Every check is made inside the CAS loop, so
// concurrent joins cannot overfill a game, a team or the agent seats.
func (l *Lobby) JoinGame(ctx context.Context, gameID string, team int) (JoinResult, error) {
	var me PlayerSummary
	var full bool
	joined, err := l.editListing(ctx, gameID, func(g *GameListing) (bool, error) {
		// A finished open game's listing says in progress until archived: only
		// the meta tells.
		if g.Dynamic() && g.Status == config.GameStatusInProgress {
			if meta, _, err := natspkg.FetchGameMeta(ctx, l.js, gameID); err == nil && isOver(meta.Status) {
				return false, ErrGameOver
			}
		}

		var already bool
		if me, already = g.SeatOf(l.playerID); already {
			return false, nil
		}

		// An invitation also stands in for the agent policy.
		invited := g.InviteOnly && l.playerID != g.CreatorID
		if invited && !l.invited(ctx, gameID) {
			return false, ErrNotInvited
		}

		if l.isAgent && !invited {
			if g.MaxAgents <= 0 {
				return false, ErrAgentsNotAllowed
			}
			if !g.AgentSeatFree(team) {
				return false, ErrAgentSlotsFull
			}
		}

		if g.rosterFrozen() {
			return false, ErrGameStarted
		}

		if g.Mode == config.ModeTeams && (team < 0 || team >= g.Teams()) {
			return false, fmt.Errorf("invalid team %d", team)
		}
		seat, slot, ok := g.FreeSeat(team)
		if !ok {
			if g.Mode == config.ModeTeams && len(g.Players) < g.PlayerCount {
				return false, ErrTeamFull
			}
			return false, ErrGameFull
		}
		me = PlayerSummary{PlayerID: l.playerID, Name: l.name, Agent: l.isAgent, Seat: seat}
		if g.Mode == config.ModeTeams {
			me.Team, me.TeamSlot = team, slot
		}
		g.Players = append(g.NormalizedSeats(), me)

		// A full invite game is starting; an open one starts on its players'
		// readiness instead, see ToggleReady.
		full = len(g.Players) >= g.PlayerCount && !g.Dynamic() && g.Status == config.GameStatusCreated
		if full {
			g.Status = config.GameStatusStarting
		}
		return true, nil
	})
	if err != nil {
		return JoinResult{}, err
	}

	if joined {
		// After the CAS, so the roster and the listing agree.
		rosterData, _ := json.Marshal(me)
		if _, err := l.js.Publish(ctx, config.RosterSubject(gameID, l.playerID), rosterData); err != nil {
			return JoinResult{}, err
		}
		if full {
			go l.transitionGameStatus(context.Background(), gameID, config.GameStatusStarting)
		}
		l.publishEvent(EventGameJoined, gameID, "", 0)
	}

	l.setPresence(ctx, StatusInGame, gameID)

	l.consumeInvite(ctx, gameID)

	return JoinResult{PlayerIdx: me.Seat, Team: me.Team, TeamSlot: me.TeamSlot}, nil
}

// fetchListing reads a game's listing from the KV, with its revision.
func (l *Lobby) fetchListing(ctx context.Context, gameID string) (GameListing, uint64, error) {
	var g GameListing
	entry, err := l.kv.Get(ctx, config.LobbyGameKey(gameID))
	if err != nil {
		return g, 0, err
	}
	err = json.Unmarshal(entry.Value(), &g)
	return g, entry.Revision(), err
}

// editListing changes a game's listing in a CAS loop, edit running again on the
// fresh listing after a lost race, and reports whether it was written: edit
// returning false or an error writes nothing.
func (l *Lobby) editListing(ctx context.Context, gameID string, edit func(*GameListing) (bool, error)) (bool, error) {
	for {
		g, rev, err := l.fetchListing(ctx, gameID)
		if err != nil {
			return false, err
		}
		if write, err := edit(&g); err != nil || !write {
			return false, err
		}
		data, _ := json.Marshal(g)
		if _, err := l.kv.Update(ctx, config.LobbyGameKey(gameID), data, rev); err == nil {
			return true, nil
		}
	}
}

// LeaveGame goes back to the lobby, keeping the seat: see UnjoinGame.
func (l *Lobby) LeaveGame(ctx context.Context, gameID string) error {
	l.setPresence(ctx, StatusInLobby, "")
	return nil
}

func (l *Lobby) setPresence(ctx context.Context, status PresenceStatus, gameID string) {
	l.mu.Lock()
	l.status = status
	l.currentGameID = gameID
	l.mu.Unlock()
	l.publishPresence(ctx)
}

// UnjoinGame leaves a game and frees the seat: before the start, or at any time
// in an open game. A game starting that no longer may goes back to created. A
// player leaving a running game must vacate their falling piece first
// (engine.VacateOwnPiece).
func (l *Lobby) UnjoinGame(ctx context.Context, gameID string) error {
	left, err := l.editListing(ctx, gameID, func(g *GameListing) (bool, error) {
		if g.rosterFrozen() {
			return false, ErrGameStarted
		}
		// The meta starts first, the listing follows. The check is not atomic
		// with the CAS: an unjoin at the very start can still slip through.
		if !g.Dynamic() {
			if meta, _, err := natspkg.FetchGameMeta(ctx, l.js, gameID); err == nil && hasStarted(meta.Status) {
				return false, ErrGameStarted
			}
		}
		i := g.indexOf(l.playerID)
		if i < 0 {
			return false, nil
		}
		g.Players = slices.Delete(g.NormalizedSeats(), i, i+1)
		if g.Status == config.GameStatusStarting && !g.ReadyToStart() {
			g.Status = config.GameStatusCreated
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	if left {
		// Or late joiners would discover a ghost opponent.
		if err := natspkg.PurgeRosterEntry(ctx, l.js, gameID, l.playerID); err != nil {
			log.Printf("unjoin: purge roster entry: %v", err)
		}
		l.publishEvent(EventGameLeft, gameID, "", 0)
	}
	return l.LeaveGame(ctx, gameID)
}

type ToggleReadyResult struct {
	AllReady bool // this client was elected to run the countdown
	Players  []PlayerSummary
	MyReady  bool
}

// ToggleReady flips the player's ready state, if the game has not started.
func (l *Lobby) ToggleReady(ctx context.Context, gameID string) (ToggleReadyResult, error) {
	var res ToggleReadyResult
	_, err := l.editListing(ctx, gameID, func(g *GameListing) (bool, error) {
		res = ToggleReadyResult{}
		if g.Status == config.GameStatusInProgress {
			return false, nil
		}
		if i := g.indexOf(l.playerID); i >= 0 {
			g.Players[i].Ready = !g.Players[i].Ready
			res.MyReady = g.Players[i].Ready
		}
		res.Players = g.Players

		// The toggle that completes an invite game's table runs the countdown.
		// In an open game more players can ready up during it: the write that
		// moves the listing to starting is the one elected.
		if g.ReadyToStart() {
			if !g.Dynamic() {
				res.AllReady = true
			} else if g.Status == config.GameStatusCreated {
				g.Status = config.GameStatusStarting
				res.AllReady = true
			}
		}
		return true, nil
	})
	return res, err
}

// SetReady sets the player's ready state, if seated in a game not in progress.
func (l *Lobby) SetReady(ctx context.Context, gameID string, ready bool) error {
	_, err := l.editListing(ctx, gameID, func(g *GameListing) (bool, error) {
		i := g.indexOf(l.playerID)
		if g.Status == config.GameStatusInProgress || i < 0 || g.Players[i].Ready == ready {
			return false, nil
		}
		g.Players[i].Ready = ready
		return true, nil
	})
	return err
}

// StartGame moves the game to in progress, in the background.
func (l *Lobby) StartGame(ctx context.Context, gameID string) {
	go l.transitionGameStatus(context.Background(), gameID, config.GameStatusInProgress)
}

func (l *Lobby) SendChat(ctx context.Context, text string) error {
	return l.publishChat(ctx, config.LobbyChatSubject, text, false)
}

func (l *Lobby) SendGameChat(ctx context.Context, gameID, text string, spectator bool) error {
	return l.publishChat(ctx, config.GameChatSubject(gameID), text, spectator)
}

func (l *Lobby) publishChat(ctx context.Context, subject, text string, spectator bool) error {
	msg := ChatMessage{
		PlayerID:  l.playerID,
		Name:      l.name,
		Text:      text,
		Timestamp: time.Now(),
		Spectator: spectator,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = l.js.Publish(ctx, subject, data)
	return err
}

func (l *Lobby) transitionGameStatus(ctx context.Context, gameID string, status config.GameStatus) {
	// Other meta writers can win the CAS; without a retry the game would
	// never start.
	for range 5 {
		meta, metaSeq, err := natspkg.FetchGameMeta(ctx, l.js, gameID)
		if err != nil {
			return
		}
		// A fast game can finish before its start lands: never revive it.
		if isOver(meta.Status) || meta.Status == status {
			return
		}
		meta.Status = status
		if status == config.GameStatusInProgress {
			meta.StartedAt = time.Now()
		}
		data, _ := json.Marshal(meta)
		if err := natspkg.PublishMeta(ctx, l.js, gameID, data, metaSeq); err == nil {
			if status == config.GameStatusInProgress {
				// The one peer whose transition landed journals it and
				// mirrors it onto the listing.
				e := l.selfEntry(config.LogKindGameStarted)
				e.GameID, e.Mode, e.PlayerCount = gameID, meta.Mode, meta.PlayerCount
				l.journal(ctx, e, "")
				l.setListingStatus(ctx, gameID, status)
			}
			return
		}
	}
	log.Printf("transition game %s to %s: gave up after CAS conflicts", gameID, status)
}

func (l *Lobby) PlayerID() string {
	return l.playerID
}

func (l *Lobby) PlayerName() string {
	return l.name
}

func (l *Lobby) GetJS() jetstream.JetStream {
	return l.js
}

// setListingStatus mirrors the meta's status onto the listing, unless that has
// started already.
func (l *Lobby) setListingStatus(ctx context.Context, gameID string, status config.GameStatus) {
	written, err := l.editListing(ctx, gameID, func(g *GameListing) (bool, error) {
		if g.Started() {
			return false, nil
		}
		g.Status = status
		return true, nil
	})
	if err == nil && written {
		l.emitUpdate(LobbyUpdateGames)
	}
}
