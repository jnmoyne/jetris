package main

// The path a piece takes to its planned column and orientation: Dijkstra over
// the moves the planner assumes (left, right, down, a quarter turn in place),
// with the stack and the other players' falling pieces as obstacles. Only its
// two ends go on the wire (guide §4.3).

import (
	"container/heap"
	"maps"
	"slices"
)

type pathMove uint8

const (
	moveLeft pathMove = iota
	moveRight
	moveDown
	moveCW
)

// pathBoxCost is the extra cost of a move into a teammate's imminent spawn box:
// going round it, two rows down, is cheaper.
const pathBoxCost = 6

// spawnBox is the columns a teammate's next piece appears in, and whether it is
// about to: they hold no piece, or their claim says it has locked.
type spawnBox struct {
	seat     int
	c0, c1   int
	imminent bool
}

func (b spawnBox) covers(cs [4]cell) bool {
	for _, c := range cs {
		if c.r >= spawnRow && c.r <= spawnRow+1 && c.c >= b.c0 && c.c <= b.c1 {
			return true
		}
	}
	return false
}

// boxed reports whether the cells meet a box somebody is about to spawn in.
func boxed(boxes []spawnBox, cs [4]cell) bool {
	return slices.ContainsFunc(boxes, func(b spawnBox) bool { return b.imminent && b.covers(cs) })
}

type pathState struct{ row, col, orient int }

// pathResult is where a path ends (the goal, or the waiting spot), the moves
// there and how many were rows down, and the seats whose falling pieces were in
// the way.
type pathResult struct {
	end      active
	reached  bool
	moves    []pathMove
	downs    int
	blockers []int
}

type pathNode struct {
	st   pathState
	cost float64
}

type pathHeap []pathNode

func (h pathHeap) Len() int              { return len(h) }
func (h pathHeap) Less(i, j int) bool    { return h[i].cost < h[j].cost }
func (h pathHeap) Swap(i, j int)         { h[i], h[j] = h[j], h[i] }
func (h *pathHeap) Push(x any)           { *h = append(*h, x.(pathNode)) }
func (h *pathHeap) Pop() any             { old := *h; n := len(old); x := old[n-1]; *h = old[:n-1]; return x }
func rotDist(from, to int) int           { return (to - from) & 3 }
func (s pathState) cells(pt int) [4]cell { return pieceCells(pt, s.orient, s.row, s.col) }

// search is one Dijkstra flood from where a piece stands. blockers is the seats
// whose falling pieces stopped it somewhere.
type search struct {
	pt       int
	start    pathState
	dist     map[pathState]float64
	prev     map[pathState]pathState
	via      map[pathState]pathMove
	closed   map[pathState]bool
	blockers map[int]bool
	found    *pathState
}

// flood searches from p. others is the cells of falling pieces by seat, live or
// forecast. With a goal it stops at the first state that meets it; without one
// it reaches everything there is. Caller holds mu.
func (g *Game) flood(p active, boxes []spawnBox, others map[cell]int, goal func(pathState) bool) *search {
	start := pathState{p.row, p.col, p.orient}
	s := &search{pt: p.pt, start: start, dist: map[pathState]float64{start: 0}, prev: map[pathState]pathState{},
		via: map[pathState]pathMove{}, closed: map[pathState]bool{}, blockers: map[int]bool{}}
	h := &pathHeap{{start, 0}}
	for h.Len() > 0 {
		n := heap.Pop(h).(pathNode)
		if s.closed[n.st] || n.cost > s.dist[n.st] {
			continue
		}
		s.closed[n.st] = true
		if goal != nil && goal(n.st) {
			st := n.st
			s.found = &st
			break
		}
		for _, m := range []pathMove{moveLeft, moveRight, moveDown, moveCW} {
			next := n.st
			switch m {
			case moveLeft:
				next.col--
			case moveRight:
				next.col++
			case moveDown:
				next.row++
			case moveCW:
				next.orient = (next.orient + 1) & 3
			}
			cs := next.cells(p.pt)
			if !g.canPlace(cs) {
				continue
			}
			hit := false
			for _, c := range cs {
				if seat, ok := others[c]; ok {
					s.blockers[seat] = true
					hit = true
				}
			}
			if hit {
				continue
			}
			cost := n.cost + 1
			if boxed(boxes, cs) {
				cost += pathBoxCost
			}
			if d, ok := s.dist[next]; ok && d <= cost {
				continue
			}
			s.dist[next] = cost
			s.prev[next] = n.st
			s.via[next] = m
			heap.Push(h, pathNode{next, cost})
		}
	}
	return s
}

// reach is the cheapest cost to every (orientation, column) the flood reached,
// at whatever row.
func (s *search) reach() map[[2]int]float64 {
	out := map[[2]int]float64{}
	for st := range s.closed {
		k := [2]int{st.orient, st.col}
		if d, ok := out[k]; !ok || s.dist[st] < d {
			out[k] = s.dist[st]
		}
	}
	return out
}

func (s *search) result(end pathState, reached bool) pathResult {
	res := pathResult{end: active{s.pt, end.orient, end.row, end.col}, reached: reached, blockers: slices.Sorted(maps.Keys(s.blockers))}
	for st := end; st != s.start; st = s.prev[st] {
		res.moves = append(res.moves, s.via[st])
		if s.via[st] == moveDown {
			res.downs++
		}
	}
	slices.Reverse(res.moves)
	return res
}

// findPath searches from p to the plan's orientation and column, at whatever
// row. It stops in the keep cells only if it must. Caller holds mu.
func (g *Game) findPath(p active, pl placement, boxes []spawnBox, keep map[cell]bool) pathResult {
	s := g.flood(p, boxes, g.othersAct, func(st pathState) bool { return st.col == pl.col && st.orient == pl.orient })
	if s.found != nil {
		return s.result(*s.found, true)
	}
	return s.result(s.waitingSpot(pl, boxes, keep), false)
}

// waitingSpot is where to wait when the goal is out of reach: nearest to it,
// clear of imminent spawn boxes and the keep cells where it can.
func (s *search) waitingSpot(pl placement, boxes []spawnBox, keep map[cell]bool) pathState {
	// Least first; the state itself makes the choice the same whatever the map
	// order.
	rank := func(st pathState) [6]float64 {
		cs := st.cells(s.pt)
		trouble := 0.0 // a spawn box is worse than a kept cell
		if boxed(boxes, cs) {
			trouble = 2
		}
		if slices.ContainsFunc(cs[:], func(c cell) bool { return keep[c] }) {
			trouble++
		}
		away := max(st.col-pl.col, pl.col-st.col) + rotDist(st.orient, pl.orient)
		return [6]float64{trouble, float64(away), s.dist[st], float64(st.row), float64(st.col), float64(st.orient)}
	}
	best, least := s.start, rank(s.start)
	for st := range s.closed {
		if r := rank(st); slices.Compare(r[:], least[:]) < 0 {
			best, least = st, r
		}
	}
	return best
}

// teammateBoxes is every other present seat's spawn box on our playfield.
// Caller holds mu.
func (g *Game) teammateBoxes() []spawnBox {
	if !g.shared() || g.seatsOnPF <= 1 {
		return nil
	}
	present := g.presentSlots(g.roster)
	var out []spawnBox
	for _, slot := range g.seatedSlots(present) {
		if slot == g.mySlot() {
			continue
		}
		seat := slot
		if g.mode == modeTeams {
			seat = g.team*g.teamSize() + slot
		}
		c0 := g.spawnColumnFor(slot, present)
		_, holds := g.othersPiece[seat]
		out = append(out, spawnBox{seat: seat, c0: c0, c1: c0 + 3, imminent: !holds || g.seatAboutToSpawn(seat)})
	}
	return out
}
