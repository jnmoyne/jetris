package game

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"jetris/internal/config"
)

// The agents' ports must match these numbers exactly.
func TestSurvivalInterval(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	for _, tc := range []struct {
		tier  config.Survival
		level int
		want  time.Duration
	}{
		{config.SurvivalTooEasy, 1, ms(20000)}, {config.SurvivalTooEasy, 8, ms(14000)}, {config.SurvivalTooEasy, 15, ms(8000)},
		{config.SurvivalSuperEasy, 1, ms(10000)}, {config.SurvivalSuperEasy, 8, ms(7000)}, {config.SurvivalSuperEasy, 15, ms(4000)},
		{config.SurvivalVeryEasy, 1, ms(5000)}, {config.SurvivalVeryEasy, 8, ms(3500)}, {config.SurvivalVeryEasy, 15, ms(2000)},
		{config.SurvivalEasy, 1, ms(2500)}, {config.SurvivalEasy, 8, ms(1750)}, {config.SurvivalEasy, 15, ms(1000)},
		{config.SurvivalNormal, 1, ms(3000)}, {config.SurvivalNormal, 8, ms(2250)}, {config.SurvivalNormal, 15, ms(1500)},
		{config.SurvivalHard, 1, ms(5000)}, {config.SurvivalHard, 8, ms(3000)}, {config.SurvivalHard, 15, ms(1000)},
		{config.SurvivalEasy, 0, ms(2500)}, {config.SurvivalEasy, 99, ms(1000)},
		{config.SurvivalNone, 5, 0}, {"bogus", 5, 0},
	} {
		if got := SurvivalInterval(tc.tier, tc.level); got != tc.want {
			t.Errorf("SurvivalInterval(%q, %d) = %v, want %v", tc.tier, tc.level, got, tc.want)
		}
	}
	// The floor never slows down as the level rises.
	for _, tier := range config.SurvivalTiers() {
		for l := MinLevel; l < MaxLevel; l++ {
			if SurvivalInterval(tier, l+1) > SurvivalInterval(tier, l) {
				t.Errorf("%s: the interval grows from level %d to %d", tier, l, l+1)
			}
		}
	}
}

// Each tier below Easy rises half as often as the one above it.
func TestSurvivalEasierTiers(t *testing.T) {
	tiers := config.SurvivalTiers()
	easy := slices.Index(tiers, config.SurvivalEasy)
	if easy != 3 {
		t.Fatalf("SurvivalTiers() = %v, want three tiers below easy", tiers)
	}
	for i := easy - 1; i >= 0; i-- {
		p, above := SurvivalPaceOf(tiers[i]), SurvivalPaceOf(tiers[i+1])
		if p.Start != 2*above.Start || p.End != 2*above.End || p.MinRows != 1 || p.MaxRows != 1 {
			t.Errorf("%s: pace %+v, want one row a raise at twice %s's intervals %+v", tiers[i], p, tiers[i+1], above)
		}
	}
}

// Only Normal draws: one to four rows, the same for every peer.
func TestSurvivalRaiseRows(t *testing.T) {
	for raise := 1; raise <= 50; raise++ {
		for _, tier := range []config.Survival{config.SurvivalTooEasy, config.SurvivalSuperEasy, config.SurvivalVeryEasy, config.SurvivalEasy} {
			if got := SurvivalRaiseRows(tier, 42, raise); got != 1 {
				t.Fatalf("%s raise %d brings %d rows", tier, raise, got)
			}
		}
		if got := SurvivalRaiseRows(config.SurvivalHard, 42, raise); got != 4 {
			t.Fatalf("hard raise %d brings %d rows", raise, got)
		}
	}
	if got := SurvivalRaiseRows(config.SurvivalNone, 42, 1); got != 0 {
		t.Errorf("no floor, but %d rows", got)
	}
	seen := map[int]bool{}
	for raise := 1; raise <= 50; raise++ {
		n := SurvivalRaiseRows(config.SurvivalNormal, 42, raise)
		if n < 1 || n > 4 {
			t.Fatalf("normal raise %d brings %d rows", raise, n)
		}
		if again := SurvivalRaiseRows(config.SurvivalNormal, 42, raise); again != n {
			t.Fatalf("normal raise %d: %d rows, then %d", raise, n, again)
		}
		seen[n] = true
	}
	if len(seen) < 3 {
		t.Errorf("fifty normal raises only ever brought %v rows", seen)
	}
	if SurvivalRaiseRows(config.SurvivalNormal, 42, 1) == SurvivalRaiseRows(config.SurvivalNormal, 43, 1) &&
		SurvivalRaiseRows(config.SurvivalNormal, 42, 2) == SurvivalRaiseRows(config.SurvivalNormal, 43, 2) &&
		SurvivalRaiseRows(config.SurvivalNormal, 42, 3) == SurvivalRaiseRows(config.SurvivalNormal, 43, 3) {
		t.Error("two seeds deal the same first three raises")
	}
}

// By default the well moves every four rows, however they are chunked into
// raises.
func TestSurvivalHoles(t *testing.T) {
	const width = 10
	whole := SurvivalHoles(width, 1, 0, 12, false, 7)
	if len(whole) != 12 {
		t.Fatalf("%d rows drawn, want 12", len(whole))
	}
	for n := 1; n < 12; n++ {
		same := n/SurvivalWellSpan == (n-1)/SurvivalWellSpan
		if got := reflect.DeepEqual(whole[n], whole[n-1]); got != same {
			t.Errorf("rows %d and %d: same well %v, want %v (%v / %v)", n-1, n, got, same, whole[n-1], whole[n])
		}
	}
	// Chunked as raises would come: the same draws.
	var chunked [][]int
	for _, r := range [][2]int{{0, 3}, {3, 1}, {4, 4}, {8, 4}} {
		chunked = append(chunked, SurvivalHoles(width, 1, r[0], r[1], false, 7)...)
	}
	if !reflect.DeepEqual(chunked, whole) {
		t.Errorf("chunked raises drew %v, one raise %v", chunked, whole)
	}
	// The draws are independent: any seed where rows 3 and 4 differ
	// proves the boundary.
	moved := false
	for seed := uint64(1); seed < 20; seed++ {
		h := SurvivalHoles(width, 1, 0, 5, false, seed)
		if !reflect.DeepEqual(h[3], h[4]) {
			moved = true
		}
		if !reflect.DeepEqual(h[0], h[3]) {
			t.Errorf("seed %d: rows 0 and 3 differ", seed)
		}
	}
	if !moved {
		t.Error("the well never moves at row 4")
	}
	// Random holes: every row has its own draw.
	messy := SurvivalHoles(width, 1, 0, 8, true, 7)
	distinct := 0
	for n := 1; n < 8; n++ {
		if !reflect.DeepEqual(messy[n], messy[n-1]) {
			distinct++
		}
	}
	if distinct < 4 {
		t.Errorf("random holes drew only %d changes over 8 rows: %v", distinct, messy)
	}
	// At least one, at most MaxGarbageHoles, never the whole width.
	if got := SurvivalHoles(width, 0, 0, 1, false, 7); len(got) != 1 || len(got[0]) != config.MinSurvivalHoles {
		t.Errorf("zero holes drew %v", got)
	}
	if got := SurvivalHoles(width, 9, 0, 1, false, 7); len(got[0]) != config.MaxGarbageHoles {
		t.Errorf("nine holes drew %v", got)
	}
	if got := SurvivalHoles(3, 4, 0, 1, false, 7); len(got[0]) != 2 {
		t.Errorf("four holes on a 3-wide board drew %v", got)
	}
	for _, row := range SurvivalHoles(width, 3, 0, 4, false, 7) {
		if len(row) != 3 || row[0] >= row[1] || row[1] >= row[2] || row[2] >= width {
			t.Errorf("three holes drew %v", row)
		}
	}
	if SurvivalHoles(width, 1, 0, 0, false, 7) != nil {
		t.Error("no rows, but holes")
	}
	// The bottom rows of a raise carry exactly the holes.
	pf := NewPlayfieldWithHeight(width, 24)
	holes := SurvivalHoles(width, 1, 0, 2, false, 7)
	rows, topped, full := pf.ProjectShrinkCascade(2, 0, holes)
	if topped != nil || full {
		t.Fatalf("an empty board topped %v / full %v", topped, full)
	}
	for k, row := range rows[22:] {
		for c, cell := range row.Cells {
			want := c != holes[k][0]
			if cell.Occupied != want || (want && !cell.Adversarial) {
				t.Errorf("raised row %d col %d: %+v", k, c, cell)
			}
		}
	}
}
