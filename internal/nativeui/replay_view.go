package nativeui

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget/material"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// replayBoard is one board of a replay, as of the playhead (replayView.seek).
type replayBoard struct {
	label        string
	idx          int // the player's or team's, for coloring; -1 for the shared board
	width        int
	height       int // total rows (headroom + visible)
	visibleStart int
	rows         []game.Row
}

func newReplayBoard(label string, idx, width, height, visibleStart int) *replayBoard {
	b := &replayBoard{label: label, idx: idx, width: width, height: height, visibleStart: visibleStart,
		rows: make([]game.Row, height)}
	for r := range b.rows {
		b.rows[r].Cells = make([]game.Cell, width)
	}
	return b
}

func (b *replayBoard) reset() {
	for _, r := range b.rows {
		clear(r.Cells)
	}
}

// snapshot copies the board's visible region, or with headroom the whole board.
func (b *replayBoard) snapshot(headroom bool) engine.BoardSnapshot {
	top := b.visibleStart
	if headroom {
		top = 0
	}
	rows := make([]game.Row, b.height-top)
	for r := range rows {
		rows[r].Cells = slices.Clone(b.rows[top+r].Cells)
	}
	return engine.BoardSnapshot{Width: b.width, Height: len(rows), VisibleStart: b.visibleStart - top, Rows: rows}
}

// newReplayBoards builds an archived game's boards: the shared one, one per
// team, or one per player, sorted by ID as the archive viewer has them, with
// their indexes by ID. height is the total rows the game was played at, which
// may not be today's (replayBoardHeight).
func newReplayBoards(rec config.ArchiveRecord, height int) (boards []*replayBoard, byPlayer map[string]int) {
	byPlayer = map[string]int{}
	add := func(label string, idx, width int) {
		boards = append(boards, newReplayBoard(label, idx, width, height, config.VisibleRowStart))
	}
	switch rec.Mode {
	case config.ModeCooperative:
		add("", -1, config.SharedBoardWidth(rec.PlayerCount, rec.ExtraColumns))
	case config.ModeTeams:
		for t := range rec.Teams() {
			add("Team "+rec.TeamName(t), t, config.TeamBoardWidth(rec.TeamSize, rec.ExtraColumns))
		}
	default:
		ids := make([]string, 0, len(rec.Players))
		for _, p := range rec.Players {
			ids = append(ids, p.PlayerID)
		}
		slices.Sort(ids)
		for i, id := range ids {
			byPlayer[id] = i
			add(id, i, config.StandardWidth)
		}
	}
	return boards, byPlayer
}

// replaySpeeds are the playback rates offered, and replaySkip how far the skip
// buttons jump, in recorded time.
var replaySpeeds = [...]float64{0.5, 1, 2, 4, 8}

const replaySkip = 10 * time.Second

// replayView is one replay session. The loader goroutine writes boards,
// byPlayer, tl, loaded, total and err under App.mu; the rest is the layout's.
type replayView struct {
	rec      config.ArchiveRecord
	boards   []*replayBoard
	byPlayer map[string]int // competitive: playerID → boards index
	cancel   context.CancelFunc
	rank, of int // the game's place in its replay bucket (config.ReplayRank), which grades the trophy

	tl     *replayTimeline // nil until the whole replay is loaded
	loaded int             // messages read so far
	total  int             // messages there are (0 = unknown)
	err    string

	head        time.Duration        // the playhead
	cursor      int                  // how many of tl.cells are on the boards
	scoreCursor int                  // how many of tl.scores are in scores
	scores      map[string]scoreMark // each seat's last totals at the playhead
	playing     bool
	speed       float64
	anchor      time.Time // the frame clock the playhead was last advanced from
	shownN      int       // the countdown number on screen (-1 = none)
	shownAt     time.Time // and since when
	done        bool      // the playhead is at the end: the ending is revealed
	doneAt      time.Time

	trackX0, trackW int // the scrub track last frame, in px from the scrubber's left edge
}

// newReplayView has boards of the record's own height until the loader has
// measured the recording's.
func newReplayView(rec config.ArchiveRecord) *replayView {
	boards, byPlayer := newReplayBoards(rec, rec.BoardHeight())
	return &replayView{rec: rec, boards: boards, byPlayer: byPlayer,
		rank: 1, of: 1, speed: 1, shownN: -1}
}

// seek paints the boards and the scoreboard as of head. Backwards, it starts them
// over: a few hundred thousand writes for a whole game, nothing next to a frame.
func (rv *replayView) seek(head time.Duration) {
	cells := rv.tl.cells
	n := sort.Search(len(cells), func(i int) bool { return cells[i].off > head })
	if n < rv.cursor {
		for _, b := range rv.boards {
			b.reset()
		}
		rv.cursor = 0
	}
	for ; rv.cursor < n; rv.cursor++ {
		c := cells[rv.cursor]
		rv.boards[c.board].rows[c.row].Cells[c.col] = c.cell
	}
	marks := rv.tl.scores
	m := sort.Search(len(marks), func(i int) bool { return marks[i].off > head })
	if m < rv.scoreCursor {
		rv.scores, rv.scoreCursor = nil, 0
	}
	for ; rv.scoreCursor < m; rv.scoreCursor++ {
		if rv.scores == nil {
			rv.scores = make(map[string]scoreMark)
		}
		s := marks[rv.scoreCursor]
		rv.scores[s.player] = s
	}
}

// boardSubs is the scoreboard at the playhead, a line under each board's label as
// a spectator saw it: the board's score and level, and each of its players' own
// points, best first. Empty for a recording with no totals.
func (rv *replayView) boardSubs() []string {
	subs := make([]string, len(rv.boards))
	if rv.tl == nil || len(rv.tl.scores) == 0 {
		return subs
	}
	type seat struct {
		name         string
		score, lines int
	}
	seats := make([][]seat, len(rv.boards))
	for _, p := range rv.rec.Players {
		board := 0
		switch rv.rec.Mode {
		case config.ModeCompetitive:
			board = rv.byPlayer[p.PlayerID] // built from these players
		case config.ModeTeams:
			board = p.Team
		}
		if board < 0 || board >= len(seats) {
			continue
		}
		m := rv.scores[p.PlayerID]
		seats[board] = append(seats[board], seat{agentName(p.PlayerID, p.Agent), m.score, m.lines})
	}
	for i, ss := range seats {
		sort.SliceStable(ss, func(a, b int) bool { return ss[a].score > ss[b].score })
		total, lines := 0, 0
		parts := make([]string, 0, len(ss))
		for _, s := range ss {
			total += s.score
			lines += s.lines
			parts = append(parts, fmt.Sprintf("%s %d", s.name, s.score))
		}
		switch {
		case len(ss) == 0:
		case rv.rec.Mode == config.ModeCompetitive:
			subs[i] = fmt.Sprintf("%d · lvl %d", ss[0].score, engine.PlayerLevel(ss[0].lines))
		case rv.rec.IndividualScoring():
			subs[i] = fmt.Sprintf("%s · lvl %d", joinParts(parts), engine.PlayerLevel(lines))
		default:
			subs[i] = fmt.Sprintf("%d · lvl %d — %s", total, engine.PlayerLevel(lines), joinParts(parts))
		}
	}
	return subs
}

// replayResults is the record's players with their stats. A record from before
// records had any gets the recording's own (replayTimeline.stats).
func replayResults(rv *replayView) []config.PlayerResult {
	out := slices.Clone(rv.rec.Players)
	if rv.rec.HasStats() || rv.tl == nil {
		return out
	}
	for i := range out {
		st, ok := rv.tl.stats[out[i].PlayerID]
		if !ok {
			continue
		}
		s := *st
		out[i].Stats = &s
		if out[i].PieceCount == 0 {
			out[i].PieceCount = uint64(s.Pieces)
		}
	}
	return out
}

// replayColumnsFit reports whether the ending's roster can stand beside the boards.
func replayColumnsFit(gtx C) bool {
	return gtx.Constraints.Max.X-gtx.Dp(archiveRosterW)-gtx.Dp(16) >= gtx.Dp(archiveBoardsMinW)
}

// replayMaxFrameStep caps how much wall time one frame plays, for a window that
// stopped painting for a while.
const replayMaxFrameStep = time.Second

// advance plays the time since the last frame, up to the end.
func (rv *replayView) advance(now time.Time) {
	if !rv.playing || rv.anchor.IsZero() {
		rv.anchor = now
		return
	}
	d := now.Sub(rv.anchor)
	rv.anchor = now
	if d > 0 {
		rv.head += time.Duration(float64(min(d, replayMaxFrameStep)) * rv.speed)
	}
	if rv.head >= rv.tl.dur {
		rv.head, rv.playing = rv.tl.dur, false
	}
}

// toggle plays or pauses, playing again from the top at the end.
func (rv *replayView) toggle(now time.Time) {
	if rv.head >= rv.tl.dur {
		rv.head = 0
	}
	rv.playing = !rv.playing
	rv.anchor = now
}

// cue moves the playhead, playing or not.
func (rv *replayView) cue(head time.Duration, now time.Time) {
	rv.head = min(max(head, 0), rv.tl.dur)
	rv.anchor = now
}

// startReplay opens the replay screen and starts the load.
func (a *App) startReplay(rec config.ArchiveRecord) {
	rv := newReplayView(rec)
	if lb := a.getLobby(); lb != nil {
		rv.rank, rv.of = config.ReplayRank(lb.Archives(), rec)
	}
	ctx, cancel := context.WithCancel(cmp.Or(a.ctx, context.Background()))
	rv.cancel = cancel
	a.mu.Lock()
	a.replayView = rv
	a.screen = screenReplay
	a.mu.Unlock()
	go a.runReplayLoad(ctx, rv)
	a.invalidate()
}

func (a *App) closeReplay() {
	a.mu.Lock()
	rv := a.replayView
	a.replayView = nil
	a.screen = screenLobby
	a.mu.Unlock()
	if rv != nil && rv.cancel != nil {
		rv.cancel()
	}
	a.invalidate()
}

const (
	replayIdleCheck     = 10 * time.Second // the silence after which the load checks the replay still exists
	replayProgressEvery = 200              // messages between repaints of the loading bar
	replayPullBatch     = 2500             // messages per pull request: each costs a round trip
)

// runReplayLoad reads the game's whole slice of the replay stream into a
// timeline, up to its copy-complete marker, the last message under its prefix.
// Its own goroutine.
func (a *App) runReplayLoad(ctx context.Context, rv *replayView) {
	defer rv.cancel()
	gameID := rv.rec.GameID

	a.mu.Lock()
	js := a.js
	a.mu.Unlock()
	if js == nil {
		a.setReplayErr(rv, "Not connected.")
		return
	}
	t0 := time.Now()
	rs, err := js.Stream(ctx, config.ReplayStream)
	if err != nil {
		a.setReplayErr(rv, "This game's replay is no longer available.")
		return
	}
	markerSeq, total, err := natspkg.GetReplayMarkerOn(ctx, rs, gameID)
	if err != nil {
		a.setReplayErr(rv, "This game's replay is no longer available.")
		return
	}
	height := replayBoardHeight(ctx, rs, rv.rec)
	boards, byPlayer := newReplayBoards(rv.rec, height)
	a.mu.Lock()
	rv.total = int(total)
	rv.boards, rv.byPlayer = boards, byPlayer
	a.mu.Unlock()

	ch, cancel, err := natspkg.NewOrderedConsumer(ctx, js, natspkg.OrderedConsumerConfig{
		Stream:          config.ReplayStream,
		FilterSubject:   config.ReplayFilter(gameID),
		PullMaxMessages: replayPullBatch,
	})
	if err != nil {
		a.setReplayErr(rv, "Replay failed to load: "+err.Error())
		return
	}
	defer cancel()
	setup := time.Since(t0)

	b := newReplayBuilder(rv.rec, height)
	idle := time.NewTimer(replayIdleCheck)
	defer idle.Stop()
	for {
		idle.Reset(replayIdleCheck)
		select {
		case <-ctx.Done():
			return
		case <-idle.C:
			// A slow server, or the game was displaced and its replay purged
			// (which ends the messages without an error).
			if _, _, err := natspkg.GetReplayMarkerOn(ctx, rs, gameID); err != nil {
				a.setReplayErr(rv, "Replay ended early — this game's replay was just removed.")
				return
			}
		case msg, ok := <-ch:
			if !ok {
				a.setReplayErr(rv, "Replay failed to load — the connection to the replay stream was lost.")
				return
			}
			md, err := msg.Metadata()
			if err == nil && md.Sequence.Stream >= markerSeq || msg.Subject() == config.ReplayMarkerSubject(gameID) {
				tl := b.finish()
				streamed := time.Since(t0) - setup
				log.Printf("replay %s: %d messages loaded in %v (setup %v, stream %v, %.0f msgs/s)",
					gameID, b.n, time.Since(t0).Round(time.Millisecond), setup.Round(time.Millisecond),
					streamed.Round(time.Millisecond), float64(b.n)/max(streamed.Seconds(), 1e-9))
				a.mu.Lock()
				rv.loaded, rv.tl = b.n, tl
				rv.playing = true
				rv.anchor = time.Now()
				a.mu.Unlock()
				a.invalidate()
				return
			}
			b.add(msg.Subject(), msg.Data(), replayMsgTime(msg), msg.Headers().Get(config.ReplayBatchHeader))
			if b.n%replayProgressEvery == 0 {
				a.mu.Lock()
				rv.loaded = b.n
				a.mu.Unlock()
				a.invalidate()
			}
		}
	}
}

// replayBoardHeight is the total rows the game's boards had: up to the lowest row
// its recording wrote, but at least today's height, for a game that never
// reached the floor. With no cells to tell, it is the record's word.
func replayBoardHeight(ctx context.Context, rs jetstream.Stream, rec config.ArchiveRecord) int {
	h, err := natspkg.ReplayBoardHeightOn(ctx, rs, rec.GameID)
	if err != nil || h <= 0 {
		return rec.BoardHeight()
	}
	return max(h, config.TotalRows)
}

// setReplayErr shows a load failure on the replay screen.
func (a *App) setReplayErr(rv *replayView, msg string) {
	a.mu.Lock()
	rv.err = msg
	a.mu.Unlock()
	a.invalidate()
}

// The replay stream's copies of a game's countdown and meta.
func replayCountdownSubject(gameID string) string {
	return config.ReplayCopySubject(gameID, config.CountdownSubject(gameID))
}

func replayMetaSubject(gameID string) string {
	return config.ReplayCopySubject(gameID, config.MetaSubject(gameID))
}

// speedLabel is a playback rate as the buttons show it: "0.5x", "2x".
func speedLabel(sp float64) string { return fmt.Sprintf("%gx", sp) }

// layoutReplay is the replay screen: a progress bar until the recording is
// loaded, then a player. Scores and winners are kept back until the playhead
// reaches the end, and again when it leaves it.
func (a *App) layoutReplay(gtx C) D {
	a.mu.Lock()
	rv := a.replayView
	if rv == nil {
		a.screen = screenLobby
	}
	a.mu.Unlock()
	if rv == nil {
		return D{}
	}
	// What takes a.mu itself comes before the lock below.
	if a.replayBackBtn.Clicked(gtx) || a.replayKeys(gtx, rv) {
		if a.shareOpen {
			a.shareOpen = false
		} else {
			a.closeReplay()
			return D{}
		}
	}
	shareUp := a.handleReplayActions(gtx, rv)
	pinned := a.replayPinned(rv.rec.GameID)

	a.mu.Lock()
	defer a.mu.Unlock()
	if rv.tl == nil {
		return pointerArea(gtx, &a.replayTag, func(gtx C) D { return a.layoutReplayLoading(gtx, rv) })
	}
	if !shareUp {
		a.replayTransportEvents(gtx, rv)
	}
	rv.advance(gtx.Now)
	rv.seek(rv.head)
	if rv.playing {
		animate(gtx)
	}

	if end := rv.head >= rv.tl.dur; end != rv.done {
		rv.done, rv.doneAt = end, gtx.Now
	}
	boards := make([]labeledBoard, len(rv.boards))
	subs := rv.boardSubs()
	for i, b := range rv.boards {
		boards[i] = labeledBoard{label: b.label, sub: subs[i], idx: b.idx, snap: b.snapshot(rv.tl.headroom), headroom: rv.tl.headroom}
	}
	reveal := rv.done
	if reveal {
		animate(gtx)
		a.crownWinners(boards, rv, rv.doneAt, gtx.Now)
	}

	// The countdown's numbers pop in wall time, whatever the speed.
	count, counting := rv.tl.countdownAt(rv.head)
	if !counting {
		count = -1
	}
	if count != rv.shownN {
		rv.shownN, rv.shownAt = count, gtx.Now
	}
	if counting && gtx.Now.Sub(rv.shownAt) < countdownAnimDur {
		animate(gtx)
	}

	status, statusCol := "PLAYING · "+speedLabel(rv.speed), colNATSGreen
	switch {
	case rv.err != "":
		status, statusCol = strings.ToUpper(rv.err), colErr
	case reveal:
		status, statusCol = "REPLAY COMPLETE", colGold
	case counting:
		status, statusCol = "COUNTING DOWN", colGold
	case !rv.playing:
		status, statusCol = "PAUSED", colWarn
	}
	status += " · " + formatSurvived(rv.head) + " / " + formatSurvived(rv.tl.dur)
	statusLine := a.pixel(unit.Sp(9), status, statusCol).Layout
	if reveal {
		statusLine = func(gtx C) D {
			return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
				layout.Rigid(a.pixel(unit.Sp(9), status+" · ", statusCol).Layout),
				layout.Rigid(a.pixelEmph(unit.Sp(9), replayVerdict(rv.rec), colGold)),
			)
		}
	}

	// pointerArea keeps the key tag in the frame's ops, and a click anywhere
	// hands the keys back to it.
	screen := func(gtx C) D {
		return pointerArea(gtx, &a.replayTag, func(gtx C) D {
			return a.layoutReplayScreen(gtx, rv, boards, count, counting, statusLine, reveal, pinned)
		})
	}
	if shareUp {
		return a.shareModalOver(gtx, screen)
	}
	return screen(gtx)
}

// layoutReplayScreen is the loaded replay screen. Revealed, the ending has every
// player's stats beside the boards, or under them in one scrolling column where
// they do not fit. a.mu held.
func (a *App) layoutReplayScreen(gtx C, rv *replayView, boards []labeledBoard, count int, counting bool, statusLine layout.Widget, reveal, pinned bool) D {
	return layout.UniformInset(unit.Dp(20)).Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.brandBanner("")),
			layout.Rigid(spacer(8)),
			layout.Rigid(a.header("GAME REPLAY")),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.spansLine(replaySummary(rv.rec, reveal))),
			layout.Rigid(spacer(8)),
			layout.Rigid(statusLine),
			layout.Rigid(spacer(14)),
			layout.Flexed(1, func(gtx C) D {
				// Centered of their own: the Flexed slot's tight constraints
				// would pin the strip to the top left.
				content := func(gtx C) D {
					return layout.Center.Layout(gtx, func(gtx C) D {
						return a.boardsStrip(gtx, &a.replayBoardsList, boards)
					})
				}
				if reveal {
					players := replayResults(rv)
					if replayColumnsFit(gtx) {
						return layout.Flex{}.Layout(gtx,
							layout.Rigid(func(gtx C) D {
								return layout.Inset{Right: unit.Dp(16)}.Layout(gtx, func(gtx C) D {
									return a.rosterPanel(gtx, rv.rec, players, &a.replayRosterList)
								})
							}),
							layout.Flexed(1, content),
						)
					}
					return material.List(a.th, &a.replayColList).Layout(gtx, 1, func(gtx C, _ int) D {
						return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(content),
							layout.Rigid(spacer(16)),
							layout.Rigid(func(gtx C) D { return a.rosterPanel(gtx, rv.rec, players, nil) }),
						)
					})
				}
				if !counting {
					return content(gtx)
				}
				return layout.Stack{Alignment: layout.Center}.Layout(gtx,
					layout.Expanded(content),
					layout.Stacked(func(gtx C) D { return a.countdownOverlay(gtx, count, rv.shownAt) }),
				)
			}),
			layout.Rigid(func(gtx C) D {
				if !a.replayMsgsShown {
					return D{}
				}
				return a.replayMsgSection(gtx, rv)
			}),
			layout.Rigid(spacer(10)),
			layout.Rigid(func(gtx C) D { return a.replayTransport(gtx, rv, pinned) }),
			layout.Rigid(spacer(8)),
			layout.Rigid(a.replayKeyHint),
		)
	})
}

func (a *App) layoutReplayLoading(gtx C, rv *replayView) D {
	if rv.err == "" {
		animate(gtx)
	}
	msg, col := fmt.Sprintf("LOADING REPLAY · %d MESSAGES", rv.loaded), colNATSGreen
	if rv.total > 0 {
		msg = fmt.Sprintf("LOADING REPLAY · %d / %d MESSAGES", min(rv.loaded, rv.total), rv.total)
	}
	if rv.err != "" {
		msg, col = strings.ToUpper(rv.err), colErr
	}
	frac := 0.0
	if rv.total > 0 {
		frac = clampF(float64(rv.loaded)/float64(rv.total), 0, 1)
	}
	return layout.UniformInset(unit.Dp(20)).Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.brandBanner("")),
			layout.Rigid(spacer(8)),
			layout.Rigid(a.header("GAME REPLAY")),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.spansLine(replaySummary(rv.rec, false))),
			layout.Flexed(1, func(gtx C) D {
				return layout.Center.Layout(gtx, func(gtx C) D {
					return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(a.pixel(unit.Sp(9), msg, col).Layout),
						layout.Rigid(spacer(12)),
						layout.Rigid(func(gtx C) D {
							if rv.err != "" {
								return D{}
							}
							gtx.Constraints.Min.X = min(gtx.Dp(420), gtx.Constraints.Max.X)
							return a.replayProgressBar(gtx, frac)
						}),
					)
				})
			}),
			layout.Rigid(spacer(14)),
			layout.Rigid(func(gtx C) D {
				return layout.Center.Layout(gtx, func(gtx C) D {
					return a.secondaryButton(gtx, &a.replayBackBtn, "Back to Lobby")
				})
			}),
			layout.Rigid(spacer(8)),
			layout.Rigid(func(gtx C) D { return a.keyHintLine(gtx, "ESC LOBBY") }),
		)
	})
}
