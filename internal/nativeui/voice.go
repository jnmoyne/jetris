package nativeui

import (
	"cmp"
	"context"
	"fmt"
	"image"
	"log"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget/material"

	"github.com/nats-io/nats.go"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
	"jetris/internal/prefs"
	"jetris/internal/render"
	"jetris/internal/voice"
)

// The App's half of the voice chat (internal/voice). There is one session at a
// time, a.voice (under a.mu), for the room of the screen that is up: the game's
// from startGameScreen to returnToLobby, or config.LobbyVoiceRoom while the lobby
// is up (reconcileVoice). The last session is stopped before the next one opens,
// so that no room is heard from another and the device has one user.
//
// The mic button's setting (micOn) carries over from room to room, but a fresh
// connection starts muted (initLobby). The other settings go into the session
// every frame as atomics (voiceFrame): neither the audio thread nor a NATS
// callback ever waits for the UI.

// voiceChanEnum's values.
const (
	voiceChanTeam = "team"
	voiceChanAll  = "all"
)

// gateRange maps the GATE slider onto prefs.Voice.GateDb, a dB a detent.
var gateRange = knobRange{prefs.MinGateDb, prefs.MaxGateDb, 1}

// SetVoice applies the saved voice settings, before Run.
func (a *App) SetVoice(p prefs.Voice) {
	a.voiceGateDb = min(max(p.GateDb, prefs.MinGateDb), prefs.MaxGateDb)
	a.voiceGateFloat.Value = gateRange.pos(a.voiceGateDb)
	a.voiceListenCb.Value = p.Listen
	a.voiceListenWas = p.Listen
	a.mu.Lock()
	a.voicePrefs = prefs.Voice{GateDb: a.voiceGateDb, Listen: p.Listen}
	a.mu.Unlock()
}

// persistVoice saves the gate and "Play voice", silently if it fails.
func (a *App) persistVoice() {
	p := prefs.Voice{GateDb: a.voiceGateDb, Listen: a.voiceListenCb.Value}
	a.mu.Lock()
	a.voicePrefs = p
	a.mu.Unlock()
	if a.voiceSave != nil {
		_ = a.voiceSave(p)
	}
}

// getVoice is the screen's session, nil if it has none.
func (a *App) getVoice() *voice.Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.voice
}

func (a *App) voiceChannel() voice.Channel {
	if a.voiceChanEnum.Value == voiceChanAll {
		return voice.ChannelAll
	}
	return voice.ChannelTeam
}

// startVoice replaces the screen's session with the game e's, on the team's room
// if the seat has one. nc may be nil, for an offline session (the tests). Without
// a.mu: opening the speakers takes tens of milliseconds.
func (a *App) startVoice(e *engine.Engine, ctx context.Context, nc *nats.Conn) {
	a.stopVoice()
	spectator := e.InitialMode() == engine.ModeSpectator
	team := -1
	if e.GameMode() == config.ModeTeams && !spectator {
		team = e.TeamIdx()
	}
	a.openVoice(ctx, nc, voice.Config{GameID: e.GameID(), PlayerID: e.PlayerID(), Team: team, Spectator: spectator},
		func() bool { return a.eng == e })
}

// openVoice starts a session with the player's settings and makes it the
// screen's, unless wanted (called with a.mu held) says that the player has left
// meanwhile, or another session has taken the slot. A device that does not open
// shows in the session's status line.
func (a *App) openVoice(ctx context.Context, nc *nats.Conn, cfg voice.Config, wanted func() bool) {
	a.mu.Lock()
	cfg.GateDb, cfg.Listen, cfg.OnChange = a.voicePrefs.GateDb, a.voicePrefs.Listen, a.invalidate
	micOn := a.micOn
	a.mu.Unlock()
	s := voice.New(cfg, a.voiceDevice())
	if err := s.Start(ctx, nc); err != nil {
		log.Printf("voice: %v", err)
	}
	a.mu.Lock()
	install := wanted() && a.voice == nil
	if install {
		a.voice, a.voiceRoom = s, cfg.GameID
	}
	a.mu.Unlock()
	if !install {
		s.Stop()
		return
	}
	if micOn {
		s.SetMuted(false)
	}
	a.invalidate()
}

func (a *App) stopVoice() {
	a.mu.Lock()
	v := a.voice
	a.voice, a.voiceRoom = nil, ""
	a.mu.Unlock()
	if v != nil {
		v.Stop()
	}
}

// reconcileVoice, every frame, starts the lobby's session when the lobby is up
// without one, and stops it on a screen with no room (a replay, the archive, the
// login).
func (a *App) reconcileVoice() {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch a.screen {
	case screenLobby:
		if a.lobby != nil && a.voice == nil && !a.voiceStarting {
			a.voiceStarting = true
			go a.startLobbyVoice()
		}
	case screenGame:
	default:
		if a.voice != nil && a.voiceRoom == config.LobbyVoiceRoom {
			go a.voice.Stop()
			a.voice, a.voiceRoom = nil, ""
		}
	}
}

func (a *App) startLobbyVoice() {
	a.mu.Lock()
	lb, nc := a.lobby, a.nc
	a.mu.Unlock()
	if lb != nil {
		a.openVoice(cmp.Or(a.ctx, context.Background()), nc,
			voice.Config{GameID: config.LobbyVoiceRoom, PlayerID: lb.PlayerID(), Team: -1},
			func() bool { return a.screen == screenLobby && a.lobby == lb })
	}
	a.mu.Lock()
	a.voiceStarting = false
	a.mu.Unlock()
}

// toggleMic flips the microphone, for this session and those that follow (micOn).
// It must run in the click's own frame: a browser opens a microphone only on the
// player's gesture. It does nothing while the speakers are still opening.
func (a *App) toggleMic() {
	v := a.getVoice()
	if v == nil {
		return
	}
	v.SetMuted(!v.Muted())
	a.mu.Lock()
	a.micOn = !v.Muted()
	a.mu.Unlock()
}

// voiceFrame hands the session this frame's settings and takes its state.
func (a *App) voiceFrame(channel voice.Channel) voice.Snapshot {
	v := a.getVoice()
	if v == nil {
		return voice.Snapshot{Muted: true}
	}
	v.SetGateDb(a.voiceGateDb)
	v.SetListen(a.voiceListenCb.Value)
	v.SetChannel(channel)
	return v.Snapshot()
}

// voiceRepaints asks for the frames a snapshot needs: the one that drops a
// speaker mark, and the next while the level meter is moving.
func voiceRepaints(gtx C, v voice.Snapshot, meterShown bool) {
	if !v.NextExpiry.IsZero() {
		gtx.Execute(op.InvalidateCmd{At: v.NextExpiry})
	}
	if v.Capturing && meterShown {
		animate(gtx)
	}
}

// micButton is the bar's microphone switch: slashed in red while muted (greyed if
// there is no microphone), plain while open, green while transmitting.
func (a *App) micButton(gtx C, v voice.Snapshot) D {
	bg, fg, slash := colPanel, colAccent, colErr
	switch {
	case v.Opening:
		fg, slash = colMuted, colTransparent
	case !v.Muted && v.Talking:
		bg, fg, slash = colGo, colBg, colTransparent
	case !v.Muted:
		slash = colTransparent
	case v.Err != "":
		fg = colMuted
	}
	return a.barButtonIcon(gtx, &a.barMicBtn, bg, func(gtx C) D {
		return micIcon(gtx, gtx.Metric.PxToDp(gtx.Constraints.Max.X*3/5), fg, slash)
	})
}

// speakerMark is the mark beside a name while that player is heard, green in the
// team's room and blue in everyone's.
func (a *App) speakerMark(v voice.Snapshot, id string, size unit.Dp) layout.Widget {
	return func(gtx C) D {
		sp, ok := v.Speaking(id)
		if !ok {
			return D{}
		}
		return layout.Inset{Left: unit.Dp(6)}.Layout(gtx, glyphWidget(glyphSpeaker, size, speakerColor(sp)))
	}
}

func speakerColor(sp voice.Speaker) colorN {
	if sp.Team >= 0 {
		return colGo
	}
	return colAccent
}

// voiceRoomName is the room the player's voice goes to.
func (a *App) voiceRoomName(eng *engine.Engine, v voice.Snapshot) string {
	if v.HasTeam && v.Channel == voice.ChannelTeam {
		return "TEAM " + eng.TeamName(eng.TeamIdx())
	}
	return "ALL"
}

// voiceSection is the menu's VOICE section. The gate is a widget.Float, which is
// drag-only, so that setting it never takes the keys from the board.
func (a *App) voiceSection(gtx C, v voice.Snapshot, room string) D {
	status, col := "muted · tap the mic to talk", colMuted
	switch {
	case v.Err != "":
		status, col = v.Err, colErr
	case v.Opening:
		status = "opening the microphone…"
	case v.Talking:
		status, col = "TRANSMITTING → "+room, colGo
	case !v.Muted:
		status, col = "mic open → "+room, colFg
	}

	if a.voiceGateFloat.Update(gtx) {
		a.voiceGateDb = gateRange.value(a.voiceGateFloat.Value)
		a.voiceGateFloat.Value = gateRange.pos(a.voiceGateDb) // the thumb jumps to the detent
		a.voiceDirty = true
	}
	if a.voiceDirty && !a.voiceGateFloat.Dragging() {
		a.voiceDirty = false
		a.persistVoice()
	}
	if a.voiceListenCb.Value != a.voiceListenWas {
		a.voiceListenWas = a.voiceListenCb.Value
		a.persistVoice()
	}

	children := []layout.FlexChild{
		layout.Rigid(a.header("VOICE")),
		layout.Rigid(func(gtx C) D { return a.pixelLabelFit(gtx, unit.Sp(8), status, col) }),
	}
	if v.Capturing {
		children = append(children,
			layout.Rigid(spacer(6)),
			layout.Rigid(func(gtx C) D { return voiceMeter(gtx, v) }),
		)
	}
	gate := "  OPEN"
	if a.voiceGateDb > 0 {
		gate = fmt.Sprintf("%2d dB", a.voiceGateDb)
	}
	children = append(children,
		layout.Rigid(spacer(6)),
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					gtx.Constraints.Min.X = gtx.Dp(50)
					return a.pixelLabelFit(gtx, unit.Sp(10), "GATE", colFg)
				}),
				layout.Flexed(1, func(gtx C) D {
					gtx.Constraints.Max.Y = gtx.Dp(20) // a row, not a touch target
					s := material.Slider(a.th, &a.voiceGateFloat)
					s.Color = colAccent
					return s.Layout(gtx)
				}),
				layout.Rigid(hSpacer(6)),
				layout.Rigid(func(gtx C) D {
					return a.pixelLabelFit(gtx, unit.Sp(10), gate, colMuted)
				}),
			)
		}),
		layout.Rigid(spacer(4)),
		layout.Rigid(func(gtx C) D {
			cb := material.CheckBox(a.th, &a.voiceListenCb, "Play voice")
			cb.Color = colFg
			cb.IconColor = colAccent
			return cb.Layout(gtx)
		}),
	)
	if v.HasTeam {
		row := func(value, label string) layout.Widget {
			return func(gtx C) D {
				rb := material.RadioButton(a.th, &a.voiceChanEnum, value, label)
				rb.Color = colFg
				rb.IconColor = colAccent
				rb.TextSize = unit.Sp(12)
				rb.Size = unit.Dp(18)
				return rb.Layout(gtx)
			}
		}
		children = append(children,
			layout.Rigid(spacer(4)),
			layout.Rigid(row(voiceChanTeam, "Team only")),
			layout.Rigid(row(voiceChanAll, "Everyone")),
		)
	}
	return a.tutMark(gtx, tutVoice, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	})
}

// voiceMeter is the level on a -80..0 dBFS scale, green while the gate is open,
// with a gold tick where it opens.
func voiceMeter(gtx C, v voice.Snapshot) D {
	w, h := gtx.Constraints.Max.X, gtx.Dp(10)
	pos := func(db float32) int {
		return int(min(max((db+80)/80, 0), 1) * float32(w))
	}
	fillRect(gtx.Ops, image.Rect(0, 0, w, h), colBorder)
	fill := colMuted
	if v.Talking {
		fill = colGo
	}
	fillRect(gtx.Ops, image.Rect(0, 0, pos(v.LevelDb), h), fill)
	tick := pos(v.ThresholdDb)
	fillRect(gtx.Ops, image.Rect(max(tick-gtx.Dp(1), 0), 0, tick+gtx.Dp(1), h), colGold)
	return D{Size: image.Pt(w, h)}
}

// gameSpeakerName names a speaker in their board's color, or by ID one who has no
// seat.
func gameSpeakerName(view gameView) func(id string) (string, colorN) {
	return func(id string) (string, colorN) {
		for i, p := range view.players {
			if p.PlayerID == id {
				return agentName(p.Name, p.Agent), render.PlayerColorRGBA(i)
			}
		}
		return id, colMuted
	}
}

func lobbySpeakerName(players []lobby.PlayerPresence) func(id string) (string, colorN) {
	return func(id string) (string, colorN) {
		for _, p := range players {
			if p.PlayerID == id {
				return agentName(p.Name, p.Agent), colFg
			}
		}
		return id, colMuted
	}
}

// voiceStrip names whoever is heard right now, for when the menu is put away.
func (a *App) voiceStrip(gtx C, v voice.Snapshot, nameOf func(id string) (string, colorN)) D {
	if len(v.Speakers) == 0 {
		return D{}
	}
	gtx.Constraints.Min = image.Point{}
	return background(gtx, withAlpha(colPanel, 0.85), func(gtx C) D {
		return layout.UniformInset(unit.Dp(6)).Layout(gtx, func(gtx C) D {
			var rows []layout.FlexChild
			for _, sp := range v.Speakers {
				name, col := nameOf(sp.ID)
				rows = append(rows, layout.Rigid(func(gtx C) D {
					return layout.Inset{Top: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
						return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(glyphWidget(glyphSpeaker, unit.Dp(10), speakerColor(sp))),
							layout.Rigid(hSpacer(4)),
							layout.Rigid(a.pixel(unit.Sp(8), name, col).Layout),
						)
					})
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})
}
