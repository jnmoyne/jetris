package main

import "testing"

// The walk is the whole path, rotations then shifts, up to the first blocked
// step.
func TestWalkWholePath(t *testing.T) {
	g := newGame(&Agent{name: "me"}, "walk", 0)
	g.mode, g.w = modeCooperative, 10
	p := active{pt: 2, orient: 0, row: 2, col: 4} // a T at its spawn

	// Free board: the plan is reached in one walk.
	plan := placement{orient: 1, col: 7}
	to, transient := g.walk(p, plan)
	if to.orient != 1 || to.col != 7 || to.row != p.row || transient {
		t.Fatalf("free walk = %+v (transient %v), want orient 1 col 7 on row %d", to, transient, p.row)
	}

	// A locked column in the way: the walk stops just before it.
	for r := 0; r < g.height(); r++ {
		g.locked[cell{r: r, c: 7}] = wireCell{O: true}
	}
	to, transient = g.walk(p, plan)
	if to.col >= 7 || to.orient != 1 || transient {
		t.Fatalf("walk into a locked column = %+v (transient %v), want it to stop short of column 7", to, transient)
	}
	// Nothing reachable at all: the walk returns the start.
	for r := 0; r < g.height(); r++ {
		g.locked[cell{r: r, c: 5}] = wireCell{O: true}
		g.locked[cell{r: r, c: 3}] = wireCell{O: true}
	}
	blocked := placement{orient: 0, col: 7}
	if to, transient := g.walk(p, blocked); to != p || transient {
		t.Fatalf("walled-in walk = %+v (transient %v), want the start, stack-blocked", to, transient)
	}
}
