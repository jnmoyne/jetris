package nativeui

import (
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// A replay is loaded whole before it plays: every message of the recording is
// decoded once into a replayTimeline, and playback is then a pure function of
// the playhead. Playing, scrubbing and skipping only move it.

// replayCell is one decoded cell write. off, here and below, is the time since
// the recording's clock started (replayBuilder.origin).
type replayCell struct {
	off      time.Duration
	board    int32
	row, col int32
	cell     game.Cell
}

// countMark is one countdown number (0 = GO!).
type countMark struct {
	off time.Duration
	n   int
}

// clearMark is one line clear, a marker over the scrub slider. color is a player
// or team index.
type clearMark struct {
	off   time.Duration
	color int
	lines int
}

// replayMsg is one message as recorded, for the NATS messages panel.
type replayMsg struct {
	off     time.Duration
	subject string
	payload string
	batch   string // its atomic batch's id, "" for a single publish (or an old copy: groupTxns)
}

// replayTxn is one transaction of the recording, an atomic batch or a single
// publish: msgs[start:end], at the time of its first message.
type replayTxn struct {
	off        time.Duration
	start, end int
	batch      string
	idx        int // its place among the transactions, which picks its tint
}

// scoreMark is one seat's cumulative totals, as one of its events announced them.
type scoreMark struct {
	off          time.Duration
	player       string
	board        int
	score, lines int
}

// replayTimeline is a whole recorded game. Every slice is in off order.
type replayTimeline struct {
	cells    []replayCell
	counts   []countMark
	marks    []clearMark
	scores   []scoreMark
	startOff time.Duration // when the game started: the countdown's end
	dur      time.Duration
	msgs     []replayMsg
	txns     []replayTxn // msgs, grouped (groupTxns)
	// Off the game's meta: GameMeta.ShowHeadroom, and the attack rule the tally
	// values a clear by (GameMeta.GuidelineGarbage).
	headroom  bool
	guideline bool
	// Every seat's tally, folded from its events as a live engine does, for a
	// record with none of its own (replayResults); and when it topped out.
	stats  map[string]*config.PlayerStats
	outOff map[string]time.Duration
}

// countdownAt is the countdown number at the playhead; ok is false before the
// first one and once the game has started.
func (t *replayTimeline) countdownAt(head time.Duration) (n int, ok bool) {
	if head >= t.startOff {
		return -1, false
	}
	i := sort.Search(len(t.counts), func(i int) bool { return t.counts[i].off > head })
	if i == 0 {
		return -1, false
	}
	return t.counts[i-1].n, true
}

// txnsAround is the last n transactions at or before the playhead, and the first
// n after it.
func (t *replayTimeline) txnsAround(head time.Duration, n int) (before, after []replayTxn) {
	i := sort.Search(len(t.txns), func(i int) bool { return t.txns[i].off > head })
	return t.txns[max(i-n, 0):i], t.txns[i:min(i+n, len(t.txns))]
}

// groupTxns cuts a recording's messages into transactions: by batch id, or, in a
// copy made before it carried them, by pace. Cell writes within replayBatchGap
// of each other are then one transaction, and everything else, which is never
// batched, stands alone.
func groupTxns(msgs []replayMsg) []replayTxn {
	batched := slices.ContainsFunc(msgs, func(m replayMsg) bool { return m.batch != "" })
	isCell := func(m replayMsg) bool {
		row, _ := natspkg.ParseCellFromSubject(m.subject)
		return row >= 0 && !config.IsGarbageSubject(m.subject) && !config.IsTxnSubject(m.subject)
	}
	var out []replayTxn
	for i, m := range msgs {
		joins := false
		if i > 0 {
			prev := msgs[i-1]
			if batched {
				joins = m.batch != "" && m.batch == prev.batch
			} else {
				joins = isCell(m) && isCell(prev) && m.off-prev.off <= replayBatchGap
			}
		}
		if joins {
			out[len(out)-1].end = i + 1
			continue
		}
		out = append(out, replayTxn{off: m.off, start: i, end: i + 1, batch: m.batch, idx: len(out)})
	}
	return out
}

// replayMsgTime is when a copied message was first published, from its header (the
// replay stream's own timestamps are the copy's); zero when absent or malformed.
func replayMsgTime(msg jetstream.Msg) time.Time {
	ns, err := strconv.ParseInt(msg.Headers().Get(config.ReplayTsHeader), 10, 64)
	if err != nil || ns <= 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// replayBuilder decodes a game's replay messages into a replayTimeline.
type replayBuilder struct {
	rec      config.ArchiveRecord
	boards   []*replayBoard // geometry only — never written
	byPlayer map[string]int
	tl       replayTimeline
	origin   time.Time // when the timeline's clock starts
	started  bool      // an in_progress (or later) meta has been seen
	n        int       // messages taken in
	// cellMsg is, for each of tl.cells, the index in tl.msgs of its message
	// (snapCells).
	cellMsg []int
	// lastTotals is each seat's last {score, lines}: an event that moves
	// nothing has been tallied already.
	lastTotals map[string][2]int
}

// newReplayBuilder takes the boards' total rows, as the view has them.
func newReplayBuilder(rec config.ArchiveRecord, height int) *replayBuilder {
	boards, byPlayer := newReplayBoards(rec, height)
	return &replayBuilder{rec: rec, boards: boards, byPlayer: byPlayer, lastTotals: map[string][2]int{},
		tl: replayTimeline{startOff: -1, stats: map[string]*config.PlayerStats{}, outOff: map[string]time.Duration{}}}
}

// add takes one message, at its original time. The clock starts at the first
// countdown number, or failing that the first cell write; what came before it
// sits at zero.
func (b *replayBuilder) add(subject string, data []byte, ts time.Time, batch string) {
	b.n++
	b.decode(subject, data, ts)
	b.tl.msgs = append(b.tl.msgs, replayMsg{off: b.offset(ts), subject: subject, payload: string(data), batch: batch})
}

func (b *replayBuilder) decode(subject string, data []byte, ts time.Time) {
	gameID := b.rec.GameID
	switch subject {
	case replayCountdownSubject(gameID):
		var cd struct {
			Seconds int `json:"seconds"`
		}
		if err := json.Unmarshal(data, &cd); err != nil || cd.Seconds < 0 || b.started {
			return
		}
		if len(b.tl.counts) == 0 && !ts.IsZero() {
			// It takes the clock even from cells recorded before it: they are
			// the board the game opens on.
			b.origin = ts
			for i := range b.tl.cells {
				b.tl.cells[i].off = 0
			}
			for i := range b.tl.msgs {
				b.tl.msgs[i].off = 0
			}
		}
		b.tl.counts = append(b.tl.counts, countMark{off: b.offset(ts), n: cd.Seconds})
		return
	case replayMetaSubject(gameID):
		var meta config.GameMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			return
		}
		b.tl.headroom = meta.ShowHeadroom
		b.tl.guideline = meta.GuidelineGarbage
		if preStartStatus(string(meta.Status)) || b.started {
			return
		}
		b.started = true
		b.tl.startOff = b.offset(ts)
		return
	}
	if ev, ok := b.decodeEvent(subject, data); ok {
		off := b.offset(ts)
		if ev.Kind == engine.EventLineClear && ev.LinesCleared > 0 {
			b.tl.marks = append(b.tl.marks, clearMark{off: off, color: b.eventColor(ev), lines: ev.LinesCleared})
		}
		if ev.TotalScore > 0 || ev.TotalLines > 0 {
			b.tl.scores = append(b.tl.scores, scoreMark{off: off, player: ev.PlayerID, board: b.eventBoard(ev), score: ev.TotalScore, lines: ev.TotalLines})
		}
		b.tally(ev, off)
		return
	}
	if c, ok := b.decodeCell(subject, data); ok {
		if b.origin.IsZero() && !ts.IsZero() {
			b.origin = ts
		}
		c.off = b.offset(ts)
		b.tl.cells = append(b.tl.cells, c)
		b.cellMsg = append(b.cellMsg, len(b.tl.msgs)) // add appends it next
	}
}

// tally folds one event into its sender's stats, as every engine did live
// (engine.TallyEvent behind foldTotals' delta rule).
func (b *replayBuilder) tally(ev engine.GameEvent, off time.Duration) {
	last := b.lastTotals[ev.PlayerID]
	ds, dl := ev.TotalScore-last[0], ev.TotalLines-last[1]
	if ds < 0 || dl < 0 {
		return
	}
	b.lastTotals[ev.PlayerID] = [2]int{ev.TotalScore, ev.TotalLines}
	if ev.Kind == engine.EventLineClear && ds == 0 && dl == 0 {
		return
	}
	st := b.tl.stats[ev.PlayerID]
	if st == nil {
		st = &config.PlayerStats{}
		b.tl.stats[ev.PlayerID] = st
	}
	engine.TallyEvent(st, ev, b.rec.Mode != config.ModeCooperative, b.tl.guideline)
	if ev.Kind == engine.EventGameOver {
		b.tl.outOff[ev.PlayerID] = off
	}
}

// offset is a recorded time on the timeline's clock, never negative.
func (b *replayBuilder) offset(ts time.Time) time.Duration {
	if ts.IsZero() || b.origin.IsZero() || ts.Before(b.origin) {
		return 0
	}
	return ts.Sub(b.origin)
}

func (b *replayBuilder) finish() *replayTimeline {
	t := &b.tl
	t.txns = groupTxns(t.msgs)
	b.snapCells()
	if n := len(t.cells); n > 0 {
		t.dur = t.cells[n-1].off
	}
	if n := len(t.counts); n > 0 {
		t.dur = max(t.dur, t.counts[n-1].off)
	}
	if n := len(t.scores); n > 0 {
		t.dur = max(t.dur, t.scores[n-1].off)
	}
	if t.startOff < 0 { // no meta recorded the start: the first cell write is it
		t.startOff = t.dur
		if len(t.cells) > 0 {
			t.startOff = t.cells[0].off
		}
	}
	for id, st := range t.stats {
		end := t.dur
		if off, ok := t.outOff[id]; ok {
			end = off
		}
		st.PlayedMs = max(end-t.startOff, 0).Milliseconds()
	}
	if b.rec.Mode == config.ModeCompetitive {
		t.marks = mergeClearMarks(t.marks, detectClears(t.cells, b.boards), len(b.boards))
	}
	sort.SliceStable(t.marks, func(i, j int) bool { return t.marks[i].off < t.marks[j].off })
	sort.SliceStable(t.scores, func(i, j int) bool { return t.scores[i].off < t.scores[j].off })
	return t
}

// snapCells gives every cell of a transaction the time of its first message, so
// that no playhead shows a batch half applied. The cells stay sorted: a batch's
// messages are consecutive.
func (b *replayBuilder) snapCells() {
	t := &b.tl
	x := 0
	for i := range t.cells {
		for t.txns[x].end <= b.cellMsg[i] { // the transactions cover every message
			x++
		}
		t.cells[i].off = t.txns[x].off
	}
}

// mergeClearMarks is a competitive recording's markers: the announced ones, and
// for a board that announced none (competitive boards once did not) those
// detected on it.
func mergeClearMarks(events, detected []clearMark, boards int) []clearMark {
	announced := make([]bool, boards)
	for _, m := range events {
		if m.color >= 0 && m.color < boards {
			announced[m.color] = true
		}
	}
	out := slices.Clone(events)
	for _, m := range detected {
		if m.color < 0 || m.color >= boards || !announced[m.color] {
			out = append(out, m)
		}
	}
	return out
}

// decodeCell decodes a cell write, false for any other message. The subjects are
// the game stream's under the replay prefix:
//
//	jetris.replay.<id>.playfield.cell.<r>.<c>              (cooperative)
//	jetris.replay.<id>.player.<pid>.playfield.cell.<r>.<c> (competitive)
//	jetris.replay.<id>.team.<t>.playfield.cell.<r>.<c>     (teams)
func (b *replayBuilder) decodeCell(subject string, data []byte) (replayCell, bool) {
	if config.IsGarbageSubject(subject) || config.IsTxnSubject(subject) {
		return replayCell{}, false
	}
	row, col := natspkg.ParseCellFromSubject(subject)
	if row < 0 {
		return replayCell{}, false
	}
	tokens := strings.Split(subject, ".")
	if len(tokens) < 7 {
		return replayCell{}, false
	}
	boardIdx := -1
	switch tokens[3] {
	case "playfield":
		if b.rec.Mode == config.ModeCooperative {
			boardIdx = 0
		}
	case "player":
		if i, ok := b.byPlayer[tokens[4]]; ok {
			boardIdx = i
		}
	case "team":
		if t, err := strconv.Atoi(tokens[4]); err == nil {
			boardIdx = t
		}
	}
	if boardIdx < 0 || boardIdx >= len(b.boards) {
		return replayCell{}, false
	}
	brd := b.boards[boardIdx]
	if row >= brd.height || col < 0 || col >= brd.width {
		return replayCell{}, false
	}
	cell, err := game.UnmarshalCell(data)
	if err != nil {
		return replayCell{}, false
	}
	return replayCell{board: int32(boardIdx), row: int32(row), col: int32(col), cell: cell}, true
}

// decodeEvent decodes a line_clear or a game_over, false for any other message.
// Their subject is jetris.replay.<id>.events.<kind>.<player>.
func (b *replayBuilder) decodeEvent(subject string, data []byte) (engine.GameEvent, bool) {
	tokens := strings.Split(subject, ".")
	if len(tokens) < 6 || tokens[3] != "events" {
		return engine.GameEvent{}, false
	}
	kind := engine.EventKind(tokens[4])
	if kind != engine.EventLineClear && kind != engine.EventGameOver {
		return engine.GameEvent{}, false
	}
	var ev engine.GameEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return engine.GameEvent{}, false
	}
	ev.Kind = kind
	if ev.PlayerID == "" {
		ev.PlayerID = tokens[5]
	}
	return ev, true
}

// eventBoard is the board an event's sender scored on, -1 for one the record does
// not seat.
func (b *replayBuilder) eventBoard(ev engine.GameEvent) int {
	switch b.rec.Mode {
	case config.ModeCompetitive:
		if i, ok := b.byPlayer[ev.PlayerID]; ok {
			return i
		}
		return -1
	case config.ModeTeams:
		if ev.Team >= 0 && ev.Team < len(b.boards) {
			return ev.Team
		}
		return -1
	}
	return 0
}

// eventColor is the color of a clear's marker: the board's, or on a crew's shared
// board the player's.
func (b *replayBuilder) eventColor(ev engine.GameEvent) int {
	if b.rec.Mode == config.ModeCooperative {
		return ev.PlayerIdx
	}
	return b.eventBoard(ev)
}

// replayBatchGap tells one published batch from the next by the recorded pace: a
// batch's messages are stored microseconds apart, the batches at least most of a
// millisecond.
const replayBatchGap = 300 * time.Microsecond

// replayLockCells is the most cells one lock adds.
const replayLockCells = 4

// detectClears finds the line clears of boards that announced none, by counting
// how many cells each board holds, batch by batch. A falling piece does not
// change that (its cells are active, not occupied), a lock adds four, a garbage
// raise adds rows, and only a clear takes cells away: a row's width per line,
// from the batch's peak, since the same batch may hold the lock. A batch that
// gained adversarial cells is a raise, whatever it pushed off the top.
func detectClears(cells []replayCell, boards []*replayBoard) []clearMark {
	scratch := make([]*replayBoard, len(boards))
	for i, b := range boards {
		scratch[i] = newReplayBoard(b.label, b.idx, b.width, b.height, b.visibleStart)
	}
	type batch struct {
		open    bool
		startAt time.Duration
		lastAt  time.Duration
		dropAt  time.Duration // the last write that took a cell away
		peak    int           // the most cells the board held
		adv0    int           // adversarial cells at the start
	}
	batches := make([]batch, len(boards))
	held := make([]int, len(boards))
	adv := make([]int, len(boards))
	var out []clearMark

	endBatch := func(i int) {
		b := &batches[i]
		if !b.open {
			return
		}
		b.open = false
		if adv[i] > b.adv0 {
			return
		}
		w := boards[i].width
		drop := b.peak - held[i]
		lines := int(math.Round(float64(drop) / float64(w)))
		if lines < 1 || lines > 4 || abs(drop-lines*w) > replayLockCells {
			return
		}
		out = append(out, clearMark{off: max(b.dropAt, b.startAt), color: boards[i].idx, lines: lines})
	}
	for _, c := range cells {
		i := int(c.board)
		if batches[i].open && c.off-batches[i].lastAt > replayBatchGap {
			endBatch(i)
		}
		if !batches[i].open {
			batches[i] = batch{open: true, startAt: c.off, peak: held[i], adv0: adv[i]}
		}
		batches[i].lastAt = c.off
		old := scratch[i].rows[c.row].Cells[c.col]
		scratch[i].rows[c.row].Cells[c.col] = c.cell
		switch {
		case !old.Occupied && c.cell.Occupied:
			held[i]++
		case old.Occupied && !c.cell.Occupied:
			held[i]--
			batches[i].dropAt = c.off
		}
		if old.Occupied && old.Adversarial {
			adv[i]--
		}
		if c.cell.Occupied && c.cell.Adversarial {
			adv[i]++
		}
		batches[i].peak = max(batches[i].peak, held[i])
	}
	for i := range batches {
		endBatch(i)
	}
	return out
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
