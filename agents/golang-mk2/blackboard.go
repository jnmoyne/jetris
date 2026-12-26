package main

// The blackboard (guide §1.4): the KV bucket JETRIS_BLACKBOARD, where the
// agents of one playfield tell each other what they are about to do. One key
// per seat, <gameID>.<board>.<seat>, holds that seat's claim, with a TTL so
// that a dead agent's evaporate. A claim carries only what its writer may see,
// never a sequence or a seed.
// The bucket's revisions order the claims the same way for everyone: an agent
// that has seen its own claim's echo (awaitRev) has seen every claim made
// before it. coord.go rests on that.

import (
	"cmp"
	"context"
	"encoding/json"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	blackboardBucket    = "JETRIS_BLACKBOARD"
	claimTTL            = 10 * time.Second // per message, on every claim
	blackboardMarkerTTL = 30 * time.Second // LimitMarkerTTL, which enables the per-key TTL
	echoTimeout         = 2 * time.Second  // a claim whose echo never comes is played uncoordinated
	claimVersion        = 1
	phasePlanned        = "planned"
	phaseLocked         = "locked"
)

// claim is one seat's intention for the piece it holds. Cells are [row, col] at
// claim time: a teammate derives a planned landing again from its column and
// orientation (projectClaim), a collapse may have come in between.
type claim struct {
	V        int       `json:"v"`
	Agent    string    `json:"agent"`
	Seat     int       `json:"seat"`
	Piece    int       `json:"piece"`
	Type     int       `json:"type"`
	Rot      int       `json:"rot"`
	Col      int       `json:"col"`
	Cells    [4][2]int `json:"cells"`
	Lines    int       `json:"lines"`
	Phase    string    `json:"phase"`
	ETAms    int       `json:"eta_ms"`
	SpawnCol int       `json:"spawn_col"`
	T        string    `json:"t"`

	// Optional: where the piece stood; how it goes down at its column; the
	// seats it waits on; placements for the writer's NEXT pieces; the column it
	// keeps open for a four-row clear.
	At     *[3]int     `json:"at,omitempty"`
	Drop   string      `json:"drop,omitempty"`
	WaitOn []int       `json:"wait_on,omitempty"`
	Next   []nextClaim `json:"next,omitempty"`
	Well   *int        `json:"well,omitempty"`

	rev    uint64    // the KV revision it was delivered at
	prio   uint64    // its place in the right of way (order)
	seenAt time.Time // on our clock: what eta_ms counts from
}

// nextClaim is a tentative placement for a piece in the writer's NEXT well.
type nextClaim struct {
	Piece int `json:"piece"`
	Type  int `json:"type"`
	Rot   int `json:"rot"`
	Col   int `json:"col"`
}

const (
	dropHard = "hard"
	dropSoft = "soft"
)

// samePlacement reports whether two claims are for the same placement of the
// same piece: a re-post, which keeps its place in the right of way.
func (c claim) samePlacement(o claim) bool {
	return c.Phase == phasePlanned && o.Phase == phasePlanned && c.Piece == o.Piece && c.Type == o.Type && c.Rot == o.Rot && c.Col == o.Col
}

// order is the claim's place in the right of way: the revision its placement
// was FIRST claimed at.
func (c claim) order() uint64 { return cmp.Or(c.prio, c.rev) }

func (c claim) waitsOn(seat int) bool { return slices.Contains(c.WaitOn, seat) }

// coordinator is this game's place on the blackboard: our key and the filter
// the watch follows.
type coordinator struct{ key, watch string }

// boardName names the playfield a seat coordinates on: "crew", "t<N>" for a
// team, "" where there is nobody to coordinate with.
func boardName(mode, team int, individual bool, seatsOnPF int) string {
	switch {
	case seatsOnPF <= 1:
		return ""
	case mode == modeCooperative && !individual:
		return "crew"
	case mode == modeTeams:
		return "t" + strconv.Itoa(team)
	}
	return ""
}

// claimKey is a seat's key on the blackboard. A game ID with a dot would break
// the key's tokens, so it gets none, and no coordination.
func claimKey(gameID, board string, seat int) string {
	if gameID == "" || board == "" || strings.Contains(gameID, ".") {
		return ""
	}
	return gameID + "." + board + "." + strconv.Itoa(seat)
}

// ensureBlackboard creates or updates the bucket. A server too old for per-key
// TTLs refuses it, which means no blackboard.
func (a *Agent) ensureBlackboard(ctx context.Context) (jetstream.KeyValue, error) {
	return a.js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: a.bbBucket, Storage: jetstream.MemoryStorage, LimitMarkerTTL: blackboardMarkerTTL})
}

// claimFor is our claim for the piece p at the placement pl, expected to land
// eta from now.
func (g *Game) claimFor(p active, pl placement, phase string, eta time.Duration) claim {
	c := claim{V: claimVersion, Agent: g.a.name, Seat: g.idx, Piece: g.pieceIdx, Type: p.pt, Rot: pl.orient, Col: pl.col,
		Lines: pl.lines, Phase: phase, ETAms: int(eta / time.Millisecond), SpawnCol: g.spawnC, T: nowRFC()}
	for i, d := range pl.dest {
		c.Cells[i] = [2]int{d.r, d.c}
	}
	if g.wellWanted() {
		w := g.wellColumn()
		c.Well = &w
	}
	if phase == phasePlanned {
		c.At = &[3]int{p.row, p.col, p.orient}
		c.Drop = dropHard
		if g.a.softDrop {
			c.Drop = dropSoft
		}
	}
	return c
}

// postClaim writes the claim to our key and returns its revision. It publishes
// to the key's subject because the KV client's Put cannot carry a TTL. NEVER
// call with mu held.
func (g *Game) postClaim(ctx context.Context, c claim) (uint64, error) {
	// After every write still on its way (postAsync): this claim must be the
	// last word on the key.
	g.mu.Lock()
	tail := g.postTail
	g.mu.Unlock()
	if tail != nil {
		select {
		case <-tail:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return g.publishClaim(ctx, c)
}

func (g *Game) publishClaim(ctx context.Context, c claim) (uint64, error) {
	b, _ := json.Marshal(c)
	ack, err := g.a.js.Publish(ctx, "$KV."+g.a.bbBucket+"."+g.coord.key, b, jetstream.WithMsgTTL(claimTTL))
	if err != nil {
		return 0, err
	}
	return ack.Sequence, nil
}

// postAsync writes a claim without waiting for its ack, but in the order of the
// calls: a wait announced before a lock must not land after it. Caller holds
// mu.
func (g *Game) postAsync(c claim) {
	if g.coord == nil {
		return
	}
	prev := g.postTail
	done := make(chan struct{})
	g.postTail = done
	go func() {
		defer close(done)
		if prev != nil {
			<-prev
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := g.publishClaim(ctx, c); err != nil {
			g.bbLogOnce.Do(func() { log.Printf("blackboard: %v (repeats not logged)", err) })
		}
	}()
}

// announceWait re-posts our claim saying that the piece in play waits on the
// seats' pieces; they cut their think pause short (pause). Caller holds mu.
func (g *Game) announceWait(seats []int) {
	if g.coord == nil || g.myClaim == nil || len(seats) == 0 || g.piece == nil {
		return
	}
	c := *g.myClaim
	c.WaitOn = slices.Clone(seats)
	c.At = &[3]int{g.piece.row, g.piece.col, g.piece.orient}
	c.T = nowRFC()
	g.postAsync(c)
}

// waitedOn reports whether a teammate's claim of the last two seconds says it
// waits on our piece. Caller holds mu.
func (g *Game) waitedOn(now time.Time) bool {
	for seat, c := range g.claims {
		if seat != g.idx && c.Phase == phasePlanned && c.waitsOn(g.idx) && now.Sub(c.seenAt) < 2*time.Second && g.seatPresentLocked(seat) {
			return true
		}
	}
	return false
}

// pause is a think pause that ends early when a teammate's claim says it waits
// on our piece. False when the game or the agent stops.
func (g *Game) pause(ctx context.Context, d time.Duration) bool {
	if g.coord == nil || d <= g.a.tn.moveDelay {
		return g.wait(ctx, d)
	}
	g.mu.Lock()
	if g.waitedOn(time.Now()) {
		g.st.hurries++
		g.mu.Unlock()
		return g.wait(ctx, g.a.tn.moveDelay)
	}
	hurry := make(chan struct{})
	g.hurry = hurry
	g.mu.Unlock()
	ok := g.waitOr(ctx, d, hurry)
	g.mu.Lock()
	g.hurry = nil
	g.mu.Unlock()
	return ok
}

// awaitRev waits until our watch has delivered the blackboard's revision rev.
// NEVER call with mu held: the watcher folds under it.
func (g *Game) awaitRev(ctx context.Context, rev uint64, timeout time.Duration) (ok, timedOut bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		g.mu.Lock()
		ok := g.bbRev >= rev
		ch := g.bbNotify
		g.mu.Unlock()
		if ok {
			return true, false
		}
		select {
		case <-ch:
		case <-deadline.C:
			return false, true
		case <-ctx.Done():
			return false, false
		case <-g.a.stopCh:
			return false, false
		case <-g.ended:
			return false, false
		}
	}
}

// claimWatch folds our board's claims for the life of the game.
func (g *Game) claimWatch(ctx context.Context) {
	w, err := g.a.bb.Watch(ctx, g.coord.watch)
	if err != nil {
		g.bbLogOnce.Do(func() { log.Printf("blackboard: %v (repeats not logged)", err) })
		return
	}
	defer func() { _ = w.Stop() }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-g.a.stopCh:
			return
		case <-g.ended:
			return
		case e, ok := <-w.Updates():
			if !ok {
				return
			}
			if e == nil {
				continue
			}
			g.mu.Lock()
			g.foldClaimRaw(e.Key(), e.Value(), e.Revision(), e.Operation())
			g.mu.Unlock()
		}
	}
}

// foldClaimRaw folds one delivery of the watch: a put is the seat's claim, a
// delete or a purge (a TTL expiry) its end, a version or piece type we do not
// know no claim at all. Caller holds mu.
func (g *Game) foldClaimRaw(key string, val []byte, rev uint64, op jetstream.KeyValueOp) {
	if seat, err := strconv.Atoi(key[strings.LastIndexByte(key, '.')+1:]); err == nil {
		var c claim
		if op == jetstream.KeyValuePut && json.Unmarshal(val, &c) == nil && c.V == claimVersion && c.Type >= 0 && c.Type < len(pieces) {
			c.rev, c.prio, c.seenAt = rev, rev, time.Now()
			if old, ok := g.claims[seat]; ok && old.samePlacement(c) {
				c.prio = old.order() // a re-post keeps its place
			}
			g.claims[seat] = c
			if seat != g.idx && c.Phase == phasePlanned && c.waitsOn(g.idx) && g.hurry != nil {
				close(g.hurry) // a teammate waits on our piece
				g.hurry = nil
				g.st.hurries++
			}
		} else {
			delete(g.claims, seat)
		}
	}
	g.bbRev = max(g.bbRev, rev)
	close(g.bbNotify)
	g.bbNotify = make(chan struct{})
}

// dropClaim purges our key on the way out of a game.
func (g *Game) dropClaim(ctx context.Context) {
	if g.coord != nil {
		_ = g.a.bb.Purge(ctx, g.coord.key, jetstream.PurgeTTL(blackboardMarkerTTL))
	}
}

// seatAboutToSpawn reports whether a teammate's claim says their piece has
// locked, so that their next spawn is imminent.
func (g *Game) seatAboutToSpawn(seat int) bool { return g.claims[seat].Phase == phaseLocked }
