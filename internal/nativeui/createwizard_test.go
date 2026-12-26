package nativeui

import (
	"reflect"
	"slices"
	"testing"

	"jetris/internal/config"
)

// "modern" gives the Modern preset whatever the custom editors hold, "custom"
// reads them, and a cooperative game drops the garbage rules either way.
func TestWizardRulesPreset(t *testing.T) {
	a := newTestApp()
	a.nextCountEd.SetText("2")
	a.holesEd.SetText("3")
	a.holdCb.Value = true
	a.attackTableCb.Value = true

	a.rulesEnum.Value = "modern"
	if got, want := a.customRules().Normalized(config.ModeCompetitive, config.SurvivalNone), (config.GameRules{NextCount: 2, Ghost: true, Hold: true, GarbageHoles: 3, GuidelineGarbage: true}); got != want {
		t.Fatalf("custom read-out = %+v, want %+v", got, want)
	}
	if !config.ModernRules().IsModern(config.ModeCompetitive, config.SurvivalNone) || !config.ModernRules().IsModern(config.ModeCooperative, config.SurvivalNone) {
		t.Fatal("the Modern preset should match itself in every mode")
	}
	if config.ModernRules().Normalized(config.ModeCooperative, config.SurvivalNone).GarbageHoles != 0 {
		t.Fatal("a cooperative game should store no garbage rules")
	}
	if got := a.wizardSpec().Rules; !got.IsModern(config.ModeCooperative, config.SurvivalNone) {
		t.Fatalf("the modern radio produced %+v", got)
	}
	custom := a.customRules()
	if custom.IsModern(config.ModeCompetitive, config.SurvivalNone) {
		t.Fatal("next 2 / holes 3 is not the Modern preset")
	}
	a.rulesEnum.Value = "custom"
	a.boardsEnum.Value = "multiple"
	a.countEd.SetText("1")
	if got := a.wizardSpec(); got.Mode != config.ModeCompetitive || got.Rules != custom.Normalized(config.ModeCompetitive, config.SurvivalNone) {
		t.Fatalf("the custom radio produced %+v, want the editors' %+v", got.Rules, custom)
	}
	// Custom rules equal to the preset's are the preset, and the lobby tags
	// them "modern".
	a.nextCountEd.SetText("6")
	a.holesEd.SetText("1")
	if !a.customRules().IsModern(config.ModeCompetitive, config.SurvivalNone) {
		t.Fatalf("custom rules %+v should match the Modern preset", a.customRules())
	}
	a.holdCb.Value = false
	if a.customRules().IsModern(config.ModeCompetitive, config.SurvivalNone) {
		t.Fatal("without the hold the rules are not the Modern preset")
	}
}

// The preset list shows the garbage rules only with several playfields, and the
// board and the deal only where a playfield is shared.
func TestModernSummaryPerShape(t *testing.T) {
	solo := modernSummary(config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 1}.Normalized())
	crew := modernSummary(config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 3}.Normalized())
	comp := modernSummary(config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2}.Normalized())
	teams := modernSummary(config.GameSpec{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2}.Normalized())
	names := func(rows [][2]string) map[string]bool {
		m := map[string]bool{}
		for _, r := range rows {
			m[r[0]] = true
		}
		return m
	}
	if n := names(solo); n["Garbage"] || n["Attacks"] || n["Board"] || n["Pieces"] {
		t.Errorf("a solo game's summary lists garbage or the board: %v", solo)
	}
	if n := names(crew); n["Garbage"] || !n["Board"] || !n["Pieces"] {
		t.Errorf("a crew's summary: %v", crew)
	}
	if n := names(comp); !n["Garbage"] || !n["Attacks"] || n["Board"] || n["Pieces"] {
		t.Errorf("a competitive summary: %v", comp)
	}
	if n := names(teams); !n["Garbage"] || !n["Board"] || !n["Pieces"] {
		t.Errorf("a teams summary: %v", teams)
	}
	if len(comp) != len(solo)+2 {
		t.Fatalf("competitive summary has %d rows, solo %d; want two garbage rows more", len(comp), len(solo))
	}
}

// Step 1's game types onto the modes. The seat count is per playfield when
// there are several.
func TestWizardSpecMapping(t *testing.T) {
	for _, tc := range []struct {
		name         string
		boards, kind string
		playfields   int
		count        string
		want         config.GameSpec
	}{
		{"single co-op", "single", "coop", 2, "3", config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 3}},
		{"single competitive", "single", "competitive", 2, "3", config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 3, Scoring: config.ScoringIndividual}},
		{"solo", "single", "coop", 2, "1", config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 1}},
		{"solo is solo whatever the kind radio says", "single", "competitive", 2, "1", config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 1}},
		{"multiple × 1", "multiple", "coop", 3, "1", config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 3}},
		{"multiple × 2", "multiple", "coop", 3, "2", config.GameSpec{Mode: config.ModeTeams, TeamCount: 3, TeamSize: 2, PlayerCount: 6, TeamNames: []string{"Green", "Blue", "Amber"}}},
	} {
		a := newTestApp()
		a.boardsEnum.Value, a.singleKindEnum.Value = tc.boards, tc.kind
		a.setPlayfieldCount(tc.playfields)
		a.countEd.SetText(tc.count)
		got := a.wizardSpec()
		want := tc.want
		want.InviteOnly = true // the wizard's default
		want.Rules = config.ModernRules()
		want.ExtraColumns, want.ExtraRows, want.SplitPieces = config.DefaultExtraColumns, config.DefaultExtraRows, false
		want = want.Normalized()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: wizardSpec() = %+v, want %+v", tc.name, got, want)
		}
	}
}

// Team names default to the piece colours. An edited one is trimmed and capped,
// a blank one gets its colour back, and only a teams game has any.
func TestWizardTeamNames(t *testing.T) {
	a := newTestApp()
	a.boardsEnum.Value = "multiple"
	a.setPlayfieldCount(3)
	a.countEd.SetText("2")
	if got := a.wizardSpec().TeamNames; !reflect.DeepEqual(got, []string{"Green", "Blue", "Amber"}) {
		t.Fatalf("a fresh wizard names the teams %v, want the piece colours", got)
	}
	a.teamNameEds[0].SetText("  Sharks ")
	a.teamNameEds[1].SetText("")
	a.teamNameEds[2].SetText("A very long team name indeed")
	got := a.wizardSpec().TeamNames
	if len(got) != 3 || got[0] != "Sharks" || got[1] != "Blue" || len([]rune(got[2])) != config.MaxTeamNameLen {
		t.Errorf("edited names = %v", got)
	}
	a.countEd.SetText("1")
	if got := a.wizardSpec().TeamNames; got != nil {
		t.Errorf("a board each carries team names %v", got)
	}
	a.boardsEnum.Value = "single"
	a.countEd.SetText("3")
	if got := a.wizardSpec().TeamNames; got != nil {
		t.Errorf("a single playfield carries team names %v", got)
	}
	a.boardsEnum.Value = "multiple"
	a.countEd.SetText("2")
	a.createWizStep = wizStepPlayers
	for _, size := range [][2]int{{360, 640}, {1200, 800}} {
		if d := a.createWizardOverlay(testCtx(size[0], size[1])); d.Size.X == 0 || d.Size.Y == 0 {
			t.Fatalf("step 3 with team names laid out empty at %dx%d", size[0], size[1])
		}
	}
}

// The seat count is at least one, blank and junk included. A player alone is
// never scored per seat.
func TestWizardCountFloor(t *testing.T) {
	a := newTestApp()
	for _, tc := range []struct {
		boards, kind string
		text         string
		want         int
	}{
		{"single", "coop", "1", 1}, {"single", "coop", "0", 1}, {"single", "coop", "", 1}, {"single", "coop", "x", 1}, {"single", "coop", "3", 3},
		{"single", "competitive", "1", 1}, {"single", "competitive", "", 1}, {"single", "competitive", "4", 4},
		{"multiple", "coop", "0", 1}, {"multiple", "coop", "1", 1}, {"multiple", "coop", "", 1}, {"multiple", "coop", "2", 2},
	} {
		a.boardsEnum.Value, a.singleKindEnum.Value = tc.boards, tc.kind
		a.countEd.SetText(tc.text)
		if got := a.wizardCount(); got != tc.want {
			t.Errorf("%s/%s with %q: wizardCount = %d, want %d", tc.boards, tc.kind, tc.text, got, tc.want)
		}
	}
	a.boardsEnum.Value, a.singleKindEnum.Value = "single", "competitive"
	a.countEd.SetText("1")
	if a.wizardIndividual() || a.wizardSpec().IndividualScoring() {
		t.Error("one player alone was scored per seat")
	}
	a.countEd.SetText("2")
	if !a.wizardIndividual() {
		t.Error("two players with the competitive kind were not scored per seat")
	}
}

// The playfield count defaults to two, is clamped, reads as one for a single
// playfield, and its slider rests on whole numbers.
func TestWizardPlayfieldCount(t *testing.T) {
	a := newTestApp()
	if got := a.wizardPlayfieldCount(); got != 1 {
		t.Errorf("a single playfield reads %d playfields, want 1", got)
	}
	a.boardsEnum.Value = "multiple"
	if got := a.wizardPlayfieldCount(); got != config.DefaultTeamCount {
		t.Errorf("a fresh wizard offers %d playfields, want %d", got, config.DefaultTeamCount)
	}
	for _, tc := range []struct{ set, want int }{
		{1, config.MinTeamCount}, {2, 2}, {4, 4},
		{config.MaxTeamCount, config.MaxTeamCount}, {config.MaxTeamCount + 3, config.MaxTeamCount},
	} {
		a.setPlayfieldCount(tc.set)
		if got := a.wizardPlayfieldCount(); got != tc.want {
			t.Errorf("setPlayfieldCount(%d) → %d playfields, want %d", tc.set, got, tc.want)
		}
		if got := playfieldsRange.value(a.playfieldsFloat.Value); got != tc.want {
			t.Errorf("setPlayfieldCount(%d): slider reads %d, want %d", tc.set, got, tc.want)
		}
	}
	for n := config.MinTeamCount; n <= config.MaxTeamCount; n++ {
		if got := playfieldsRange.value(playfieldsRange.pos(n)); got != n {
			t.Errorf("playfield-count detent %d round-tripped to %d", n, got)
		}
	}
}

// Split pieces is off by default, honoured only where a playfield is shared,
// and never part of the Modern preset.
func TestWizardSplitPieces(t *testing.T) {
	a := newTestApp()
	if a.splitPiecesCb.Value {
		t.Fatal("a fresh wizard distributes the pieces")
	}
	a.splitPiecesCb.Value = true
	a.rulesEnum.Value = "custom"
	a.boardsEnum.Value = "multiple"
	a.countEd.SetText("2")
	if !a.wizardSpec().SplitsPieces() {
		t.Error("a checked box in a 2v2 did not split the pieces")
	}
	a.countEd.SetText("1")
	if a.wizardSpec().SplitsPieces() {
		t.Error("a team of one split its pieces")
	}
	a.boardsEnum.Value = "single"
	a.countEd.SetText("3")
	if !a.wizardSpec().SplitsPieces() {
		t.Error("a checked box in a crew of three did not split the pieces")
	}
	a.countEd.SetText("1")
	if a.wizardSpec().SplitsPieces() {
		t.Error("a solo game split its pieces")
	}
	a.countEd.SetText("3")
	a.splitPiecesCb.Value = false
	if a.wizardSpec().SplitsPieces() {
		t.Error("an unchecked box split the pieces")
	}
	a.splitPiecesCb.Value = true
	a.rulesEnum.Value = "modern"
	if a.wizardSpec().SplitsPieces() {
		t.Error("the Modern preset dealt the pieces out")
	}
}

// "topout" has no line goal. "lines" has the editor's number, capped, or the
// default when blank or junk.
func TestWizardLineGoal(t *testing.T) {
	a := newTestApp()
	if a.lengthEnum.Value != "topout" || a.wizardLineGoal() != 0 || a.wizardSpec().LineGoal != 0 {
		t.Fatalf("a fresh wizard runs to %d lines, want until top out", a.wizardLineGoal())
	}
	if a.lineGoalEd.Text() != "40" {
		t.Errorf("the lines editor opens at %q, want 40", a.lineGoalEd.Text())
	}
	a.lengthEnum.Value = "lines"
	for text, want := range map[string]int{"40": 40, "": config.DefaultLineGoal, "x": config.DefaultLineGoal, "0": config.DefaultLineGoal, "1": 1, "150": 150, "5000": config.MaxLineGoal} {
		a.lineGoalEd.SetText(text)
		if got := a.wizardLineGoal(); got != want {
			t.Errorf("lines %q: wizardLineGoal = %d, want %d", text, got, want)
		}
		if got := a.wizardSpec().LineGoal; got != want {
			t.Errorf("lines %q: spec line goal = %d, want %d", text, got, want)
		}
	}
	a.lengthEnum.Value = "topout"
	if a.wizardSpec().LineGoal != 0 {
		t.Error("until top out kept a line goal")
	}
}

// Survival is off by default and on several playfields, where drawing the step
// resets the radio. A stale tier reads as Normal, there is no line goal, and
// custom holes are at least one.
func TestWizardSurvival(t *testing.T) {
	a := newTestApp()
	if a.survivalEnum.Value != string(config.SurvivalNormal) {
		t.Errorf("the tier radio opens on %q, want normal", a.survivalEnum.Value)
	}
	if a.wizardSurvival() != config.SurvivalNone || a.wizardSpec().Survival != config.SurvivalNone {
		t.Fatal("a fresh wizard raises the floor")
	}
	a.lengthEnum.Value = "survival"
	a.lineGoalEd.SetText("40")
	if spec := a.wizardSpec(); spec.Survival != config.SurvivalNormal || spec.LineGoal != 0 || spec.Rules.GarbageHoles != 1 || spec.Rules.GuidelineGarbage {
		t.Errorf("survival spec = %+v, want the Normal floor, no goal, one hole", spec)
	}
	a.survivalEnum.Value = "hard"
	if spec := a.wizardSpec(); spec.Survival != config.SurvivalHard {
		t.Errorf("hard tier read as %q", spec.Survival)
	}
	a.survivalEnum.Value = "too_easy"
	if spec := a.wizardSpec(); spec.Survival != config.SurvivalTooEasy {
		t.Errorf("too easy tier read as %q", spec.Survival)
	}
	a.survivalEnum.Value = "lunatic"
	if spec := a.wizardSpec(); spec.Survival != config.SurvivalNormal {
		t.Errorf("a stale tier read as %q, want normal", spec.Survival)
	}
	a.survivalEnum.Value = "easy"
	a.rulesEnum.Value = "custom"
	a.holesEd.SetText("0")
	if spec := a.wizardSpec(); spec.Survival != config.SurvivalEasy || spec.Rules.GarbageHoles != config.MinSurvivalHoles {
		t.Errorf("custom rules with no holes gave %+v, want one hole", spec)
	}
	a.holesEd.SetText("3")
	a.randomHolesCb.Value = true
	if spec := a.wizardSpec(); spec.Rules.GarbageHoles != 3 || !spec.Rules.RandomGarbageHoles {
		t.Errorf("custom holes lost: %+v", spec.Rules)
	}
	// Several playfields.
	a.boardsEnum.Value = "multiple"
	a.countEd.SetText("1")
	if spec := a.wizardSpec(); spec.Survival != config.SurvivalNone || spec.Mode != config.ModeCompetitive {
		t.Errorf("a board each kept the floor: %+v", spec)
	}
	a.createWizStep = wizStepRules
	if d := a.createWizardOverlay(testCtx(1200, 800)); d.Size.X == 0 {
		t.Fatal("the rules step laid out empty")
	}
	if a.lengthEnum.Value != "topout" {
		t.Errorf("the length radio reads %q on several playfields, want topout", a.lengthEnum.Value)
	}
	// Back to one playfield, with the tiers shown.
	a.boardsEnum.Value = "single"
	a.countEd.SetText("2")
	a.lengthEnum.Value = "survival"
	for _, rules := range []string{"modern", "custom"} {
		a.rulesEnum.Value = rules
		if d := a.createWizardOverlay(testCtx(1200, 800)); d.Size.X == 0 {
			t.Fatalf("the survival rules step (%s) laid out empty", rules)
		}
	}
	for tier, want := range map[config.Survival]string{
		config.SurvivalTooEasy: "Too easy — one row every 20 s at level 1, every 8 s by level 15",
		config.SurvivalEasy:    "Easy — one row every 2.5 s at level 1, every 1 s by level 15",
		config.SurvivalNormal:  "Normal — 1 to 4 rows every 3 s at level 1, every 1.5 s by level 15",
		config.SurvivalHard:    "Hard — 4 rows every 5 s at level 1, every 1 s by level 15",
	} {
		if got := survivalTierLabel(tier); got != want {
			t.Errorf("tier label = %q, want %q", got, want)
		}
	}
	if rows := modernSummary(config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 1, Survival: config.SurvivalEasy}); rows[len(rows)-1][0] != "Garbage" {
		t.Errorf("the preset summary of a survival game ends with %v, want a Garbage line", rows[len(rows)-1])
	}
}

// Extra rows are clamped, the slider rests on whole rows, and custom rules
// carry them only to a shared playfield. The Modern preset keeps the default.
func TestWizardExtraRows(t *testing.T) {
	a := newTestApp()
	if a.extraRows != config.DefaultExtraRows {
		t.Fatalf("a fresh wizard adds %d rows, want %d", a.extraRows, config.DefaultExtraRows)
	}
	for _, tc := range []struct{ set, want int }{{-1, 0}, {0, 0}, {5, 5}, {10, 10}, {11, 10}} {
		a.setExtraRows(tc.set)
		if a.extraRows != tc.want || extraRowsRange.value(a.extraRowsFloat.Value) != tc.want {
			t.Errorf("setExtraRows(%d) → %d (slider %d), want %d", tc.set, a.extraRows, extraRowsRange.value(a.extraRowsFloat.Value), tc.want)
		}
	}
	for n := config.MinExtraRows; n <= config.MaxExtraRows; n++ {
		if got := extraRowsRange.value(extraRowsRange.pos(n)); got != n {
			t.Errorf("extra-rows detent %d round-tripped to %d", n, got)
		}
	}
	a.setExtraRows(5)
	a.setExtraColumns(6)
	a.rulesEnum.Value = "custom"
	a.countEd.SetText("3")
	if spec := a.wizardSpec(); spec.ExtraRows != 5 || spec.ExtraColumns != 6 {
		t.Errorf("custom rules produced %d extra rows, %d columns; want 5 and 6", spec.ExtraRows, spec.ExtraColumns)
	}
	a.boardsEnum.Value = "multiple"
	a.countEd.SetText("1")
	if spec := a.wizardSpec(); spec.ExtraRows != 0 || spec.ExtraColumns != 0 {
		t.Errorf("a board each kept %d extra rows, %d columns", spec.ExtraRows, spec.ExtraColumns)
	}
	a.boardsEnum.Value = "single"
	a.countEd.SetText("3")
	a.rulesEnum.Value = "modern"
	if spec := a.wizardSpec(); spec.ExtraRows != config.DefaultExtraRows || spec.ExtraColumns != config.DefaultExtraColumns {
		t.Errorf("the Modern preset produced %d extra rows, %d columns; want the defaults", spec.ExtraRows, spec.ExtraColumns)
	}
}

// Only an open game has an agent policy. The number is clamped to the seats,
// per team in a teams game, and blank reads as one.
func TestWizardAgentsPolicy(t *testing.T) {
	a := newTestApp()
	a.countEd.SetText("3")
	a.allowAgentsCb.Value = true
	a.maxAgentsEd.SetText("9")
	if spec := a.wizardSpec(); !spec.InviteOnly || spec.MaxAgents != 0 {
		t.Errorf("an invite-only game carries an agent policy: %+v", spec)
	}
	a.createJoinEnum.Value = "open"
	if spec := a.wizardSpec(); spec.InviteOnly || spec.MaxAgents != 3 {
		t.Errorf("an open game's policy = %d, want 3 (clamped to the seats)", spec.MaxAgents)
	}
	a.maxAgentsEd.SetText("")
	if spec := a.wizardSpec(); spec.MaxAgents != 1 {
		t.Errorf("a blank max-agents reads as %d, want 1", spec.MaxAgents)
	}
	a.allowAgentsCb.Value = false
	if spec := a.wizardSpec(); spec.MaxAgents != 0 {
		t.Errorf("an unchecked box let %d agents in", spec.MaxAgents)
	}
	// Agents pause when alone only in an open game they may join.
	a.pauseAgentsCb.Value = true
	if spec := a.wizardSpec(); spec.AgentsPauseAlone {
		t.Error("agents pause when alone in a game they may not join")
	}
	a.allowAgentsCb.Value = true
	if spec := a.wizardSpec(); !spec.AgentsPauseAlone {
		t.Error("the pause-when-alone box was not read")
	}
	a.createJoinEnum.Value = "invite"
	if spec := a.wizardSpec(); spec.AgentsPauseAlone {
		t.Error("an invite-only game carries the pause-when-alone rule")
	}
	a.createJoinEnum.Value = "open"
	a.boardsEnum.Value = "multiple"
	a.countEd.SetText("2")
	a.maxAgentsEd.SetText("9")
	if spec := a.wizardSpec(); spec.Mode != config.ModeTeams || spec.MaxAgents != 2 {
		t.Errorf("a teams game's policy = %d (mode %v), want 2: clamped to the players per team", spec.MaxAgents, spec.Mode)
	}
}

// Step 1 lays out at every playfield count, down to the narrowest window.
func TestWizardTypeStepRenders(t *testing.T) {
	for n := config.MinTeamCount; n <= config.MaxTeamCount; n++ {
		a := newTestApp()
		a.boardsEnum.Value = "multiple"
		a.setPlayfieldCount(n)
		a.countEd.SetText("2")
		a.createWizStep = wizStepType
		for _, size := range [][2]int{{360, 640}, {1200, 800}} {
			if d := a.createWizardOverlay(testCtx(size[0], size[1])); d.Size.X == 0 || d.Size.Y == 0 {
				t.Fatalf("%d playfields at %dx%d: wizard laid out empty", n, size[0], size[1])
			}
		}
	}
	for _, kind := range []string{"coop", "competitive"} {
		a := newTestApp()
		a.singleKindEnum.Value = kind
		a.countEd.SetText("1")
		a.createWizStep = wizStepType
		for _, size := range [][2]int{{360, 640}, {1200, 800}} {
			if d := a.createWizardOverlay(testCtx(size[0], size[1])); d.Size.X == 0 || d.Size.Y == 0 {
				t.Fatalf("single %s at %dx%d: wizard laid out empty", kind, size[0], size[1])
			}
		}
	}
}

// The custom rules open at the Modern preset, in every mode.
func TestWizardCustomDefaults(t *testing.T) {
	a := newTestApp()
	for _, mode := range []config.GameMode{config.ModeCooperative, config.ModeCompetitive, config.ModeTeams} {
		if got, want := a.customRules().Normalized(mode, config.SurvivalNone), config.ModernRules().Normalized(mode, config.SurvivalNone); got != want {
			t.Errorf("%s: a fresh wizard's custom rules = %+v, want the Modern preset %+v", mode, got, want)
		}
	}
	if a.nextCountEd.Text() != "6" || a.holesEd.Text() != "1" || !a.holdCb.Value || !a.attackTableCb.Value || a.bagEnum.Value != "single" {
		t.Errorf("the custom widgets do not show the preset: next %q, holes %q, hold %v, guideline garbage %v, bag %q",
			a.nextCountEd.Text(), a.holesEd.Text(), a.holdCb.Value, a.attackTableCb.Value, a.bagEnum.Value)
	}
	// Blank editors fall back to the preset too.
	a.nextCountEd.SetText("")
	a.holesEd.SetText("")
	if r := a.customRules(); r.NextCount != config.MaxNextCount || r.GarbageHoles != 1 {
		t.Errorf("blank editors read as next %d, holes %d; want the preset's 6 and 1", r.NextCount, r.GarbageHoles)
	}
	// setCustomRules round-trips every rule.
	want := config.GameRules{NextCount: 2, Ghost: false, Hold: false, Bag: config.BagNone, ShowHeadroom: true, GarbageHoles: 3, RandomGarbageHoles: true}
	a.setCustomRules(want)
	if got := a.customRules(); got != want {
		t.Errorf("setCustomRules → customRules = %+v, want %+v", got, want)
	}
}

// modernNames reports whether the Modern preset's list has a line for rule.
func modernNames(rule string) bool {
	rows := modernSummary(config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 1})
	return slices.ContainsFunc(rows, func(row [2]string) bool { return row[0] == rule })
}

// The piece-bag radio: junk reads as the 7-bag, and each kind has its own hint.
func TestWizardBag(t *testing.T) {
	a := newTestApp()
	if got := a.wizardBag(); got != config.BagSingle {
		t.Fatalf("a fresh wizard deals %q, want the 7-bag", got)
	}
	for value, want := range map[string]config.Bag{"double": config.BagDouble, "none": config.BagNone, "single": config.BagSingle, "junk": config.BagSingle} {
		a.bagEnum.Value = value
		if got := a.customRules().Bag; got != want {
			t.Errorf("radio %q: custom rules deal %q, want %q", value, got, want)
		}
	}
	if !modernNames("Piece bag") {
		t.Error("the Modern preset's list does not name its bag")
	}
	hints := map[string]bool{}
	for _, bag := range []config.Bag{config.BagSingle, config.BagDouble, config.BagNone} {
		hints[bagHint(bag)] = true
	}
	if len(hints) != 3 {
		t.Errorf("the three bag kinds share a hint: %v", hints)
	}
}

// Hidden rows are off by default and never part of the Modern preset.
func TestWizardHiddenRows(t *testing.T) {
	a := newTestApp()
	if a.headroomCb.Value || a.customRules().ShowHeadroom {
		t.Fatal("a fresh wizard shows the hidden rows; they are off by default")
	}
	a.headroomCb.Value = true
	if !a.customRules().ShowHeadroom {
		t.Error("the checkbox does not reach the custom rules")
	}
	if config.ModernRules().ShowHeadroom {
		t.Error("the Modern preset shows the hidden rows")
	}
	if !modernNames("Hidden rows") {
		t.Error("the Modern preset's list does not name the hidden rows")
	}
}

// All three steps lay out, for both join choices.
func TestWizardStepsAndLabels(t *testing.T) {
	if wizStepCount != 3 || wizStepType != 1 || wizStepRules != 2 || wizStepPlayers != 3 {
		t.Fatalf("the wizard has %d steps (%d/%d/%d), want three", wizStepCount, wizStepType, wizStepRules, wizStepPlayers)
	}
	a := newTestApp()
	for _, step := range []int{wizStepType, wizStepRules, wizStepPlayers} {
		a.createWizStep = step
		for _, join := range []string{"invite", "open"} {
			a.createJoinEnum.Value = join
			if d := a.createWizardOverlay(testCtx(1200, 800)); d.Size.X == 0 || d.Size.Y == 0 {
				t.Fatalf("step %d (%s) laid out empty", step, join)
			}
		}
	}
}

// The game's name, cut to what a game ID can be. A blank one leaves the game to
// a generated ID.
func TestWizardGameName(t *testing.T) {
	a := newTestApp()
	if got := a.wizardSpec().Name; got != "" {
		t.Errorf("a blank editor named the game %q", got)
	}
	a.gameNameEd.SetText("Friday night!")
	if got := a.wizardSpec().Name; got != "Friday-night" {
		t.Errorf("spec name = %q, want Friday-night", got)
	}
	if got := a.wizardName(); got != "Friday-night" {
		t.Errorf("wizardName() = %q, want Friday-night", got)
	}
	// Nothing usable in it: a generated ID, and no complaint.
	a.gameNameEd.SetText("!!!")
	if got := a.wizardSpec().Name; got != "" {
		t.Errorf("spec name = %q, want empty", got)
	}
	if got := a.wizardNameErr(a.wizardName()); got != "" {
		t.Errorf("wizardNameErr = %q, want no complaint", got)
	}
}

// A name the game cannot have is refused. Without a lobby only the reserved
// name can be judged.
func TestWizardGameNameReserved(t *testing.T) {
	a := newTestApp()
	a.gameNameEd.SetText("Lobby")
	if got := a.wizardNameErr(a.wizardName()); got == "" {
		t.Error("the lobby's own name was accepted")
	}
	a.gameNameEd.SetText("lobbies")
	if got := a.wizardNameErr(a.wizardName()); got != "" {
		t.Errorf("wizardNameErr = %q, want no complaint", got)
	}
}
