package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	mrand "math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/natscontext"
)

// Protocol constants (jetris-agent-guide.md §4, gameplays §2/§7).
const (
	codename        = "golang-mk2"
	lobbyBucket     = "JETRIS_LOBBY"
	archiveStream   = "JETRIS_ARCHIVE"
	archiveSubject  = "jetris.archive"
	chatStream      = "JETRIS_CHAT"
	modeCompetitive = 1
	headroom        = 4 // hidden spawn rows 0..3
	presenceEvery   = 5 * time.Second
	presenceTTL     = 5 * time.Minute // per message: a crashed peer's entry deletes itself (config.PresenceTTL)
	inviteTTL       = 120 * time.Second
)

// Atomic-batch publish headers (guide §4.3).
const (
	hBatchID     = "Nats-Batch-Id"
	hBatchSeq    = "Nats-Batch-Sequence"
	hBatchCommit = "Nats-Batch-Commit"
	hExpectLast  = "Nats-Expected-Last-Subject-Sequence"
	hExpectSubj  = "Nats-Expected-Last-Subject-Sequence-Subject" // makes hExpectLast's expectation THIS subject's, not the message's own
)

// connChoice is how to reach the NATS server: a server URL wins over a context,
// and no context name means the selected one.
type connChoice struct {
	server   string
	context  string
	user     string
	password string
}

// hosting is the --create configuration; createGame clamps it to the legal
// ranges.
type hosting struct {
	gameName   string // the game's ID, cut by gameName; "" = a generated UUID
	mode       int
	players    int    // per TEAM in teams mode
	teams      int    // teams mode only
	extraCols  int    // shared boards: columns per seat after the first
	maxAgents  int    // agent seats, on each team in teams mode; <=0 = all
	next       int    // revealed upcoming pieces
	holes      int    // per garbage row; 0 = solid, permanent rows
	random     bool   // every garbage row draws its own hole columns
	guideline  bool   // the Guideline attack table
	hold       bool   // the hold queue; this agent never holds
	split      bool   // deal the seven types out between a playfield's seats
	bag        string // "" (the 7-bag), "double" or "none"
	extraRows  int    // shared boards: rows per seat after the first
	lineGoal   int
	single     bool   // cooperative: score every seat on its own
	survival   string // cooperative: the rising floor's tier; "" = no floor
	pauseAlone bool   // an agent left alone waits for company
	seed       uint64 // used when seedSet, else the clock's
	seedSet    bool
	hostOnly   bool // create the game but take no seat (a benchmark's neutral host)
}

type Agent struct {
	conn       connChoice
	name       string
	difficulty string
	tn         tuning
	pub        int // pubPessimistic or pubOptimistic (pipeline.go)
	joinID     string
	inviteTeam int // the team the current invitation names (-1 = none)
	host       *hosting
	wait       time.Duration // max wait for a joined game to start before un-joining
	once       bool
	autoJoin   bool
	coordinate bool   // claims on the blackboard (blackboard.go)
	trace      bool   // log every piece's lifecycle (Game.trace)
	softDrop   bool   // never hard-drop (Game.execute)
	well       string // "auto", "on" or "off" (Game.wellWanted)

	nc       *nats.Conn
	js       jetstream.JetStream
	bucket   string // lobbyBucket, or a private one under test
	kv       jetstream.KeyValue
	bbBucket string             // blackboardBucket, or a private one under test
	bb       jetstream.KeyValue // nil when there is none

	mu       sync.Mutex
	listings map[string]obj // by game ID, like invites
	invites  map[string]obj
	streams  map[string]jetstream.Stream

	stateMu        sync.Mutex
	presenceStatus int
	currentGame    string
	game           *Game // the game being played, nil between games (under stateMu)

	rng      *mrand.Rand
	stopCh   chan struct{}
	stopOnce sync.Once
	connErr  error // why nats.go closed the connection for good (under stateMu)
}

func newAgent(conn connChoice, stem, difficulty, joinID string, once, autoJoin bool, host *hosting, wait time.Duration, pub int) (*Agent, error) {
	name := fmt.Sprintf("%s-%s-%s", stem, randID(4), difficulty)
	if len(name) > 32 {
		return nil, fmt.Errorf("agent name %q exceeds 32 characters", name)
	}
	var seed [32]byte
	_, _ = rand.Read(seed[:])
	return &Agent{
		conn: conn, name: name, difficulty: difficulty, tn: difficultyTuning(difficulty), pub: pub,
		joinID: joinID, host: host, wait: wait, once: once, autoJoin: autoJoin,
		bucket: lobbyBucket, bbBucket: blackboardBucket,
		listings: map[string]obj{}, invites: map[string]obj{}, streams: map[string]jetstream.Stream{},
		rng:    mrand.New(mrand.NewChaCha8(seed)),
		stopCh: make(chan struct{}),
	}, nil
}

func (a *Agent) stop() { a.stopOnce.Do(func() { close(a.stopCh) }) }
func (a *Agent) stopping() bool {
	select {
	case <-a.stopCh:
		return true
	default:
		return false
	}
}

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func gameStreamName(id string) string { return "JETRIS_GAME_" + id }
func metaSubject(id string) string    { return "jetris.game." + id + ".meta" }

func (a *Agent) stream(ctx context.Context, gameID string) (jetstream.Stream, error) {
	a.mu.Lock()
	s := a.streams[gameID]
	a.mu.Unlock()
	if s != nil {
		return s, nil
	}
	s, err := a.js.Stream(ctx, gameStreamName(gameID))
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.streams[gameID] = s
	a.mu.Unlock()
	return s, nil
}

// ---- connection & lobby ----

func (a *Agent) connect(ctx context.Context) error {
	var (
		nc       *nats.Conn
		jsDomain string
		err      error
	)
	// Reconnect forever: nats.go's default gives up after 60 attempts and
	// closes every subscription, which leaves a resident agent useless.
	opts := []nats.Option{
		nats.Name(a.name),
		nats.MaxReconnects(-1),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil && !a.stopping() {
				log.Printf("nats: disconnected (%v); reconnecting in the background", err)
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			log.Printf("nats: reconnected to %s", nc.ConnectedUrl())
		}),
		nats.ErrorHandler(func(nc *nats.Conn, sub *nats.Subscription, err error) {
			// The lobby watcher raises this every few seconds of an outage;
			// nats.go rebuilds its consumer once reconnected.
			if errors.Is(err, nats.ErrConsumerNotActive) && !nc.IsConnected() {
				return
			}
			if sub != nil {
				log.Printf("%v (subscription on %q)", err, sub.Subject)
			} else {
				log.Print(err)
			}
		}),
		nats.ClosedHandler(func(nc *nats.Conn) {
			// With unlimited reconnects nats.go only closes on a fatal error
			// (an authorization failure, say): stop, and let run report it.
			if a.stopping() {
				return
			}
			err := nc.LastError()
			if err == nil {
				err = nats.ErrConnectionClosed
			}
			a.stateMu.Lock()
			a.connErr = err
			a.stateMu.Unlock()
			a.stop()
		}),
	}
	if a.conn.server != "" {
		if a.conn.user != "" {
			opts = append(opts, nats.UserInfo(a.conn.user, a.conn.password))
		}
		nc, err = nats.Connect(a.conn.server, opts...)
	} else {
		// NATS CLI contexts: credentials, TLS and JS domain included.
		var settings natscontext.Settings
		nc, settings, err = natscontext.Connect(a.conn.context, opts...)
		jsDomain = settings.JSDomain
	}
	if err != nil {
		if a.conn.server == "" {
			return fmt.Errorf("connect via NATS context %q: %w (pass --server or --context)", a.conn.context, err)
		}
		return err
	}
	a.nc = nc
	if jsDomain != "" {
		a.js, err = jetstream.NewWithDomain(nc, jsDomain)
	} else {
		a.js, err = jetstream.New(nc)
	}
	if err != nil {
		return err
	}
	if a.kv, err = a.ensureLobbyBucket(ctx); err != nil {
		return err
	}
	if _, err := a.js.Stream(ctx, archiveStream); err != nil {
		if _, err := a.js.CreateStream(ctx, jetstream.StreamConfig{
			Name: archiveStream, Subjects: []string{archiveSubject}, Storage: jetstream.FileStorage}); err != nil {
			return err
		}
	}
	if err := a.ensureLogStream(ctx); err != nil {
		return err
	}
	if err := a.ensureReplayStream(ctx); err != nil {
		return err
	}
	if a.coordinate {
		// A server that cannot give claims their TTL leaves the agent playing
		// uncoordinated.
		kv, err := a.ensureBlackboard(ctx)
		if err != nil {
			log.Printf("blackboard %s: %v — playing uncoordinated", a.bbBucket, err)
			a.coordinate = false
		} else {
			a.bb = kv
		}
	}
	return nil
}

// ensureLobbyBucket creates or updates the lobby bucket as the game does.
// LimitMarkerTTL allows per-message TTLs, and makes an expiry emit a delete
// marker that watchers see.
func (a *Agent) ensureLobbyBucket(ctx context.Context) (jetstream.KeyValue, error) {
	return a.js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: a.bucket, Storage: jetstream.FileStorage, LimitMarkerTTL: presenceTTL})
}

func (a *Agent) publishPresence(ctx context.Context) error {
	a.stateMu.Lock()
	status, game := a.presenceStatus, a.currentGame
	a.stateMu.Unlock()
	p := map[string]any{"player_id": a.name, "name": a.name, "status": status, "agent": true, "last_seen": nowRFC()}
	if game != "" {
		p["game_id"] = game
	}
	b, _ := json.Marshal(p)
	// Straight to the KV subject: the KV client's Put drops TTL headers.
	_, err := a.js.Publish(ctx, "$KV."+a.bucket+".players."+a.name, b, jetstream.WithMsgTTL(presenceTTL))
	return err
}

func (a *Agent) setPresence(status int, game string) {
	a.stateMu.Lock()
	a.presenceStatus, a.currentGame = status, game
	a.stateMu.Unlock()
}

func (a *Agent) presenceLoop(ctx context.Context) {
	t := time.NewTicker(presenceEvery)
	defer t.Stop()
	for {
		// While reconnecting a publish could only sit out its ack timeout.
		if a.nc.IsConnected() {
			if err := a.publishPresence(ctx); err != nil {
				log.Printf("presence: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-a.stopCh:
			return
		case <-t.C:
		}
	}
}

// lobbyWatch mirrors the game listings and our invitations into memory for the
// life of the agent. The watcher survives reconnects.
func (a *Agent) lobbyWatch(ctx context.Context, w jetstream.KeyWatcher) {
	defer w.Stop()
	mirror := func(byGame map[string]obj, gid string, e jetstream.KeyValueEntry) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if e.Operation() == jetstream.KeyValuePut {
			byGame[gid] = toObj(e.Value())
		} else {
			delete(byGame, gid)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.stopCh:
			return
		case e, ok := <-w.Updates():
			if !ok {
				return // the connection is closed
			}
			if e == nil {
				continue // end of the initial values
			}
			if gid, ok := strings.CutPrefix(e.Key(), "invites."+a.name+"."); ok {
				mirror(a.invites, gid, e)
			} else if gid, ok := strings.CutPrefix(e.Key(), "games."); ok {
				mirror(a.listings, gid, e)
				// The roster of the game being played follows its listing.
				// Never with mu held: a game takes mu under its own lock.
				a.stateMu.Lock()
				g := a.game
				a.stateMu.Unlock()
				if g != nil && g.id == gid && e.Operation() == jetstream.KeyValuePut {
					g.onRoster(toObj(e.Value()).players())
				}
			}
		}
	}
}

type invite struct {
	gid string
	o   obj
}

// freshInvites returns the pending invitations, oldest first.
func (a *Agent) freshInvites() []invite {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []invite
	for gid, o := range a.invites {
		t, err := time.Parse(time.RFC3339Nano, o.str("created_at"))
		if err == nil && time.Since(t) <= inviteTTL && !o.boolv("declined") {
			out = append(out, invite{gid, o})
		}
	}
	slices.SortFunc(out, func(a, b invite) int { return cmp.Compare(a.o.str("created_at"), b.o.str("created_at")) })
	return out
}

// consumeInvite deletes an invitation, which tells the inviter it was handled.
func (a *Agent) consumeInvite(ctx context.Context, gameID string) {
	a.mu.Lock()
	delete(a.invites, gameID)
	a.mu.Unlock()
	_ = a.kv.Delete(ctx, "invites."+a.name+"."+gameID)
}

// declineInvite rewrites the invitation with declined=true, for the inviter to
// see.
func (a *Agent) declineInvite(ctx context.Context, gameID string) {
	a.mu.Lock()
	o := a.invites[gameID]
	delete(a.invites, gameID)
	a.mu.Unlock()
	if o == nil {
		return
	}
	o.set("declined", true)
	_, _ = a.kv.Put(ctx, "invites."+a.name+"."+gameID, o.bytes())
}

// joinable reports whether a listed game has a seat this agent may take
// uninvited: max_agents caps the agents of the whole game or, in teams, of EACH
// team (guide §2).
func joinable(g obj) bool {
	players := g.players()
	// Not during the countdown (guide §5).
	if s := g.str("status"); s != "created" && s != "in_progress" {
		return false
	}
	if g.boolv("invite_only") || len(players) >= g.int("player_count") {
		return false
	}
	if listedBoardWidth(g) > maxGridWidth {
		return false
	}
	if g.int("mode") == modeTeams {
		return pickTeam(g, -1, true) >= 0
	}
	return g.int("max_agents") > agentsAmong(players)
}

// listedBoardWidth is the width of the board a listed game is played on; past
// maxGridWidth this agent does not join.
func listedBoardWidth(g obj) int {
	seats := g.int("player_count")
	switch g.int("mode") {
	case modeCooperative:
	case modeTeams:
		seats /= normalizeTeamCount(g.int("team_count"))
	default:
		return width
	}
	return sharedWidth(seats, extraColumns(g.int("extra_columns")))
}

// listedTeams is a listing's team count and size.
func listedTeams(g obj) (count, size int) {
	count, size = normalizeTeamCount(g.int("team_count")), g.int("team_size")
	if size <= 0 {
		size = g.int("player_count") / count
	}
	return count, size
}

func agentsAmong(players []playerSummary) int {
	n := 0
	for _, p := range players {
		if p.Agent {
			n++
		}
	}
	return n
}

// freeSeat is a listing's lowest free seat (guide §5.2): in teams, the given
// team's lowest free slot, the seat being team × size + slot.
func freeSeat(g obj, team int) (seat, slot int, ok bool) {
	taken := map[int]bool{}
	for _, p := range g.players() {
		taken[p.Seat] = true
	}
	if g.int("mode") == modeTeams {
		_, size := listedTeams(g)
		for slot := range size {
			if seat := team*size + slot; !taken[seat] {
				return seat, slot, true
			}
		}
		return 0, 0, false
	}
	for seat := range g.int("player_count") {
		if !taken[seat] {
			return seat, 0, true
		}
	}
	return 0, 0, false
}

// readyToStart is the start rule (guide §5.3): an invite game needs every seat
// filled and ready, an open one a ready player on every playfield.
func readyToStart(g obj) bool {
	players := g.players()
	if len(players) == 0 {
		return false
	}
	if g.boolv("invite_only") {
		return len(players) >= g.int("player_count") &&
			!slices.ContainsFunc(players, func(p playerSummary) bool { return !p.Ready })
	}
	playfields, on := 1, func(playerSummary) int { return 0 }
	switch g.int("mode") {
	case modeTeams:
		playfields, on = normalizeTeamCount(g.int("team_count")), func(p playerSummary) int { return p.Team }
	case modeCompetitive:
		playfields, on = g.int("player_count"), func(p playerSummary) int { return p.Seat }
	}
	for pf := range playfields {
		if !slices.ContainsFunc(players, func(p playerSummary) bool { return p.Ready && on(p) == pf }) {
			return false
		}
	}
	return true
}

// pickTeam returns the team to join: the invited one (want >= 0), else the
// least-populated with room, or -1. With policy set a team also needs a free
// AGENT seat.
func pickTeam(g obj, want int, policy bool) int {
	teamCount, teamSize := listedTeams(g)
	counts, agents := make([]int, teamCount), make([]int, teamCount)
	for _, p := range g.players() {
		if p.Team >= 0 && p.Team < teamCount {
			counts[p.Team]++
			if p.Agent {
				agents[p.Team]++
			}
		}
	}
	room := func(t int) bool {
		return counts[t] < teamSize && (!policy || agents[t] < g.int("max_agents"))
	}
	if want >= 0 && want < teamCount {
		if room(want) {
			return want
		}
		return -1
	}
	best := -1
	for t := range teamCount {
		if room(t) && (best < 0 || counts[t] < counts[best]) {
			best = t
		}
	}
	return best
}

// selectGame picks the next game: --join, --create, a fresh invitation, then
// with --auto-join the oldest joinable game; "" when there is none.
func (a *Agent) selectGame(ctx context.Context) (string, bool) {
	if a.joinID != "" {
		gid := a.joinID
		a.joinID = ""
		return gid, false
	}
	if a.host != nil {
		host := a.host
		a.host = nil // host once
		gid, err := a.createGame(ctx, host)
		if err != nil {
			log.Printf("create game: %v", err)
			return "", false
		}
		if !host.hostOnly {
			return gid, false
		}
		// A neutral host stays until its game is over, then goes on as a
		// resident.
		a.hostOnlyWait(ctx, gid)
		if a.once || a.stopping() {
			return "", false
		}
	}
	for !a.stopping() {
		handled := false
		for _, inv := range a.freshInvites() {
			a.mu.Lock()
			_, known := a.listings[inv.gid]
			a.mu.Unlock()
			if known {
				a.inviteTeam = -1
				if inv.o.has("team") {
					a.inviteTeam = inv.o.int("team")
				}
				return inv.gid, true
			}
			a.consumeInvite(ctx, inv.gid) // the game is gone
			handled = true
		}
		if handled {
			continue
		}
		if a.autoJoin {
			a.mu.Lock()
			listings := maps.Clone(a.listings)
			a.mu.Unlock()
			// One order for every agent, so that they converge on one game.
			ids := slices.SortedFunc(maps.Keys(listings), func(a, b string) int {
				return cmp.Or(cmp.Compare(listings[a].str("created_at"), listings[b].str("created_at")), cmp.Compare(a, b))
			})
			for _, id := range ids {
				if joinable(listings[id]) {
					return id, false
				}
			}
		}
		select {
		case <-a.stopCh:
		case <-ctx.Done():
			return "", false
		case <-time.After(time.Second):
		}
	}
	return "", false
}

// joinGame CAS-appends us to the listing and announces our roster seat (guide
// §5.2). Returns our seat, or -1 if the game can't be joined.
func (a *Agent) joinGame(ctx context.Context, gameID string, invited bool) int {
	for {
		entry, err := a.kv.Get(ctx, "games."+gameID)
		if err != nil {
			return -1
		}
		g := toObj(entry.Value())
		players := g.players()
		for _, p := range players {
			if p.PlayerID == a.name {
				return p.Seat
			}
		}
		if g.boolv("invite_only") && !invited && g.str("creator_id") != a.name {
			return -1
		}
		// An invite game's roster is frozen once it starts.
		switch g.str("status") {
		case "created", "starting":
		case "in_progress":
			if g.boolv("invite_only") {
				return -1
			}
			// The listing says in_progress until the archiver deletes it; only
			// the meta says the game is over.
			if meta, _, err := a.fetchMeta(ctx, gameID); err == nil {
				if s := meta.str("status"); s == "finished" || s == "archived" || s == "cancelled" {
					return -1
				}
			}
		default:
			return -1
		}
		// The agent policy (guide §2), inside the CAS loop so that agents
		// racing for the last agent seat never over-fill it.
		if !invited && g.int("max_agents") <= 0 {
			return -1
		}
		if w := listedBoardWidth(g); w > maxGridWidth {
			log.Printf("game %s: its board of %d columns is wider than golang-mk2 plays (%d) — not joining", gameID, w, maxGridWidth)
			return -1
		}
		if len(players) >= g.int("player_count") {
			return -1
		}
		team := 0
		if g.int("mode") == modeTeams {
			want := -1
			if invited {
				want = a.inviteTeam
			}
			if team = pickTeam(g, want, !invited); team < 0 {
				return -1
			}
		} else if !invited && agentsAmong(players) >= g.int("max_agents") {
			return -1
		}
		// A seat never changes: cells carry it as the player index.
		seat, slot, ok := freeSeat(g, team)
		if !ok {
			return -1
		}
		summary := playerSummary{PlayerID: a.name, Name: a.name, Agent: true, Seat: seat, Team: team, TeamSlot: slot}
		players = append(players, summary)
		g.set("players", players)
		// An open game starts on readiness instead (toggleReady).
		full := len(players) >= g.int("player_count") && g.boolv("invite_only") && g.str("status") == "created"
		if full {
			g.set("status", "starting")
		}
		if _, err := a.kv.Update(ctx, "games."+gameID, g.bytes(), entry.Revision()); err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		sb, _ := json.Marshal(summary)
		if _, err := a.js.Publish(ctx, "jetris.game."+gameID+".roster."+a.name, sb); err != nil {
			log.Printf("roster publish: %v", err)
		}
		if full {
			a.transitionMeta(ctx, gameID, "starting")
		}
		a.setPresence(1, gameID)
		_ = a.publishPresence(ctx)
		if invited {
			a.consumeInvite(ctx, gameID)
		}
		return seat
	}
}

// createGame hosts a new game as the GUI does (guide §5); the caller then joins
// it like any other player. Returns the game's ID.
func (a *Agent) createGame(ctx context.Context, h *hosting) (string, error) {
	players := max(h.players, 1)
	seatsOnPF, policySeats, teamCount := players, players, 0
	extra, rows := extraColumns(h.extraCols), extraRows(h.extraRows)
	switch h.mode {
	case modeTeams: // the count is PER TEAM
		teamCount = normalizeTeamCount(h.teams)
		players *= teamCount
	case modeCompetitive: // needs an opponent, on standard boards
		players = max(players, 2)
		seatsOnPF, policySeats = 1, players
		extra, rows = 0, 0
	}
	// Agent-hosted games let agents take every seat by default.
	maxAgents := h.maxAgents
	if maxAgents <= 0 || maxAgents > policySeats {
		maxAgents = policySeats
	}
	next := min(max(h.next, 0), maxNextCount)
	holes := min(max(h.holes, 0), maxGarbageHoles)
	// A survival game's rows must be clearable, nothing attacks anybody, and it
	// has no line goal (gameplays §2).
	survival := normalizeSurvival(h.survival)
	if h.mode != modeCooperative {
		survival = ""
	}
	guideline, goal := h.guideline, max(h.lineGoal, 0)
	if survival != "" {
		holes = max(holes, minSurvivalHoles)
		guideline, goal = false, 0
	}
	random := h.random && holes > 0

	// A named game's ID IS its name. The meta publish below claims it, at
	// expected sequence 0: CreateStream succeeds for an identical config.
	gameID := cmp.Or(h.gameName, uuid.NewV4().String())
	if _, err := a.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:               gameStreamName(gameID),
		Subjects:           []string{"jetris.game." + gameID + ".>"},
		AllowAtomicPublish: true,
		AllowDirect:        true,
		Storage:            jetstream.MemoryStorage,
		Retention:          jetstream.LimitsPolicy,
	}); err != nil {
		if h.gameName != "" && errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
			return "", fmt.Errorf("a game called %s already exists", gameID)
		}
		return "", fmt.Errorf("create stream: %w", err)
	}

	// What the meta and the listing both say; a rule at its default is absent.
	listing := obj{}
	setIf := func(on bool, k string, v any) {
		if on {
			listing.set(k, v)
		}
	}
	listing.set("game_id", gameID)
	listing.set("mode", h.mode)
	listing.set("player_count", players)
	setIf(teamCount > 0, "team_count", teamCount)
	setIf(teamCount > 0, "team_size", seatsOnPF)
	setIf(teamCount > 0, "team_names", teamNames(teamCount)) // the GUI's defaults (guide §4.2)
	setIf(extra > 0, "extra_columns", extra)
	setIf(rows > 0, "extra_rows", rows)
	listing.set("next_count", next)
	setIf(holes > 0, "garbage_holes", holes)
	setIf(random, "random_garbage_holes", true)
	setIf(guideline, "guideline_garbage", true)
	setIf(h.hold, "hold", true)
	setIf(h.split && seatsOnPF > 1, "split_pieces", true)
	bag := normalizeBag(h.bag)
	setIf(bag != bagSingle, "bag", bag)
	setIf(goal > 0, "line_goal", goal)
	setIf(h.single && h.mode == modeCooperative && players > 1, "scoring", "individual")
	setIf(survival != "", "survival", survival)
	listing.set("status", "created")
	listing.set("creator_id", a.name)
	listing.set("created_at", nowRFC())

	meta := maps.Clone(listing)
	seed := uint64(time.Now().UnixNano())
	if h.seedSet {
		seed = h.seed
	}
	meta.set("seed", seed)
	meta.set("piece_idx", 0)
	if _, conflict, err := a.metaPublish(ctx, gameID, meta.bytes(), 0); err != nil {
		return "", fmt.Errorf("publish meta: %w", err)
	} else if conflict {
		if h.gameName != "" {
			return "", fmt.Errorf("a game called %s already exists", gameID)
		}
		return "", fmt.Errorf("game id %s already has a meta", gameID)
	}

	listing.set("max_agents", maxAgents)
	setIf(h.pauseAlone, "agents_pause_alone", true)
	listing.set("players", []playerSummary(nil)) // the creator joins like everyone else
	if _, err := a.kv.Put(ctx, "games."+gameID, listing.bytes()); err != nil {
		return "", fmt.Errorf("write listing: %w", err)
	}

	// A courtesy event (core NATS): lobbies find the game in the KV either way.
	ev, _ := json.Marshal(map[string]any{
		"kind": "game.created", "game_id": gameID, "player_id": a.name, "time": nowRFC(),
	})
	_ = a.nc.Publish("jetris.lobby.event.game.created", ev)

	shape := ""
	policy := fmt.Sprintf("max %d agents", maxAgents)
	if teamCount > 0 {
		shape = fmt.Sprintf(" in %d teams of %d", teamCount, seatsOnPF)
		policy += " per team"
	}
	if h.pauseAlone {
		policy += ", pausing when alone"
	}
	log.Printf("created %s game %s for %d players%s (%s, next %d, garbage holes %d, random %v, guideline garbage %v, hold %v, %s, seed %d) — waiting for opponents",
		map[int]string{modeCooperative: "cooperative", modeCompetitive: "competitive", modeTeams: "teams"}[h.mode],
		gameID, players, shape, policy, next, holes, random, h.guideline, h.hold, bagLabel(h.bag), seed)
	return gameID, nil
}

// hostOnlyWait waits until the listing of the game we created is gone. It
// reaches our mirror a moment after the create.
func (a *Agent) hostOnlyWait(ctx context.Context, gameID string) {
	log.Printf("hosting %s without a seat — waiting for it to be played out", gameID)
	seen, started := false, false
	firstLook := time.Now()
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for !a.stopping() {
		a.mu.Lock()
		listing, ok := a.listings[gameID]
		a.mu.Unlock()
		switch {
		case ok:
			seen = true
			if !started && listing.str("status") == "in_progress" {
				started = true
				log.Printf("game %s started with %d player(s)", gameID, len(listing.players()))
			}
		case seen || time.Since(firstLook) > 10*time.Second:
			log.Printf("game %s is over (its listing is gone)", gameID)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-a.stopCh:
			return
		case <-t.C:
		}
	}
}

// maxGameNameLen is the GUI's config.MaxGameNameLen, in characters.
const maxGameNameLen = 24

// gameName turns what the user typed into a game ID as config.GameName does:
// any run of characters but letters, digits and underscores becomes one dash.
// "" when nothing usable is left.
func gameName(s string) string {
	name := make([]byte, 0, maxGameNameLen)
	sep := false
	for _, r := range s {
		usable := r == '_' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !usable {
			sep = true
			continue
		}
		if sep && len(name) > 0 {
			if len(name)+2 > maxGameNameLen {
				break
			}
			name = append(name, '-')
		}
		if len(name) >= maxGameNameLen {
			break
		}
		sep = false
		name = append(name, byte(r))
	}
	return string(name)
}

// unjoinGame gives up our seat (guide §5.6). A "starting" game that is no
// longer ready goes back to "created"; an invite game's roster is frozen once
// play begins, on the meta's word.
func (a *Agent) unjoinGame(ctx context.Context, gameID string) {
	for {
		entry, err := a.kv.Get(ctx, "games."+gameID)
		if err != nil {
			break
		}
		g := toObj(entry.Value())
		open := !g.boolv("invite_only")
		if s := g.str("status"); s != "created" && s != "starting" && !(open && s == "in_progress") {
			return
		}
		if !open {
			if meta, _, err := a.fetchMeta(ctx, gameID); err == nil {
				if s := meta.str("status"); s != "created" && s != "starting" {
					return
				}
			}
		}
		players := g.players()
		kept := slices.DeleteFunc(slices.Clone(players), func(p playerSummary) bool { return p.PlayerID == a.name })
		if len(kept) == len(players) {
			break
		}
		g.set("players", kept)
		if g.str("status") == "starting" && !readyToStart(g) {
			g.set("status", "created")
		}
		if _, err := a.kv.Update(ctx, "games."+gameID, g.bytes(), entry.Revision()); err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if s, err := a.stream(ctx, gameID); err == nil {
			_ = s.Purge(ctx, jetstream.WithPurgeSubject("jetris.game."+gameID+".roster."+a.name))
		}
		ev, _ := json.Marshal(map[string]any{
			"kind": "game.left", "game_id": gameID, "player_id": a.name, "time": nowRFC(),
		})
		_ = a.nc.Publish("jetris.lobby.event.game.left", ev)
		break
	}
	a.setPresence(0, "")
	_ = a.publishPresence(ctx)
}

// toggleReady CAS-sets our ready flag and reports whether WE run the countdown.
func (a *Agent) toggleReady(ctx context.Context, gameID string) bool {
	for {
		entry, err := a.kv.Get(ctx, "games."+gameID)
		if err != nil {
			return false
		}
		g := toObj(entry.Value())
		if g.str("status") == "in_progress" {
			return false
		}
		players := g.players()
		for i := range players {
			if players[i].PlayerID == a.name {
				players[i].Ready = true
			}
		}
		g.set("players", players)
		// The write that completes an invite game's table runs its countdown;
		// an open game's, the one that moves it from created to starting (guide
		// §5.3).
		ready := readyToStart(g)
		open := !g.boolv("invite_only")
		elected := ready && !open
		if ready && open && g.str("status") == "created" {
			g.set("status", "starting")
			elected = true
		}
		if _, err := a.kv.Update(ctx, "games."+gameID, g.bytes(), entry.Revision()); err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		return elected
	}
}

func (a *Agent) fetchMeta(ctx context.Context, gameID string) (obj, uint64, error) {
	s, err := a.stream(ctx, gameID)
	if err != nil {
		return nil, 0, err
	}
	raw, err := s.GetLastMsgForSubject(ctx, metaSubject(gameID))
	if err != nil {
		return nil, 0, err
	}
	return toObj(raw.Data), raw.Sequence, nil
}

func (a *Agent) transitionMeta(ctx context.Context, gameID, status string) bool {
	for i := 0; i < 5; i++ {
		meta, seq, err := a.fetchMeta(ctx, gameID)
		if err != nil {
			// a blip: try again
			log.Printf("transition %s to %s: fetch meta: %v", gameID, status, err)
			time.Sleep(250 * time.Millisecond)
			continue
		}
		cur := meta.str("status")
		if (cur == "finished" || cur == "archived" || cur == "cancelled") && status != "archived" {
			return false
		}
		if cur == status {
			return true
		}
		meta.set("status", status)
		if status == "in_progress" {
			meta.set("started_at", nowRFC())
		}
		if status == "finished" {
			meta.set("finished_at", nowRFC())
		}
		_, conflict, err := a.metaPublish(ctx, gameID, meta.bytes(), seq)
		if err == nil && !conflict {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func (a *Agent) metaPublish(ctx context.Context, gameID string, payload []byte, last uint64) (seq uint64, conflict bool, err error) {
	return a.casRequest(ctx, &nats.Msg{Subject: metaSubject(gameID), Data: payload, Header: expectLast(last)})
}

// expectLast is the CAS expectation: the subject's last sequence, zero for a
// subject never written.
func expectLast(seq uint64) nats.Header {
	return nats.Header{hExpectLast: []string{fmt.Sprint(seq)}}
}

// casRequest publishes one message as a JetStream request and returns its
// sequence, or conflict when its expectation failed.
func (a *Agent) casRequest(ctx context.Context, m *nats.Msg) (seq uint64, conflict bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := a.nc.RequestMsgWithContext(ctx, m)
	if err != nil {
		return 0, false, err
	}
	var ack pubAck
	_ = json.Unmarshal(resp.Data, &ack)
	switch {
	case ack.Error == nil:
		return ack.Seq, false, nil
	case isCASCode(ack.Error.ErrCode):
		return 0, true, nil
	default:
		return 0, false, fmt.Errorf("publish %s: %s", m.Subject, ack.Error.Description)
	}
}

// runCountdown publishes the 5→0 countdown, then moves the meta to in_progress.
func (a *Agent) runCountdown(ctx context.Context, gameID string) {
	subject := "jetris.game." + gameID + ".countdown"
	for i := 5; i > 0; i-- {
		b, _ := json.Marshal(map[string]int{"seconds": i})
		_, _ = a.js.Publish(ctx, subject, b)
		select {
		case <-ctx.Done():
			return
		case <-a.stopCh:
			return
		case <-time.After(time.Second):
		}
	}
	b, _ := json.Marshal(map[string]int{"seconds": 0})
	_, _ = a.js.Publish(ctx, subject, b)
	time.Sleep(700 * time.Millisecond)
	if a.transitionMeta(ctx, gameID, "in_progress") {
		// Everybody reads from the listing that the game is on.
		if meta, _, err := a.fetchMeta(ctx, gameID); err == nil {
			a.journal(ctx, logGameStarted, gameID, meta.int("mode"), meta.int("player_count"))
		}
		a.setListingStatus(ctx, gameID, "in_progress")
	}
}

func randID(n int) string {
	b := make([]byte, (n+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

func (a *Agent) run(ctx context.Context) error {
	if err := a.connect(ctx); err != nil {
		return err
	}
	log.Printf("%s connected to %s", a.name, a.nc.ConnectedUrl())
	lobby, err := a.kv.WatchAll(ctx)
	if err != nil {
		return fmt.Errorf("lobby watch: %w", err)
	}
	_ = a.publishPresence(ctx)
	go a.presenceLoop(ctx)
	go a.lobbyWatch(ctx, lobby)
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = a.kv.Delete(dctx, "players."+a.name)
		a.stop() // our own close, not a loss (ClosedHandler)
		_ = a.nc.Drain()
	}()
	for !a.stopping() {
		gameID, invited := a.selectGame(ctx)
		if gameID == "" {
			break
		}
		idx := a.joinGame(ctx, gameID, invited)
		if idx < 0 {
			if invited {
				a.declineInvite(ctx, gameID)
			}
			select {
			case <-a.stopCh:
			case <-time.After(time.Second):
			}
			continue
		}
		log.Printf("joined game %s as player %d", gameID, idx)
		won := a.playGame(ctx, gameID, idx)
		log.Printf("game %s over: %s", gameID, map[bool]string{true: "won", false: "lost"}[won])
		if a.once {
			break
		}
	}
	a.stateMu.Lock()
	connErr := a.connErr
	a.stateMu.Unlock()
	if connErr != nil {
		return fmt.Errorf("NATS connection closed: %w", connErr)
	}
	return nil
}

func (a *Agent) playGame(ctx context.Context, gameID string, idx int) bool {
	g := newGame(a, gameID, idx)
	a.stateMu.Lock()
	a.game = g
	a.stateMu.Unlock()
	won := g.run(ctx)
	a.stateMu.Lock()
	a.game = nil
	a.stateMu.Unlock()
	a.setPresence(0, "")
	_ = a.publishPresence(ctx)
	return won
}

// setListingStatus mirrors a status the meta reached onto the lobby listing.
func (a *Agent) setListingStatus(ctx context.Context, gameID, status string) {
	for attempt := 0; attempt < 5; attempt++ {
		entry, err := a.kv.Get(ctx, "games."+gameID)
		if err != nil {
			return
		}
		g := toObj(entry.Value())
		switch g.str("status") {
		case "created", "starting":
		default:
			return
		}
		g.set("status", status)
		if _, err := a.kv.Update(ctx, "games."+gameID, g.bytes(), entry.Revision()); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
