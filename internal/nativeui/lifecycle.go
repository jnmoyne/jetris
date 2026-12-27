package nativeui

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"jetris/internal/archive"
	"jetris/internal/cleanup"
	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
	"jetris/internal/prefs"
	"jetris/internal/webdist"
)

// doConnectAndLogin dials the connection picker's choice (a context name or a
// URL; favorite is the favorite's label, if it came from one), provisions the
// streams and KV, and logs in. Runs off the UI goroutine, loggingIn already
// set. A failure leaves the player on the login screen with the error shown.
func (a *App) doConnectAndLogin(name string, cfg config.Config, favorite string) {
	// An earlier Play may have connected without reaching the lobby (name
	// taken, lobby init failed).
	a.disconnect()

	if cfg.RunEmbedded {
		// Dialed by its LAN address, not loopback: another nats-server bound
		// to 127.0.0.1:4222 would take a loopback dial from our 0.0.0.0 bind.
		addr, err := a.ensureLANServers(cfg)
		if err != nil {
			a.loginFailed(err.Error())
			return
		}
		cfg.NATSURL = "nats://" + addr
	}

	connCtx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	nc, js, kv, err := natspkg.Bootstrap(connCtx, cfg)
	cancel()
	if err != nil {
		a.loginFailed("connect failed: " + err.Error())
		return
	}
	if a.ctx.Err() != nil {
		nc.Close() // window closed while we were connecting
		return
	}
	if cfg.RunEmbedded {
		if err := a.checkOurServer(cfg, nc.ConnectedServerId()); err != nil {
			nc.Close()
			a.loginFailed(err.Error())
			return
		}
	}
	log.Printf("connected to NATS at %s", nc.ConnectedUrl())
	a.mu.Lock()
	a.nc, a.js, a.kv = nc, js, kv
	a.usingEmbedded = cfg.RunEmbedded
	a.connName, a.connURL = connectionParts(cfg, nc.ConnectedUrl(), favorite)
	a.mu.Unlock()
	a.watchLink(nc)
	a.doLogin(name, false)
}

// loginFailed ends a login attempt, showing why.
func (a *App) loginFailed(msg string) {
	a.mu.Lock()
	a.loginErr = msg
	a.loggingIn = false
	a.mu.Unlock()
	a.invalidate()
}

func embeddedNameOrDefault(name string) string {
	return cmp.Or(name, config.DefaultEmbeddedName)
}

// lanPorts are the three ports a LAN party config asks for, defaults filled in.
func lanPorts(cfg config.Config) (nats, ws, http int) {
	return cmp.Or(cfg.EmbeddedPort, config.DefaultEmbeddedPort),
		cmp.Or(cfg.EmbeddedWSPort, config.DefaultEmbeddedWSPort),
		cmp.Or(cfg.EmbeddedHTTPPort, config.DefaultEmbeddedHTTPPort)
}

// lanServers are the LAN party's servers, nil while not running.
func (a *App) lanServers() (natspkg.EmbeddedServer, *webdist.Server) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.embSrv, a.webSrv
}

// ensureLANServers brings up the LAN party's nats-server (with its WebSocket
// listener) and the browser build's page server, on every interface, and
// returns the NATS address to dial. They run until the window closes, so
// friends stay connected across the host's lobby exits; only a server whose
// port changed is restarted.
//
// cfg.EmbeddedHost changes only the address advertised and dialed, never the
// bind. Every port is checked free first, so that the error can name the one
// that is taken.
func (a *App) ensureLANServers(cfg config.Config) (string, error) {
	natsPort, wsPort, httpPort := lanPorts(cfg)
	if err := distinctPorts(natsPort, wsPort, httpPort); err != nil {
		return "", err
	}
	// The check button and Play can both be here at once.
	a.lanMu.Lock()
	defer a.lanMu.Unlock()
	a.stopLANServersNotOn(natsPort, wsPort, httpPort)
	srv, web := a.lanServers()
	for _, p := range []struct {
		port int
		what string
		ours bool
	}{{natsPort, "NATS", srv != nil}, {wsPort, "WebSocket", srv != nil}, {httpPort, "HTTP", web != nil}} {
		if !p.ours && portFree(p.port) != nil {
			return "", fmt.Errorf("port %d (%s) is already in use — pick another, or stop what is using it", p.port, p.what)
		}
	}
	host := cfg.EmbeddedHost
	if host == "" {
		host = natspkg.LanIP()
	}
	addr, wsAddr := net.JoinHostPort(host, strconv.Itoa(natsPort)), net.JoinHostPort(host, strconv.Itoa(wsPort))
	if srv == nil {
		started, err := natspkg.StartEmbeddedServer(config.EmbeddedStoreDir, natsPort, wsPort)
		if err != nil {
			return "", err
		}
		a.mu.Lock()
		a.embSrv = started
		a.mu.Unlock()
	}
	a.mu.Lock()
	a.embAddr, a.embWSAddr = addr, wsAddr
	a.embName = embeddedNameOrDefault(cfg.EmbeddedName)
	a.mu.Unlock()
	log.Printf("embedded nats-server serving on %s, websocket on %s (JetStream data in ./%s)", addr, wsAddr, config.EmbeddedStoreDir)
	if err := a.ensureWebServer(host, httpPort, wsPort); err != nil {
		return "", err
	}
	return addr, nil
}

// portFree is nil if a TCP port can be listened on, on every interface.
func portFree(port int) error {
	l, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return l.Close()
}

// serverPort is the embedded server's NATS port, 0 when it cannot be told.
func serverPort(srv natspkg.EmbeddedServer) int {
	if tcp, ok := srv.Addr().(*net.TCPAddr); ok {
		return tcp.Port
	}
	return 0
}

// serverWSPort is the embedded server's WebSocket port, 0 when it has none.
func serverWSPort(srv natspkg.EmbeddedServer) int {
	u, err := url.Parse(srv.WebsocketURL())
	if err != nil {
		return 0
	}
	port, _ := strconv.Atoi(u.Port())
	return port
}

// stopLANServersNotOn shuts down whichever LAN party server is not on the
// ports wanted. a.lanMu held.
func (a *App) stopLANServersNotOn(natsPort, wsPort, httpPort int) {
	srv, web := a.lanServers()
	natsMoved := srv != nil && (serverPort(srv) != natsPort || serverWSPort(srv) != wsPort)
	if natsMoved {
		log.Printf("embedded nats-server moving from ports %d/%d to %d/%d", serverPort(srv), serverWSPort(srv), natsPort, wsPort)
		srv.Shutdown()
		a.mu.Lock()
		a.embSrv = nil
		a.mu.Unlock()
	}
	// The page proxies the browser build's WebSocket to the nats-server's.
	if web != nil && (web.Port() != httpPort || natsMoved) {
		log.Printf("browser build server moving from port %d to %d", web.Port(), httpPort)
		web.Close()
		a.mu.Lock()
		a.webSrv = nil
		a.mu.Unlock()
	}
}

// ensureWebServer starts the browser build's page server unless it is running,
// and records the address the phones open. Its bare "/" redirects to the
// party's join link (lanJoinLink), asked per request. a.lanMu held.
func (a *App) ensureWebServer(host string, port, wsPort int) error {
	_, web := a.lanServers()
	if web == nil {
		// Browsers give a page its microphone only over https or localhost,
		// hence our own certificate, kept beside the preferences. The page
		// server proxies the WebSocket, so that the one certificate a guest
		// accepts covers it too.
		opts := webdist.Options{
			Hosts:     []string{host, natspkg.LanIP()},
			WSBackend: net.JoinHostPort("127.0.0.1", strconv.Itoa(wsPort)),
		}
		dir, err := prefs.ConfigDir()
		if err != nil {
			log.Printf("LAN party page: no config directory for its certificate (%v): serving plain http, where browsers give no microphone", err)
		}
		opts.CertDir = dir
		web, err = webdist.Serve(port, a.lanJoinLink, opts)
		if err != nil {
			return err
		}
		a.mu.Lock()
		a.webSrv = web
		a.mu.Unlock()
	}
	addr := net.JoinHostPort(host, strconv.Itoa(web.Port()))
	a.mu.Lock()
	a.embHTTPAddr, a.embHTTPScheme = addr, web.Scheme()
	a.mu.Unlock()
	if webdist.Ready() {
		log.Printf("browser build served on %s://%s/", web.Scheme(), addr)
	} else {
		log.Printf("no browser build in this binary: %s://%s/ says so (run scripts/build-wasm.sh before building)", web.Scheme(), addr)
	}
	return nil
}

// checkOurServer errs when the server reached on the LAN party's port is not
// our embedded one: a stranger bound to that very address takes the dial from
// our 0.0.0.0 bind.
func (a *App) checkOurServer(cfg config.Config, serverID string) error {
	if srv, _ := a.lanServers(); srv == nil || serverID == srv.ID() {
		return nil
	}
	port, _, _ := lanPorts(cfg)
	return fmt.Errorf("another NATS server is already using port %d — connect to it through the server browser instead, or stop it", port)
}

// doCheckConn probes a connection-page choice and files the outcome under key
// (a browser entry key, or probeKeyLAN). Runs off the UI goroutine;
// connProbing was already set.
func (a *App) doCheckConn(key string, cfg config.Config) {
	res := a.checkConn(cfg)
	a.mu.Lock()
	delete(a.connProbing, key)
	a.connProbes[key] = res
	if a.connRound[key] {
		// The last result in completes the page-opening refresh; the frame
		// then sorts and selects (applyRefreshRound).
		delete(a.connRound, key)
		if len(a.connRound) == 0 {
			a.connRoundDone = true
		}
	}
	a.mu.Unlock()
	a.invalidate()
}

// checkConn takes the path Play would: dial, a core NATS ping, a count of the
// players in the lobby. It provisions nothing and closes the connection again.
// LAN mode starts the servers first, then checks all three listeners.
func (a *App) checkConn(cfg config.Config) probeResult {
	fail := func(err error) probeResult { return probeResult{msg: "✗ " + err.Error()} }
	if cfg.RunEmbedded {
		addr, err := a.ensureLANServers(cfg)
		if err != nil {
			return fail(err)
		}
		cfg.NATSURL = "nats://" + addr
	}
	res, err := natspkg.CheckConnection(cfg)
	if err != nil {
		return fail(err)
	}
	server := res.ServerURL
	if cfg.RunEmbedded {
		if err := a.checkOurServer(cfg, res.ServerID); err != nil {
			return fail(err)
		}
		a.mu.Lock()
		wsAddr, httpAddr, httpScheme := a.embWSAddr, a.embHTTPAddr, a.embHTTPScheme
		a.mu.Unlock()
		if err := checkLANListeners(wsAddr, httpAddr, httpScheme, res.ServerID); err != nil {
			return fail(err)
		}
		server = fmt.Sprintf("serving on %s · ws://%s · %s://%s", server, wsAddr, httpScheme, httpAddr)
		if !webdist.Ready() {
			server += " (no browser build in this binary: scripts/build-wasm.sh)"
		}
	}
	return probeResult{
		ok:      true,
		msg:     fmt.Sprintf("✓ %s · Core NATS ping %s · %s", server, formatRTT(res.RTT), playersText(res.Players, res.Agents, res.Lobby)),
		rtt:     res.RTT,
		players: res.Players,
		agents:  res.Agents,
		lobby:   res.Lobby,
	}
}

// checkLANListeners dials the LAN party's other two listeners: the WebSocket
// one, which must reach the server with serverID, and the page, which must
// answer 200.
func checkLANListeners(wsAddr, httpAddr, httpScheme, serverID string) error {
	const timeout = 5 * time.Second
	nc, err := nats.Connect("ws://"+wsAddr, nats.Timeout(timeout))
	if err != nil {
		return fmt.Errorf("WebSocket listener ws://%s: %w", wsAddr, err)
	}
	id := nc.ConnectedServerId()
	nc.Close()
	if serverID != "" && id != serverID {
		return fmt.Errorf("another NATS server answers on ws://%s — pick another WebSocket port, or stop it", wsAddr)
	}
	// Unverified: our own self-signed page, and only a liveness check.
	client := &http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	page := httpScheme + "://" + httpAddr + "/"
	resp, err := client.Get(page)
	if err != nil {
		return fmt.Errorf("page %s: %w", page, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("page %s answered %s", page, resp.Status)
	}
	return nil
}

// disconnect drops the app's NATS connection. Called with no lobby or engine
// running. The embedded server keeps running: friends may be connected to it.
func (a *App) disconnect() {
	a.mu.Lock()
	nc := a.nc
	a.nc, a.js, a.kv = nil, nil, nil
	a.usingEmbedded = false
	a.connName, a.connURL = "", ""
	a.mu.Unlock()
	if nc != nil {
		// The drain ends in the background, maybe after the next login: its
		// close must not mark the new connection's link lost (watchLink).
		nc.SetDisconnectErrHandler(nil)
		nc.SetClosedHandler(nil)
		nc.Drain()
	}
}

// connectionParts is what the screens call the server: its name as the player
// knows it (the favorite's label, "context <name>", the LAN party's name) and
// the URL reached, never with credentials. connectedURL is nc.ConnectedUrl();
// empty, the configured URL stands in. A plain URL is its own name, the url
// return then empty.
func connectionParts(cfg config.Config, connectedURL, favorite string) (name, url string) {
	u := stripURLUserinfo(cmp.Or(connectedURL, cfg.NATSURL))
	switch {
	case cfg.RunEmbedded:
		return embeddedNameOrDefault(cfg.EmbeddedName), u
	case cfg.NATSContext != "":
		return "context " + cfg.NATSContext, u
	case favorite != "":
		return favorite, u
	}
	return u, ""
}

// stripURLUserinfo drops any user:password@ from a URL; a string that does not
// parse as one comes back as is.
func stripURLUserinfo(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// doLogin checks the name is free (unless force) and enters the lobby. It
// blocks: off the UI goroutine.
func (a *App) doLogin(name string, force bool) {
	if !force {
		ctx, cancel := context.WithTimeout(a.ctx, 2*time.Second)
		inUse, err := lobby.IsNameInUse(ctx, a.kv, name)
		cancel()
		if err != nil {
			log.Printf("login: name-in-use check: %v", err)
		}
		if inUse {
			a.mu.Lock()
			a.loginCollision = true
			a.loggingIn = false
			a.mu.Unlock()
			a.invalidate()
			return
		}
	}
	if err := a.initLobby(name); err != nil {
		a.loginFailed(err.Error())
		return
	}
	a.mu.Lock()
	a.loggingIn = false
	a.loginCollision = false
	a.screen = screenLobby
	a.mu.Unlock()
	a.invalidate()
	// What a share link asked for (share.go).
	if id := a.takeLinkedReplay(); id != "" {
		go a.openLinkedReplay(id)
	} else if id := a.takeLinkedJoin(); id != "" {
		go a.openLinkedGame(id)
	}
}

// initLobby starts the lobby, waits for the KV's initial load, runs the
// cleanup, and starts pumping the lobby's updates.
func (a *App) initLobby(name string) error {
	lobbyCtx, lobbyCancel := context.WithCancel(a.ctx)
	lb := lobby.New(a.js, a.kv, name, name)
	if err := lb.Start(lobbyCtx); err != nil {
		lobbyCancel()
		return err
	}

	initCtx, initCancel := context.WithTimeout(lobbyCtx, 10*time.Second)
	if err := lb.WaitForInitialLoad(initCtx); err != nil {
		log.Printf("warning: KV initial load did not complete: %v", err)
	}
	initCancel()

	cleanCtx, cleanCancel := context.WithTimeout(lobbyCtx, 30*time.Second)
	if err := cleanup.Run(cleanCtx, a.js, a.kv, lb); err != nil {
		log.Printf("cleanup warning: %v", err)
	}
	cleanCancel()

	a.mu.Lock()
	a.lobby = lb
	a.lobbyCancel = lobbyCancel
	// The backlog's updates may have been dropped: nothing drained lb.Updates
	// until the pump below.
	a.chatLog = lb.ChatLog()
	a.micOn = false // a fresh connection starts muted
	a.mu.Unlock()

	go a.pumpLobby(lobbyCtx, lb)
	return nil
}

// createGame creates a game and returns its ID, or "" with lobbyErr saying why
// it failed.
func (a *App) createGame(spec config.GameSpec) string {
	lb := a.getLobby()
	if lb == nil {
		return ""
	}
	gameID, err := lb.CreateGame(context.Background(), spec)
	if err != nil {
		log.Printf("create game: %v", err)
		a.setLobbyErr("Couldn't create the game: " + err.Error())
		return ""
	}
	a.setLobbyErr("")
	return gameID
}

// deleteGame removes an abandoned game and all its NATS state.
func (a *App) deleteGame(gameID string) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	if err := lb.DeleteGame(context.Background(), gameID); err != nil {
		log.Printf("delete game: %v", err)
	}
	a.invalidate()
}

// selfSeat applies the invite picker's "You" row: sel is "" to free our seat
// (host without playing) or the team index, "0" outside teams mode. Only the
// roster changes here; joinGame follows once the game is full.
func (a *App) selfSeat(gameID, sel string) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	defer a.invalidate()
	ctx := context.Background()
	if sel == "" {
		if err := lb.UnjoinGame(ctx, gameID); err != nil {
			log.Printf("free own seat: %v", err)
		}
		return
	}
	team, err := strconv.Atoi(sel)
	if err != nil {
		return
	}
	if p, ok := lb.Games()[gameID].SeatOf(lb.PlayerID()); ok && p.Team != team {
		if err := lb.UnjoinGame(ctx, gameID); err != nil {
			log.Printf("move own seat: %v", err)
			return
		}
	}
	if _, err := lb.JoinGame(ctx, gameID, team); err != nil {
		log.Printf("take own seat: %v", err)
	}
}

// uninvite retracts a pending invitation or dismisses a declined one.
func (a *App) uninvite(gameID, inviteeID string) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	if err := lb.Uninvite(context.Background(), inviteeID, gameID); err != nil {
		log.Printf("uninvite %s: %v", inviteeID, err)
	}
	a.invalidate()
}

// joinGame takes (or retakes) a seat and opens the game screen on it. team is
// ignored outside teams mode. The error is only for a game link's landing
// (openLinkedGame) to report.
func (a *App) joinGame(gameID string, team int) error {
	a.mu.Lock()
	lb, kv := a.lobby, a.kv
	a.mu.Unlock()
	if lb == nil {
		return errors.New("not in a lobby")
	}
	g, ok := lb.Games()[gameID]
	if !ok {
		log.Printf("join game: game %s not found", gameID)
		return errors.New("game not found")
	}
	opponentID := ""
	for _, p := range g.Players {
		if p.PlayerID != lb.PlayerID() {
			opponentID = p.PlayerID
			break
		}
	}

	res, err := lb.JoinGame(context.Background(), gameID, team)
	if err != nil {
		log.Printf("join game: %v", err)
		return err
	}

	e := engine.New(lb.GetJS(), gameID, lb.PlayerID(), opponentID, g.Mode, engine.ModePlayer, res.PlayerIdx, res.Team, res.TeamSlot)
	// Only the engine that decided the finish calls this. Its player stays on
	// the game-over screen like everyone else.
	e.OnGameFinished = func() {
		archive.ArchiveAndCleanup(context.Background(), lb.GetJS(), kv, e, lb, a.snapshotGamePlayers())
	}

	// The roster read again: it has us now.
	players := g.NormalizedSeats()
	if g2, ok := lb.Games()[gameID]; ok {
		players = g2.NormalizedSeats()
	}
	a.runEngine(e, players, string(g.Status))
	return nil
}

func (a *App) spectateGame(gameID string) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	g, ok := lb.Games()[gameID]
	if !ok {
		return
	}
	e := engine.New(lb.GetJS(), gameID, lb.PlayerID(), "", g.Mode, engine.ModeSpectator, 0, 0, 0)
	a.runEngine(e, g.NormalizedSeats(), string(g.Status))
}

// runEngine puts a new engine on the game screen and starts it.
func (a *App) runEngine(e *engine.Engine, players []lobby.PlayerSummary, status string) {
	e.OnStreamMsg = a.recordStreamMsg
	// Before the screen has e: pumpLobby pushes it newer rosters from then on.
	e.SetRoster(engineSeats(players))
	ctx, cancel := context.WithCancel(a.ctx)
	a.startGameScreen(e, ctx, cancel, players, status)
	go a.pumpEngine(ctx, e)
	if err := e.Start(); err != nil {
		log.Printf("engine start: %v", err)
	}
	if ctx.Err() != nil {
		e.Stop() // the screen was left before Start: its Stop had nothing to stop
	}
	a.invalidate()
}

// stopEngine stops a game screen's update pump and its engine, if it has one.
func stopEngine(e *engine.Engine, engCancel context.CancelFunc) {
	if engCancel != nil {
		engCancel()
	}
	if e != nil {
		e.Stop()
	}
}

// startGameScreen switches to the game screen on e, replacing (and stopping)
// any engine a double click left there.
func (a *App) startGameScreen(e *engine.Engine, engCtx context.Context, engCancel context.CancelFunc, players []lobby.PlayerSummary, status string) {
	a.mu.Lock()
	oldEng, oldCancel := a.eng, a.engCancel
	a.resetGame()
	a.eng = e
	a.engCancel = engCancel
	a.gamePlayers = players
	a.readyPlayers = players
	a.readyNote = ""
	if a.lobby != nil {
		if g, ok := a.lobby.Games()[e.GameID()]; ok {
			a.readyNote = g.ReadyBlocker()
		}
	}
	a.gameStatus = status
	// A rejoin may find our mark still set.
	a.myReady = slices.ContainsFunc(players, func(p lobby.PlayerSummary) bool { return p.PlayerID == e.PlayerID() && p.Ready })
	a.screen = screenGame
	nc := a.nc
	a.mu.Unlock()
	stopEngine(oldEng, oldCancel)
	a.startVoice(e, engCtx, nc) // not under a.mu: it opens the speakers
}

// resetGame clears what the game screen shows of a game, its log of messages
// and its board effects included. The rosters stay: an archiver still running
// reads them (snapshotGamePlayers). a.mu held.
func (a *App) resetGame() {
	a.score = 0
	a.level = game.MinLevel
	a.teamScores, a.teamLevels = nil, nil
	a.rtt = 0
	a.gameStatus = ""
	a.countdown = -1
	a.gameOver, a.gameOverNote, a.won = false, "", false
	a.fireworks = nil
	a.decidedAt, a.liveRank, a.liveOf, a.liveRankFinal = time.Time{}, 0, 0, false
	a.confirmLeave = false
	a.resetBoardFX()
	a.msgLog = nil
	a.resetMsgGroups()
}

// resetBoardFX clears every client-local board effect. a.mu held.
func (a *App) resetBoardFX() {
	a.flash = map[[2]int]time.Time{}
	a.casWant = map[[2]int]time.Time{}
	a.casKickAt = time.Time{}
	a.casKickFrom = [2]float64{}
	a.specFlash = map[int]map[[2]int]time.Time{}
	a.rowStrobes = map[int]rowStrobe{}
	a.specRowStrobes = map[int]map[int]rowStrobe{}
	a.specGarbageRows = map[int]int{}
	a.garbageRows = 0
	a.garbageSeen = false
	a.shakeStart = time.Time{}
}

func (a *App) toggleReady() {
	lb := a.getLobby()
	eng := a.getEngine()
	if lb == nil || eng == nil {
		return
	}
	// In an invite game a second completed table would run a second countdown. One
	// whose client quit stops ticking, and may be run again.
	a.mu.Lock()
	counting := a.countdown >= 0 && time.Since(a.countdownAt) < countdownStalled
	a.mu.Unlock()
	if g := lb.Games()[eng.GameID()]; counting && !g.Dynamic() {
		return
	}
	res, err := lb.ToggleReady(context.Background(), eng.GameID())
	if err != nil {
		log.Printf("toggle ready: %v", err)
		return
	}
	a.mu.Lock()
	a.myReady = res.MyReady
	a.readyPlayers = res.Players
	a.mu.Unlock()
	if res.AllReady {
		go runCountdown(lb, eng.GameID())
	}
	a.invalidate()
}

// runCountdown publishes 5..0 to the game's countdown subject, then starts it.
// It outlives the screen it was started from, so it keeps to lb's connection:
// the app's may be gone, or another server's, by then.
func runCountdown(lb *lobby.Lobby, gameID string) {
	ctx := context.Background()
	publish := func(seconds int) {
		data, _ := json.Marshal(map[string]int{"seconds": seconds})
		_, _ = lb.GetJS().Publish(ctx, config.CountdownSubject(gameID), data)
	}
	for i := 5; i > 0; i-- {
		publish(i)
		time.Sleep(1 * time.Second)
	}
	publish(0)
	time.Sleep(700 * time.Millisecond) // hold "GO!" on screen before the game starts
	lb.StartGame(ctx, gameID)
}

// gameAlive reports whether a listing's status is of a game that can still be
// (re)joined.
func gameAlive(s config.GameStatus) bool {
	switch s {
	case config.GameStatusCreated, config.GameStatusStarting, config.GameStatusInProgress:
		return true
	}
	return false
}

func rosterHas(g lobby.GameListing, playerID string) bool {
	return slices.ContainsFunc(g.Players, func(p lobby.PlayerSummary) bool { return p.PlayerID == playerID })
}

// leaveCurrentGame is a seated player's Back to Lobby. It clears our ready
// mark, and keeps the seat of a game still alive (the lobby row then offers
// Rejoin), except in a running open game, whose seats are anyone's.
//
// It asks InitialMode, not Mode: a topped-out player's engine is spectating
// already, but still holds a seat to settle.
func (a *App) leaveCurrentGame() {
	lb := a.getLobby()
	eng := a.getEngine()
	if lb != nil && eng != nil && eng.InitialMode() != engine.ModeSpectator {
		ctx := context.Background()
		gameID := eng.GameID()
		a.mu.Lock()
		wasReady := a.myReady
		metaStatus := config.GameStatus(a.gameStatus)
		a.mu.Unlock()
		if wasReady {
			if err := lb.SetReady(ctx, gameID, false); err != nil {
				log.Printf("clear ready on leave: %v", err)
			}
		}
		g, ok := lb.Games()[gameID]
		if ok && g.Dynamic() && metaStatus == config.GameStatusInProgress && rosterHas(g, lb.PlayerID()) {
			// The falling piece comes off the board before the seat is freed.
			eng.VacateOwnPiece(ctx)
			if err := lb.UnjoinGame(ctx, gameID); err != nil {
				log.Printf("leave open game: %v", err)
			}
		} else if releaseSeatOnLeave(g, ok, metaStatus, lb.PlayerID()) {
			_ = lb.LeaveGame(ctx, gameID)
		}
	}
	a.returnToLobby()
}

// currentGameOpen reports whether the game on screen is an open one: leaving
// it frees our seat.
func (a *App) currentGameOpen() bool {
	lb := a.getLobby()
	eng := a.getEngine()
	if lb == nil || eng == nil {
		return false
	}
	g, ok := lb.Games()[eng.GameID()]
	return ok && g.Dynamic()
}

// releaseSeatOnLeave decides whether leaving the game screen puts our presence
// back to "in lobby", or keeps us marked in-game (and un-invitable). A game
// just finished still looks alive in the listing until the archiver deletes
// it, hence the game meta's own status as well.
func releaseSeatOnLeave(g lobby.GameListing, found bool, metaStatus config.GameStatus, playerID string) bool {
	switch metaStatus {
	case config.GameStatusFinished, config.GameStatusArchived, config.GameStatusCancelled:
		return true
	}
	return !found || !gameAlive(g.Status) || !rosterHas(g, playerID)
}

// returnToLobby stops the game screen's engine and voice and goes back to the
// lobby. Safe to call more than once.
func (a *App) returnToLobby() {
	a.mu.Lock()
	eng, cancel, v := a.eng, a.engCancel, a.voice
	a.eng, a.engCancel = nil, nil
	a.voice, a.voiceRoom = nil, ""
	a.resetGame()
	if a.lobby != nil {
		a.screen = screenLobby
	} else {
		a.screen = screenLogin
	}
	a.mu.Unlock()

	stopEngine(eng, cancel)
	if v != nil {
		v.Stop()
	}
	a.invalidate()
}

// quit leaves the lobby and its server for the login screen. It blocks: off
// the UI goroutine.
func (a *App) quit() {
	a.mu.Lock()
	lb, lobbyCancel := a.lobby, a.lobbyCancel
	a.lobby, a.lobbyCancel = nil, nil
	a.screen = screenLogin
	a.connRefreshed = false // the connection page refreshes the favorites again
	a.mu.Unlock()
	a.stopVoice()
	leaveLobby(lb, lobbyCancel)
	a.disconnect()
	a.invalidate()
}

// leaveLobby stops a lobby, if there is one, deleting our presence first so
// that the others see us go now rather than at its TTL.
func leaveLobby(lb *lobby.Lobby, lobbyCancel context.CancelFunc) {
	if lb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		lb.Leave(ctx)
		cancel()
		lb.Stop()
	}
	if lobbyCancel != nil {
		lobbyCancel()
	}
}

func (a *App) sendChat(text string) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	if err := lb.SendChat(context.Background(), text); err != nil {
		log.Printf("send chat: %v", err)
	}
}

// sendGameChat sends a game screen's chat line to that game's chat, or to the
// lobby's if it starts with "@lobby".
func (a *App) sendGameChat(eng *engine.Engine, text string) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	if rest, ok := strings.CutPrefix(text, "@lobby"); ok {
		if rest = strings.TrimSpace(rest); rest != "" {
			a.sendChat(rest)
		}
		return
	}
	spectator := eng.Mode() != engine.ModePlayer
	if err := lb.SendGameChat(context.Background(), eng.GameID(), text, spectator); err != nil {
		log.Printf("send game chat: %v", err)
	}
}

// teardown stops everything when the window closes.
func (a *App) teardown() {
	a.mu.Lock()
	eng, engCancel := a.eng, a.engCancel
	lb, lobbyCancel := a.lobby, a.lobbyCancel
	nc, srv, web := a.nc, a.embSrv, a.webSrv
	gp := a.gamepad // not cleared: the frame reads it unlocked, and Stop is idempotent
	a.eng, a.lobby, a.nc, a.embSrv, a.webSrv = nil, nil, nil, nil, nil
	a.mu.Unlock()

	stopEngine(eng, engCancel)
	a.stopVoice()
	if gp != nil {
		gp.Stop()
	}
	leaveLobby(lb, lobbyCancel)
	if nc != nil {
		nc.Drain()
	}
	if srv != nil {
		srv.Shutdown()
	}
	if web != nil {
		web.Close()
	}
}
