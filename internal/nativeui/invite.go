package nativeui

import (
	"context"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/lobby"
)

// inviteChoice is one selectable player in the picker. Selecting sends the
// invitation at once and deselecting retracts it. sel is the toggle; in a teams
// game it is team instead ("" = not invited, else the team index).
type inviteChoice struct {
	playerID string
	name     string
	agent    bool
	sel      widget.Bool
	team     widget.Enum
	last     string    // the selection (seatChoice) already acted on
	declined time.Time // CreatedAt of the last invitation whose decline was applied
}

func (c *inviteChoice) set(choice string) {
	setSeatChoice(&c.sel, &c.team, choice)
	c.last = choice
}

// seatChoice reads a row's control: "" when not selected, else the team index,
// "0" in a game without teams.
func seatChoice(teams bool, sel *widget.Bool, team *widget.Enum) string {
	switch {
	case teams:
		return team.Value
	case sel.Value:
		return "0"
	}
	return ""
}

func setSeatChoice(sel *widget.Bool, team *widget.Enum, choice string) {
	sel.Value, team.Value = choice != "", choice
}

// inviteRowHeight is every picker row's minimum height (dp): that of a checkbox
// (26 + 2×2), so a row does not shrink when its control goes.
const inviteRowHeight = 30

type inviteRowStatus int

const (
	rowNone     inviteRowStatus = iota // not invited
	rowPending                         // invited, no answer yet
	rowDeclined                        // selecting again re-invites
	rowJoined                          // on the roster
	rowReady                           // on the roster and ready
)

func pickerRowStatus(g lobby.GameListing, invites []lobby.Invitation, playerID string) inviteRowStatus {
	for _, p := range g.Players {
		if p.PlayerID == playerID {
			if p.Ready {
				return rowReady
			}
			return rowJoined
		}
	}
	for _, inv := range invites {
		if inv.InviteeID == playerID {
			if inv.Declined {
				return rowDeclined
			}
			return rowPending
		}
	}
	return rowNone
}

// inviteSeatUsage counts the seats spoken for, by roster members and pending
// invitations: one entry per team in a teams game, a single one otherwise.
// teamCount is the picker's, as the listing may not have landed yet.
func inviteSeatUsage(g lobby.GameListing, invites []lobby.Invitation, teams bool, teamCount int) []int {
	n := make([]int, max(1, teamSlots(teams, teamCount)))
	bump := func(team int) {
		if !teams {
			team = 0
		}
		if team >= 0 && team < len(n) {
			n[team]++
		}
	}
	for _, p := range g.Players {
		bump(p.Team)
	}
	for _, inv := range invites {
		if !inv.Declined {
			bump(inv.Team)
		}
	}
	return n
}

// openInvitePicker creates the invite-only game and opens the picker over the
// lobby. The creator takes no seat unless they select themselves. Runs off the
// UI goroutine, as the create is a NATS round trip.
func (a *App) openInvitePicker(spec config.GameSpec) {
	// An invitation is an agent's explicit permission, so the cap is moot.
	spec.InviteOnly, spec.MaxAgents = true, 0
	spec = spec.Normalized()
	if gameID := a.createGame(spec); gameID != "" {
		// The listing itself may not have come back yet.
		a.reopenInvitePicker(lobby.GameListing{
			GameID: gameID, Mode: spec.Mode, PlayerCount: spec.PlayerCount,
			TeamCount: spec.TeamCount, TeamSize: spec.TeamSize, TeamNames: spec.TeamNames,
		})
	}
}

// reopenInvitePicker opens the picker for a game the creator already made. The
// widgets mirror the current invitations and seat, so that the handler sees no
// change to act on.
func (a *App) reopenInvitePicker(g lobby.GameListing) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	invites := lb.SentInvites(g.GameID)
	picker := make(map[string]*inviteChoice)
	reconcileInvitePicker(picker, lb.Players(), lb.PlayerID(), involved(g, invites))
	for _, inv := range invites {
		if c, ok := picker[inv.InviteeID]; ok && !inv.Declined {
			c.set(strconv.Itoa(inv.Team))
		}
	}
	own := ""
	if p, ok := g.SeatOf(lb.PlayerID()); ok {
		own = strconv.Itoa(p.Team)
	}

	a.mu.Lock()
	a.invitePickerGameID = g.GameID
	a.invitePicker = picker
	a.invitePickerMode = g.Mode
	a.invitePickerPC = g.PlayerCount
	a.invitePickerTS = g.TeamSize
	a.invitePickerTC = g.Teams()
	a.invitePickerNames = g.TeamNames
	a.invitePickerErr = ""
	setSeatChoice(&a.inviteSelfSel, &a.inviteSelfTeam, own)
	a.inviteSelfLastTeam = own
	a.mu.Unlock()
	a.invalidate()
}

// involved is the players on the game's roster or holding an invitation to it,
// a declined one included.
func involved(g lobby.GameListing, invites []lobby.Invitation) map[string]bool {
	ids := make(map[string]bool, len(g.Players)+len(invites))
	for _, p := range g.Players {
		ids[p.PlayerID] = true
	}
	for _, inv := range invites {
		ids[inv.InviteeID] = true
	}
	return ids
}

// reconcileInvitePicker updates picker in place from the live presence: it adds
// players in the lobby and drops those who left or joined another game, keeping
// the widgets of those who remain. keep holds the players involved with this
// game, who stay listed while their presence says "in game".
func reconcileInvitePicker(picker map[string]*inviteChoice, live map[string]lobby.PlayerPresence, self string, keep map[string]bool) {
	for id, p := range live {
		if id == self || (p.Status != lobby.StatusInLobby && !keep[id]) {
			continue
		}
		if _, ok := picker[id]; !ok {
			picker[id] = &inviteChoice{playerID: id, name: p.Name, agent: p.Agent}
		}
	}
	for id := range picker {
		if p, ok := live[id]; !keep[id] && (!ok || p.Status != lobby.StatusInLobby) {
			delete(picker, id)
		}
	}
}

// syncInvitePickerCandidates reconciles the open picker with the live lobby.
func (a *App) syncInvitePickerCandidates(g lobby.GameListing, invites []lobby.Invitation) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	keep, self, live := involved(g, invites), lb.PlayerID(), lb.Players()
	a.mu.Lock()
	if a.invitePicker != nil {
		reconcileInvitePicker(a.invitePicker, live, self, keep)
	}
	a.mu.Unlock()
}

// handleInvitePicker drives the picker each frame: it applies selection
// changes, dispatches Close and Cancel, and moves the creator to the game once
// it has filled. It reports whether the picker is open.
func (a *App) handleInvitePicker(gtx C) bool {
	a.mu.Lock()
	gameID := a.invitePickerGameID
	mode, pc, ts, tc := a.invitePickerMode, a.invitePickerPC, a.invitePickerTS, a.invitePickerTC
	a.mu.Unlock()
	if gameID == "" {
		return false
	}
	lb := a.getLobby()
	if lb == nil {
		a.closeInvitePicker()
		return false
	}
	teams := mode == config.ModeTeams
	g, haveListing := lb.Games()[gameID]
	invites := lb.SentInvites(gameID)

	// The game has filled and is starting: play or spectate it.
	if haveListing && g.PlayerCount > 0 && len(g.Players) >= g.PlayerCount {
		a.closeInvitePicker()
		if own, playing := g.SeatOf(lb.PlayerID()); playing {
			go a.joinGame(gameID, own.Team)
		} else {
			go a.spectateGame(gameID)
		}
		return false
	}

	a.syncInvitePickerCandidates(g, invites)

	if a.inviteCancelBtn.Clicked(gtx) {
		go a.cancelInviteGame(gameID, invites)
		a.closeInvitePicker()
		return true
	}
	if a.inviteCloseBtn.Clicked(gtx) {
		a.closeInvitePicker()
		return true
	}

	usage := inviteSeatUsage(g, invites, teams, tc)
	seats := pc
	if teams {
		seats = ts
	}
	setErr := func(msg string) {
		a.mu.Lock()
		a.invitePickerErr = msg
		a.mu.Unlock()
	}
	// changed reports whether a row's choice is new and has a seat free. One
	// without is put back, with an error.
	changed := func(choice, last string, putBack func(choice string)) bool {
		if choice == last {
			return false
		}
		team, _ := strconv.Atoi(choice)
		// Without the listing, joining still enforces the seats.
		if choice == "" || !haveListing || usage[team] < seats {
			return true
		}
		putBack(last)
		if teams {
			setErr(fmt.Sprintf("Team %s is full (joined + invited).", config.TeamName(a.invitePickerNames, team)))
		} else {
			setErr("All seats are taken (joined + invited).")
		}
		return false
	}

	// The creator's own seat.
	own := seatChoice(teams, &a.inviteSelfSel, &a.inviteSelfTeam)
	if changed(own, a.inviteSelfLastTeam, func(v string) { setSeatChoice(&a.inviteSelfSel, &a.inviteSelfTeam, v) }) {
		a.inviteSelfLastTeam = own
		setErr("")
		go a.selfSeat(gameID, own)
	}

	// Everyone else.
	a.mu.Lock()
	picker := a.invitePicker
	a.mu.Unlock()
	for id, c := range picker {
		switch pickerRowStatus(g, invites, id) {
		case rowJoined, rowReady:
			// The seat answers for them now. Clear the widget, so that they can
			// be invited again if they leave.
			c.set("")
			continue
		case rowDeclined:
			// A decline undoes the selection, once: it is still listed in the
			// first frames after the player is invited again.
			i := slices.IndexFunc(invites, func(inv lobby.Invitation) bool { return inv.InviteeID == id })
			if at := invites[i].CreatedAt; !at.Equal(c.declined) {
				c.declined = at
				c.set("")
			}
		}
		choice := seatChoice(teams, &c.sel, &c.team)
		if !changed(choice, c.last, c.set) {
			continue
		}
		c.last = choice
		if choice == "" {
			go a.uninvite(gameID, id)
			continue
		}
		setErr("")
		team, _ := strconv.Atoi(choice)
		go a.sendInvite(gameID, id, team) // a team change overwrites the invitation
	}
	return true
}

func (a *App) sendInvite(gameID, playerID string, team int) {
	lb := a.getLobby()
	if lb == nil {
		return
	}
	if err := lb.Invite(context.Background(), playerID, gameID, team); err != nil {
		log.Printf("send invite: %v", err)
	}
	a.invalidate()
}

// cancelInviteGame retracts the invitations, closing the invitees' pop-ups, and
// deletes the game.
func (a *App) cancelInviteGame(gameID string, invites []lobby.Invitation) {
	for _, inv := range invites {
		a.uninvite(gameID, inv.InviteeID)
	}
	a.deleteGame(gameID)
}

func (a *App) closeInvitePicker() {
	a.mu.Lock()
	a.invitePickerGameID = ""
	a.invitePicker = nil
	a.invitePickerErr = ""
	a.invitePickerPC, a.invitePickerTS, a.invitePickerTC = 0, 0, 0
	a.invitePickerNames = nil
	setSeatChoice(&a.inviteSelfSel, &a.inviteSelfTeam, "")
	a.inviteSelfLastTeam = ""
	a.mu.Unlock()
	a.invalidate()
}

// pickerView is what drawInvitePicker draws. The How to play tour hands in its
// own.
type pickerView struct {
	gameID     string
	picker     map[string]*inviteChoice
	mode       config.GameMode
	pc, ts, tc int
	err        string
	g          lobby.GameListing
	invites    []lobby.Invitation
	selfName   string
}

// invitePickerOverlay draws the open picker. handleInvitePicker dispatches its
// actions.
func (a *App) invitePickerOverlay(gtx C) D {
	a.mu.Lock()
	pv := pickerView{
		gameID: a.invitePickerGameID,
		picker: a.invitePicker,
		mode:   a.invitePickerMode, pc: a.invitePickerPC, ts: a.invitePickerTS, tc: a.invitePickerTC,
		err: a.invitePickerErr,
	}
	a.mu.Unlock()
	if pv.gameID == "" {
		return D{}
	}
	if lb := a.getLobby(); lb != nil {
		pv.g = lb.Games()[pv.gameID]
		pv.invites = lb.SentInvites(pv.gameID)
		pv.selfName = lb.PlayerName()
	}
	return a.drawInvitePicker(gtx, pv)
}

func (a *App) drawInvitePicker(gtx C, pv pickerView) D {
	ids := slices.Sorted(maps.Keys(pv.picker))
	teams := pv.mode == config.ModeTeams
	slots := teamSlots(teams, pv.tc)

	title := "INVITE PLAYERS"
	if teams {
		title = "INVITE PLAYERS TO TEAMS"
	}
	// usage counts joined and pending together.
	usage, joined := inviteSeatUsage(pv.g, pv.invites, teams, pv.tc), inviteSeatUsage(pv.g, nil, teams, pv.tc)
	var capLines []layout.FlexChild
	for t, used := range usage {
		line := ""
		if teams {
			line = fmt.Sprintf("Team %s  %d/%d seats — %d joined · %d invited · %d open",
				config.TeamName(a.invitePickerNames, t), used, pv.ts, joined[t], used-joined[t], pv.ts-used)
		} else {
			line = fmt.Sprintf("%d/%d seats filled — %d joined · %d invited · %d open",
				used, pv.pc, joined[t], used-joined[t], pv.pc-used)
		}
		if t > 0 {
			capLines = append(capLines, layout.Rigid(spacer(3)))
		}
		l := material.Label(a.th, unit.Sp(16), line)
		l.Color = colAccent
		l.Font.Weight = font.Bold
		capLines = append(capLines, layout.Rigid(l.Layout))
	}

	box := func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(13), title, colFg).Layout),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.body("Selecting a player invites them on the spot; deselecting retracts. You're hosting as a spectator — select yourself to take a seat and play too.", colMuted)),
			layout.Rigid(spacer(6)),
			layout.Rigid(func(gtx C) D { return layout.Flex{Axis: layout.Vertical}.Layout(gtx, capLines...) }),
			layout.Rigid(spacer(2)),
			layout.Rigid(func(gtx C) D {
				if pv.err == "" {
					return D{}
				}
				return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, a.body(pv.err, colErr))
			}),
			layout.Rigid(spacer(10)),
			layout.Rigid(a.tutMarked(tutPickerSelf, func(gtx C) D { return a.inviteSelfRow(gtx, pv.g, pv.selfName, slots) })),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.tutMarked(tutPickerOthers, func(gtx C) D {
				if len(ids) == 0 {
					return a.body("No other players are in the lobby right now.", colMuted)(gtx)
				}
				gtx.Constraints.Max.Y = gtx.Dp(240)
				// Overlay the scrollbar rather than reserve a lane for it, so
				// the checkboxes line up with the self row's above
				// (inviteCheckBoxColumn).
				l := material.List(a.th, &a.inviteList)
				l.AnchorStrategy = material.Overlay
				return l.Layout(gtx, len(ids), func(gtx C, i int) D {
					return a.inviteRow(gtx, pv.picker[ids[i]], pickerRowStatus(pv.g, pv.invites, ids[i]), slots)
				})
			})),
			layout.Rigid(spacer(14)),
			layout.Rigid(a.invitePickerFooter),
		)
	}
	return layout.Center.Layout(gtx, func(gtx C) D {
		gtx.Constraints.Max.X = modalW(gtx, 500)
		return a.tutMark(gtx, tutPicker, func(gtx C) D { return framedBox(gtx, 20, colAccent, box) })
	})
}

// inviteNameCell is a player and the state of their invitation, stacked where
// they do not fit on one line. A phone's picker leaves about 200 dp, and a
// wrapped status in a baseline-aligned row would draw over the text underneath.
func (a *App) inviteNameCell(name, status string, statusCol colorN) layout.Widget {
	return func(gtx C) D {
		if status == "" {
			return a.body(name, colFg)(gtx)
		}
		if a.bodyWidth(gtx, name)+gtx.Dp(8)+a.bodyWidth(gtx, status) <= gtx.Constraints.Max.X {
			return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
				layout.Rigid(a.body(name, colFg)),
				layout.Rigid(hSpacer(8)),
				layout.Rigid(a.body(status, statusCol)),
			)
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.body(name, colFg)),
			layout.Rigid(a.body(status, statusCol)),
		)
	}
}

// invitePickerFooter is the hint and the buttons, stacked where the hint would
// get less than 200 dp.
func (a *App) invitePickerFooter(gtx C) D {
	hint := a.body("The game starts on its own once every seat is filled and ready.", colMuted)
	buttons := func(cancel, close *widget.Clickable) layout.Widget {
		return hRow(8,
			func(gtx C) D { return a.dangerButton(gtx, cancel, "Cancel game") },
			func(gtx C) D { return a.secondaryButton(gtx, close, "Close") },
		)
	}
	// Measure throwaway buttons, so as not to spend the real ones' presses.
	btnW := measureWidget(gtx, buttons(new(widget.Clickable), new(widget.Clickable))).X
	real := buttons(&a.inviteCancelBtn, &a.inviteCloseBtn)
	if gtx.Constraints.Max.X-btnW-gtx.Dp(8) >= gtx.Dp(200) {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, hint),
			layout.Rigid(hSpacer(8)),
			layout.Rigid(real),
		)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(hint),
		layout.Rigid(spacer(10)),
		layout.Rigid(real),
	)
}

// inviteSelfRow is the pinned first row, the creator's own seat. Unselected,
// they host and spectate.
func (a *App) inviteSelfRow(gtx C, g lobby.GameListing, selfName string, teamCount int) D {
	st := rowNone
	if lb := a.getLobby(); lb != nil {
		st = pickerRowStatus(g, nil, lb.PlayerID())
	}
	status, statusCol := inviteStatusLabel(st)
	if st == rowNone {
		status = "spectating when the game starts"
	}
	return a.inviteLine(gtx, "You ("+selfName+")", status, statusCol,
		a.seatControl(&a.inviteSelfSel, "Play", &a.inviteSelfTeam, teamCount))
}

// inviteRow is one candidate: name, invitation status and selection control.
func (a *App) inviteRow(gtx C, c *inviteChoice, st inviteRowStatus, teamCount int) D {
	status, statusCol := inviteStatusLabel(st)
	control := a.seatControl(&c.sel, "Invite", &c.team, teamCount)
	if st == rowJoined || st == rowReady {
		control = func(gtx C) D { return D{} } // nothing to select or retract
	}
	return a.inviteLine(gtx, agentName(c.name, c.agent), status, statusCol, control)
}

func inviteStatusLabel(st inviteRowStatus) (string, colorN) {
	switch st {
	case rowPending:
		return "✉ invited — waiting…", colGold
	case rowDeclined:
		return "✕ declined", colErr
	case rowJoined:
		return "joined ✓", colNATSGreen
	case rowReady:
		return "joined · ready ✓", colNATSGreen
	}
	return "", colMuted
}

func (a *App) inviteLine(gtx C, name, status string, statusCol colorN, control layout.Widget) D {
	return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3), Left: unit.Dp(4), Right: unit.Dp(4)}.Layout(gtx, func(gtx C) D {
		gtx.Constraints.Min.Y = gtx.Dp(inviteRowHeight)
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, a.inviteNameCell(name, status, statusCol)),
			layout.Rigid(control),
		)
	})
}

// seatControl is a row's checkbox, or its team radios: "—" for no seat, then
// one per team.
func (a *App) seatControl(sel *widget.Bool, label string, team *widget.Enum, teamCount int) layout.Widget {
	if teamCount == 0 {
		return func(gtx C) D { return a.inviteCheckBoxColumn(gtx, a.checkBox(sel, label)) }
	}
	radios := []layout.Widget{a.radio(team, "", "—")}
	for t := range teamCount {
		radios = append(radios, a.radio(team, strconv.Itoa(t), config.TeamName(a.invitePickerNames, t)))
	}
	return hRow(6, radios...)
}

// inviteCheckBoxColumn lays the checkbox out in a column as wide as the widest
// one the picker shows. The box is drawn left of its label, so right-aligned
// checkboxes with different labels would not line up.
func (a *App) inviteCheckBoxColumn(gtx C, cb layout.Widget) D {
	w := func(label string) int { return measureWidget(gtx, a.checkBox(&a.inviteMeasure, label)).X }
	gtx.Constraints.Min.X = min(max(w("Play"), w("Invite")), gtx.Constraints.Max.X)
	return layout.W.Layout(gtx, cb)
}

// teamSlots is the picker's team count, 0 for a game without teams.
func teamSlots(teams bool, teamCount int) int {
	if !teams {
		return 0
	}
	return config.NormalizeTeamCount(teamCount)
}

// incomingInviteOverlay is the pop-up shown to an invited player, with the
// game's roster. handleIncomingInvite dispatches its buttons.
func (a *App) incomingInviteOverlay(gtx C, inv *lobby.Invitation) D {
	children := []layout.FlexChild{
		layout.Rigid(a.pixel(unit.Sp(13), "YOU'RE INVITED", colNATSGreen).Layout),
		layout.Rigid(spacer(12)),
		layout.Rigid(a.body(inviteMessage(inv), colFg)),
	}
	line := func(gap int, txt string, col colorN) {
		children = append(children, layout.Rigid(spacer(gap)), layout.Rigid(a.body(txt, col)))
	}
	if lb := a.getLobby(); lb != nil {
		if g, ok := lb.Games()[inv.GameID]; ok {
			line(10, fmt.Sprintf("%d/%d seats filled", len(g.Players), g.PlayerCount), colAccent)
			if len(g.Players) == 0 {
				line(4, "No one has joined yet.", colMuted)
			}
			for _, p := range g.Players {
				txt := "• " + agentName(p.Name, p.Agent)
				if g.Mode == config.ModeTeams {
					txt += " — team " + g.TeamName(p.Team)
				}
				if p.Ready {
					txt += " (ready ✓)"
				}
				line(4, txt, colMuted)
			}
		}
	}
	children = append(children,
		layout.Rigid(spacer(18)),
		layout.Rigid(hRow(10,
			func(gtx C) D { return a.secondaryButton(gtx, &a.inviteDeclineBtn, "Decline") },
			func(gtx C) D { return a.primaryButton(gtx, &a.inviteAcceptBtn, "Accept & Play") },
		)))
	return modalBox(gtx, 420, 22, colNATSGreen, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx, children...)
	})
}

func inviteMessage(inv *lobby.Invitation) string {
	switch inv.Mode {
	case config.ModeTeams:
		name := inv.TeamName
		if name == "" {
			name = teamName(inv.Team)
		}
		return fmt.Sprintf("%s invited you to a teams game — Team %s.", inv.FromName, name)
	case config.ModeCooperative:
		return fmt.Sprintf("%s invited you to a co-op game.", inv.FromName)
	default:
		return fmt.Sprintf("%s invited you to a competitive game.", inv.FromName)
	}
}

// handleIncomingInvite dispatches the pop-up's buttons. With several
// invitations pending it shows the oldest, and answering it surfaces the next.
// It reports whether one is pending.
func (a *App) handleIncomingInvite(gtx C) (*lobby.Invitation, bool) {
	lb := a.getLobby()
	if lb == nil {
		return nil, false
	}
	invs := lb.MyInvites()
	if len(invs) == 0 {
		return nil, false
	}
	inv := invs[0]
	if a.inviteAcceptBtn.Clicked(gtx) {
		go a.joinGame(inv.GameID, inv.Team) // joining consumes the invitation
		return nil, false
	}
	if a.inviteDeclineBtn.Clicked(gtx) {
		go func() {
			// The declined marker stays in the KV for the inviter to see. If
			// the game is gone, drop the stale invitation.
			if _, ok := lb.Games()[inv.GameID]; ok {
				_ = lb.DeclineInvite(context.Background(), inv.GameID)
			} else {
				_ = lb.DismissInvite(context.Background(), inv.GameID)
			}
		}()
		return nil, false
	}
	return &inv, true
}
