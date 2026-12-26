package nativeui

// Pinning and sharing. A pin is a lobby KV entry (config.LobbyPinKey) that
// keeps a replay from the archivers' purge until someone unpins it. A share
// link is a join page URL that names the server and a replay or an open game
// (webdist.ReplayLink, GameLink); opening one lands on that replay, or takes a
// free seat in that game.

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"

	"jetris/internal/config"
	"jetris/internal/lobby"
	"jetris/internal/prefs"
	"jetris/internal/qr"
	"jetris/internal/webdist"
)

// shareCopiedFor is how long the Copy link button reports a copy.
const shareCopiedFor = 2 * time.Second

// linkedReplayWait bounds the wait for a linked game's archive record.
var linkedReplayWait = 15 * time.Second

// linkedJoinWait bounds the wait for a linked game's listing. The KV's initial
// load normally completes before the lobby is drawn; this covers one that timed
// out.
var linkedJoinWait = 5 * time.Second

// replayPinned reports whether gameID's replay is pinned, following the KV
// live.
func (a *App) replayPinned(gameID string) bool {
	lb := a.getLobby()
	return lb != nil && lb.IsPinned(gameID)
}

// isPinned is replayPinned for the history on screen; the tour's has no pins.
func (a *App) isPinned(gameID string) bool { return !a.tutorialUp() && a.replayPinned(gameID) }

// togglePin pins or unpins a game's replay, off the UI goroutine. The pin is
// keyed by game ID, so it can precede the archive record. The screen follows
// the lobby's watcher, not the click; report gets a failure's message.
func (a *App) togglePin(gameID string, report func(msg string)) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	verb, change := "pin", lb.PinReplay
	if lb.IsPinned(gameID) {
		verb, change = "unpin", lb.UnpinReplay
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := change(ctx, gameID); err != nil {
			log.Printf("replay %s: %s: %v", gameID, verb, err)
			report(fmt.Sprintf("Couldn't %s the replay: %v", verb, err))
		}
		a.invalidate()
	}()
}

// setGameOverNote puts a line under the game-over box's buttons.
func (a *App) setGameOverNote(msg string) {
	a.mu.Lock()
	a.gameOverNote = msg
	a.mu.Unlock()
	a.invalidate()
}

// replayShareLink builds the link to a game's replay, or says why there is
// none.
func (a *App) replayShareLink(gameID string) (link, why string) {
	page, server, name, why := a.shareLinkParts()
	if why != "" {
		return "", why
	}
	return linkOrWhy(webdist.ReplayLink(page, server, name, gameID))
}

// gameShareLink builds the link into an open game, or says why there is none.
func (a *App) gameShareLink(gameID string) (link, why string) {
	page, server, name, why := a.shareLinkParts()
	if why != "" {
		return "", why
	}
	return linkOrWhy(webdist.GameLink(page, server, name, gameID))
}

// shareLinkParts returns the page, the server's WebSocket address and the
// server's name for a share link, or why there is no link. The LAN party's own
// are used only while this session is in the party: its servers outlive the
// connection, and a host who moved on shares the other server's games.
func (a *App) shareLinkParts() (page, server, name, why string) {
	a.mu.Lock()
	hosting := a.usingEmbedded
	nc, connName, connURL := a.nc, a.connName, a.connURL
	favorites := slices.Clone(a.favorites)
	a.mu.Unlock()
	if hosting {
		if page, server, name, ok := a.lanLinkParts(); ok {
			return page, server, name, ""
		}
	}
	// What the connection reached, else the lobby header's URL, else its name
	// when that is a URL (connectionParts).
	dialed := ""
	if nc != nil {
		dialed = stripURLUserinfo(nc.ConnectedUrl())
	}
	dialed = cmp.Or(dialed, connURL)
	if dialed == "" && strings.Contains(connName, "://") {
		dialed = connName
	}
	if dialed == "" {
		return "", "", "", "Not connected to a server."
	}
	page = cmp.Or(currentPageURL(), webdist.DefaultPage)
	// A context's name means nothing to whoever opens the link.
	label := ""
	if connURL != "" && !strings.HasPrefix(connName, "context ") {
		label = connName
	}
	u, err := url.Parse(dialed)
	if err != nil {
		return "", "", "", "The server's address could not be read: " + err.Error()
	}
	if u.Scheme == "ws" || u.Scheme == "wss" {
		return page, dialed, label, ""
	}
	if sibling, ok := webSocketSibling(u.Hostname(), favorites); ok {
		return page, sibling.URL, cmp.Or(label, sibling.Label), ""
	}
	return "", "", "", fmt.Sprintf("This server was reached over %s://, and a browser can only reach a game through the server's WebSocket (ws:// or wss://) address, which isn't known here. Bookmark the server's WebSocket address in the server browser, or connect through it, and share again.", u.Scheme)
}

// linkOrWhy turns a link builder's result into the modal's link or its reason.
func linkOrWhy(link string, err error) (string, string) {
	if err != nil {
		return "", "No share link: " + err.Error()
	}
	return link, ""
}

// webSocketSibling finds a favorite that dials host over WebSocket, as the
// official servers are bookmarked both ways. The shipped defaults are searched
// too: a deleted one still tells the truth about its server.
func webSocketSibling(host string, favorites []prefs.Favorite) (prefs.Favorite, bool) {
	if host == "" {
		return prefs.Favorite{}, false
	}
	for _, f := range append(favorites, prefs.DefaultFavorites()...) {
		u, err := url.Parse(f.URL)
		if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") {
			continue
		}
		if strings.EqualFold(u.Hostname(), host) {
			return f, true
		}
	}
	return prefs.Favorite{}, false
}

// openShareFor opens the share modal for a game's replay.
func (a *App) openShareFor(gameID string) {
	link, why := a.replayShareLink(gameID)
	a.openShareModal("SHARE THIS REPLAY", link, why,
		"Anyone who opens the link — or scans the code — watches this replay in their browser, on this server. No name to type: they watch as a Watcher_.")
}

// openGameShare opens the share modal for an open game.
func (a *App) openGameShare(gameID string) {
	link, why := a.gameShareLink(gameID)
	a.openShareModal("SHARE THIS GAME", link, why,
		"Anyone who opens the link — or scans the code — is told they are about to join game "+shortID(gameID)+" on this server, asked for a name (blank plays anonymously), and lands straight in the game, in a free seat — for as long as the game is open and has one.")
}

// openShareModal opens the share modal with a link or, when link is "", why
// there is none. The QR code is encoded here, not on every frame.
func (a *App) openShareModal(title, link, why, note string) {
	a.shareScreen = a.getScreen()
	a.shareTitle, a.shareNote = title, note
	a.shareLink, a.shareWhy, a.shareCode = link, why, nil
	if link != "" {
		a.shareCode, _ = qr.Encode([]byte(link))
	}
	a.shareCopiedAt = time.Time{}
	a.shareOpen = true
}

// handleShareModal dispatches the modal's buttons and reports whether it is
// still up.
func (a *App) handleShareModal(gtx C) bool {
	if !a.shareOpen {
		return false
	}
	if a.shareOKBtn.Clicked(gtx) {
		a.shareOpen = false
	}
	if a.shareCopyBtn.Clicked(gtx) && a.shareLink != "" {
		a.shareCopyOK = copyText(gtx, a.shareLink)
		a.shareCopiedAt = gtx.Now
	}
	return a.shareOpen
}

// handleReplayActions dispatches the replay screen's Pin and Share and reports
// whether the share modal is up.
func (a *App) handleReplayActions(gtx C, rv *replayView) (modal bool) {
	if a.shareOpen {
		return a.handleShareModal(gtx)
	}
	if a.replayPinBtn.Clicked(gtx) {
		a.togglePin(rv.rec.GameID, func(msg string) { a.setReplayErr(rv, msg) })
	}
	if a.replayShareBtn.Clicked(gtx) {
		a.openShareFor(rv.rec.GameID)
	}
	return a.shareOpen
}

// handleGameOverActions is handleReplayActions for the game-over box.
func (a *App) handleGameOverActions(gtx C, gameID string) (modal bool) {
	if a.shareOpen {
		return a.handleShareModal(gtx)
	}
	if a.gameOverPinBtn.Clicked(gtx) {
		a.togglePin(gameID, a.setGameOverNote)
	}
	if a.gameOverShareBtn.Clicked(gtx) {
		a.openShareFor(gameID)
	}
	return a.shareOpen
}

// gameOverActions is the button row under a result box, a player's or a
// spectator's. A game still running for the others has no replay yet, so it
// offers only Back.
func (a *App) gameOverActions(gtx C, view gameView) D {
	back := func(gtx C) D { return a.secondaryButton(gtx, &a.backBtn, "Back to Lobby") }
	if !view.finished {
		return back(gtx)
	}
	pin := func(gtx C) D {
		label := "Pin"
		if view.pinned {
			label = "Unpin"
		}
		return a.secondaryButton(gtx, &a.gameOverPinBtn, label)
	}
	share := func(gtx C) D { return a.secondaryButton(gtx, &a.gameOverShareBtn, "Share") }
	under := func(top, bottom layout.Widget) layout.Widget {
		return func(gtx C) D {
			return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(top), layout.Rigid(spacer(8)), layout.Rigid(bottom))
		}
	}
	row := hRow(8, pin, share, back)
	if a.form.compact {
		// A phone's box has no width for three.
		row = under(hRow(8, pin, share), back)
	}
	if view.gameOverNote != "" {
		row = under(row, a.body(view.gameOverNote, colErr))
	}
	return row(gtx)
}

// shareModalOver stacks the share modal over a scrimmed screen.
func (a *App) shareModalOver(gtx C, screen layout.Widget) D {
	return a.modalOver(gtx, screen, a.shareOverlay)
}

// shareOverlay is the share modal. The replay screen draws it while holding
// App.mu, so it reads only what openShareModal stored.
func (a *App) shareOverlay(gtx C) D {
	copyLabel := "Copy link"
	if !a.shareCopiedAt.IsZero() && gtx.Now.Sub(a.shareCopiedAt) < shareCopiedFor {
		copyLabel = "Copied!"
		if !a.shareCopyOK {
			copyLabel = "Couldn't copy"
		}
		animate(gtx) // to revert the label
	}
	return modalBox(gtx, 520, 22, colNATSGreen, func(gtx C) D {
		side := max(min(gtx.Constraints.Max.X, gtx.Constraints.Max.Y-gtx.Dp(260)), gtx.Dp(120))
		kids := []layout.FlexChild{
			layout.Rigid(a.pixel(unit.Sp(13), a.shareTitle, colNATSGreen).Layout),
			layout.Rigid(spacer(14)),
		}
		if a.shareLink == "" {
			kids = append(kids,
				layout.Rigid(a.body(a.shareWhy, colErr)),
				layout.Rigid(spacer(16)),
				layout.Rigid(func(gtx C) D { return a.primaryButton(gtx, &a.shareOKBtn, "OK") }),
			)
		} else {
			kids = append(kids,
				layout.Rigid(func(gtx C) D {
					if a.shareCode == nil {
						return a.body("The link is too long for a QR code — copy it instead.", colErr)(gtx)
					}
					return drawQR(gtx, a.shareCode, side)
				}),
				layout.Rigid(spacer(12)),
				layout.Rigid(a.body(a.shareLink, colFg)),
				layout.Rigid(spacer(8)),
				layout.Rigid(a.body(a.shareNote, colMuted)),
				layout.Rigid(spacer(16)),
				layout.Rigid(hRow(12,
					func(gtx C) D { return a.primaryButton(gtx, &a.shareCopyBtn, copyLabel) },
					func(gtx C) D { return a.secondaryButton(gtx, &a.shareOKBtn, "OK") },
				)),
			)
		}
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx, kids...)
	})
}

// takeLinkedReplay returns the replay a link (or --replay) asked for, once, so
// that playing again from the login screen lands in the lobby.
func (a *App) takeLinkedReplay() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.linkedReplay
	a.linkedReplay = ""
	return id
}

// inLobbyWithin calls try every 100 ms until it is done, while the player stays
// in lb. A link's game that has not shown up after wait is reported there as
// missing.
func (a *App) inLobbyWithin(lb *lobby.Lobby, wait time.Duration, missing string, try func() (done bool)) {
	deadline := time.Now().Add(wait)
	for {
		if a.ctx != nil && a.ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		still := a.lobby == lb && a.screen == screenLobby
		a.mu.Unlock()
		if !still || try() {
			return
		}
		if time.Now().After(deadline) {
			a.setLobbyErr(missing)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// openLinkedReplay opens a linked replay once its archive record arrives, or
// reports in the lobby that it never did. Off the UI goroutine.
func (a *App) openLinkedReplay(gameID string) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	missing := "No game " + gameID + " in this server's history — the replay link may be for another server."
	a.inLobbyWithin(lb, linkedReplayWait, missing, func() bool {
		rec, ok := lb.ArchiveFor(gameID)
		if ok {
			a.startReplay(rec)
		}
		return ok
	})
}

// takeLinkedJoin is takeLinkedReplay for a game's link (or --join).
func (a *App) takeLinkedJoin() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.linkedJoin
	a.linkedJoin = ""
	return id
}

// linkedJoinGame is the game a link asked to join, while that is still ahead.
func (a *App) linkedJoinGame() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.linkedJoin
}

// openLinkedGame joins a linked game once the lobby lists it, or reports in the
// lobby why it could not. Off the UI goroutine.
func (a *App) openLinkedGame(gameID string) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	missing := "No game " + gameID + " on this server — it may be over, or the link may be for another server."
	a.inLobbyWithin(lb, linkedJoinWait, missing, func() bool {
		g, ok := lb.Games()[gameID]
		if !ok {
			return false
		}
		team, why := linkedJoinTeam(g, lb.PlayerID(), a.invitedTo(gameID))
		if why == "" {
			if err := a.joinGame(gameID, team); err != nil {
				why = fmt.Sprintf("Couldn't join game %s: %v.", shortID(gameID), err)
			}
		}
		if why != "" {
			a.setLobbyErr(why)
		}
		return true
	})
}

// setLobbyErr sets the red line under the lobby banner.
func (a *App) setLobbyErr(msg string) {
	a.mu.Lock()
	a.lobbyErr = msg
	a.mu.Unlock()
	a.invalidate()
}

// linkedJoinTeam is the team a link's landing joins, the emptiest one with room
// in a teams game and 0 elsewhere, or why g takes no seat from this player. The
// gating is the lobby row's (joinGating), spelled out.
func linkedJoinTeam(g lobby.GameListing, me string, invited bool) (team int, why string) {
	short := shortID(g.GameID)
	full := fmt.Sprintf("Game %s is full — spectate it from its row, or wait for a seat to free up.", short)
	if rosterHas(g, me) {
		return 0, "" // joinGame rejoins the seat already held
	}
	if g.InviteOnly && me != g.CreatorID && !invited {
		return 0, fmt.Sprintf("Game %s is invite only — ask its creator for an invitation.", short)
	}
	joinable, canJoin := joinGating(g)
	if !joinable {
		if gameAlive(g.Status) {
			return 0, fmt.Sprintf("Game %s isn't taking players any more.", short)
		}
		return 0, fmt.Sprintf("Game %s is over.", short)
	}
	if !canJoin {
		return 0, full
	}
	if g.Mode != config.ModeTeams {
		return 0, ""
	}
	team = -1
	for t := range g.Teams() {
		if n := g.TeamMemberCount(t); n < g.TeamSize && (team < 0 || n < g.TeamMemberCount(team)) {
			team = t
		}
	}
	if team < 0 {
		return 0, full
	}
	return team, ""
}

// lanLinkParts returns the parts of the LAN party's join link, ok false while
// no party is up. The party runs on after this session leaves it, so whoever
// wants the link for where the session is must check usingEmbedded first.
func (a *App) lanLinkParts() (page, server, name string, ok bool) {
	a.mu.Lock()
	httpAddr, wsAddr, embName, scheme := a.embHTTPAddr, a.embWSAddr, a.embName, a.embHTTPScheme
	a.mu.Unlock()
	if httpAddr == "" || wsAddr == "" {
		return "", "", "", false
	}
	// An https page proxies the WebSocket on its own origin (webdist.Options),
	// so the guest's one accepted certificate covers both.
	page, server = "http://"+httpAddr+"/", "ws://"+wsAddr
	if scheme == "https" {
		page, server = "https://"+httpAddr+"/", "wss://"+httpAddr
	}
	return page, server, embeddedNameOrDefault(embName), true
}
