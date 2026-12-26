package nativeui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/game"
)

// The create-game wizard's three steps. All of them read into one
// config.GameSpec (wizardSpec).
const (
	wizStepType    = 1 // name, playfields and seats
	wizStepRules   = 2 // length, and the Modern preset or custom rules
	wizStepPlayers = 3 // invite-only, or open with an agent policy
	wizStepCount   = 3
)

// handleCreateWizard dispatches the wizard's buttons and reports whether it is
// open.
func (a *App) handleCreateWizard(gtx C) bool {
	if a.createWizStep == 0 {
		a.wizNameErr = ""
		return false
	}
	if a.wizCancelBtn.Clicked(gtx) {
		a.createWizStep = 0
		return false
	}
	// A name the game cannot have holds the wizard on the step.
	a.wizNameErr = a.wizardNameErr(a.wizardName())
	if a.wizBackBtn.Clicked(gtx) && a.createWizStep > wizStepType {
		a.createWizStep--
	}
	if a.wizNextBtn.Clicked(gtx) && a.wizNameErr == "" {
		if a.createWizStep < wizStepPlayers {
			a.createWizStep++
		} else {
			a.finishCreateWizard()
		}
	}
	return a.createWizStep != 0
}

// wizardName is what a game with the typed name would be called, "" for one
// that goes by a generated ID.
func (a *App) wizardName() string {
	return config.GameName(a.gameNameEd.Text())
}

// wizardNameErr is why a game cannot be called name, or "". A name is the
// game's ID, so no two games share one. This checks the lobby as this client
// sees it; the create itself is the arbiter.
func (a *App) wizardNameErr(name string) string {
	if name == "" {
		return ""
	}
	if config.GameNameReserved(name) {
		return fmt.Sprintf("%q is the lobby's own name — pick another.", name)
	}
	lb := a.getLobby()
	if lb == nil {
		return ""
	}
	if _, taken := lb.Games()[name]; taken {
		return fmt.Sprintf("A game called %s is already on the list — pick another name.", name)
	}
	return ""
}

func (a *App) wizardMultiple() bool { return a.boardsEnum.Value == "multiple" }

// wizardIndividual reports a single playfield scored per seat. One player alone
// is a solo game, scored as itself.
func (a *App) wizardIndividual() bool {
	return !a.wizardMultiple() && a.wizardCount() > 1 && a.singleKindEnum.Value == "competitive"
}

// wizardCount is the number of players per playfield.
func (a *App) wizardCount() int { return max(1, editorInt(&a.countEd, 1)) }

// editorInt is the number in the editor, or def if it is blank or junk.
func editorInt(ed *widget.Editor, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(ed.Text()))
	if err != nil {
		return def
	}
	return n
}

// wizardTeamNames reads the team-name editors; a blank one gets its default.
func (a *App) wizardTeamNames(n int) []string {
	names := make([]string, 0, n)
	for t := range min(n, len(a.teamNameEds)) {
		names = append(names, a.teamNameEds[t].Text())
	}
	return config.NormalizeTeamNames(names, n)
}

var extraColsRange = knobRange{config.MinExtraColumns, config.MaxExtraColumns, 1}

// setExtraColumns sets how many columns a shared board gains per seat beyond
// the first, and mirrors it onto the slider.
func (a *App) setExtraColumns(v int) {
	a.extraCols = min(max(v, config.MinExtraColumns), config.MaxExtraColumns)
	a.extraColsFloat.Value = extraColsRange.pos(a.extraCols)
}

var extraRowsRange = knobRange{config.MinExtraRows, config.MaxExtraRows, 1}

// setExtraRows is setExtraColumns for the board's rows.
func (a *App) setExtraRows(v int) {
	a.extraRows = config.ExtraRowsPerPlayer(v)
	a.extraRowsFloat.Value = extraRowsRange.pos(a.extraRows)
}

var playfieldsRange = knobRange{config.MinTeamCount, config.MaxTeamCount, 1}

// setPlayfieldCount sets how many boards a multi-playfield game has, and
// mirrors it onto the slider.
func (a *App) setPlayfieldCount(v int) {
	a.playfieldCount = config.NormalizeTeamCount(v)
	a.playfieldsFloat.Value = playfieldsRange.pos(a.playfieldCount)
}

func (a *App) wizardPlayfieldCount() int {
	if !a.wizardMultiple() {
		return 1
	}
	return config.NormalizeTeamCount(a.playfieldCount)
}

// wizardSurvival is the chosen survival tier. Several playfields raise garbage
// at each other, so a stale choice is ignored there.
func (a *App) wizardSurvival() config.Survival {
	if a.wizardMultiple() || a.lengthEnum.Value != "survival" {
		return config.SurvivalNone
	}
	tier := config.Survival(a.survivalEnum.Value).Normalized()
	if tier == config.SurvivalNone {
		tier = config.SurvivalNormal
	}
	return tier
}

// wizardLineGoal is the chosen number of lines, 0 for the other game lengths.
func (a *App) wizardLineGoal() int {
	if a.lengthEnum.Value != "lines" {
		return 0
	}
	n := editorInt(&a.lineGoalEd, 0)
	if n < 1 {
		n = config.DefaultLineGoal
	}
	return config.NormalizeLineGoal(n)
}

// wizardSpec reads every step into the normalized creation spec. A single
// playfield is a cooperative-mode board, scored together or per seat. Several
// playfields are a competitive game with one player each, a teams game with
// more.
func (a *App) wizardSpec() config.GameSpec {
	spec := config.GameSpec{
		Name:       a.gameNameEd.Text(),
		LineGoal:   a.wizardLineGoal(),
		Survival:   a.wizardSurvival(),
		InviteOnly: a.createJoinEnum.Value == "invite",
	}
	count := a.wizardCount()
	if a.wizardMultiple() {
		n := a.wizardPlayfieldCount()
		if count == 1 {
			spec.Mode, spec.PlayerCount = config.ModeCompetitive, n
		} else {
			spec.Mode, spec.TeamCount, spec.TeamSize, spec.PlayerCount = config.ModeTeams, n, count, n*count
			spec.TeamNames = a.wizardTeamNames(n)
		}
	} else {
		spec.Mode, spec.PlayerCount = config.ModeCooperative, count
		if a.wizardIndividual() {
			spec.Scoring = config.ScoringIndividual
		}
	}
	if a.rulesEnum.Value == "custom" {
		spec.Rules = a.customRules()
		spec.ExtraColumns, spec.ExtraRows, spec.SplitPieces = a.extraCols, a.extraRows, a.splitPiecesCb.Value
	} else {
		spec.Rules = config.ModernRules()
		spec.ExtraColumns, spec.ExtraRows, spec.SplitPieces = config.DefaultExtraColumns, config.DefaultExtraRows, false
	}
	// An open game's agent cap: per team in a teams game, per game elsewhere, 0
	// for no agents. An invite-only game decides per invitation.
	if !spec.InviteOnly && a.allowAgentsCb.Value {
		spec.MaxAgents = max(1, editorInt(&a.maxAgentsEd, 1))
		spec.AgentsPauseAlone = a.pauseAgentsCb.Value
	}
	return spec.Normalized()
}

// finishCreateWizard launches the game, through the invitee picker if it is
// invite-only.
func (a *App) finishCreateWizard() {
	spec := a.wizardSpec()
	a.createWizStep = 0
	if spec.InviteOnly {
		go a.openInvitePicker(spec)
		return
	}
	go a.createGame(spec)
}

// setCustomRules loads the custom-rules widgets from r.
func (a *App) setCustomRules(r config.GameRules) {
	a.nextCountEd.SetText(strconv.Itoa(r.NextCount))
	a.ghostCb.Value = r.Ghost
	a.holdCb.Value = r.Hold
	a.bagEnum.Value = bagRadio(r.Bag)
	a.headroomCb.Value = r.ShowHeadroom
	a.holesEd.SetText(strconv.Itoa(r.GarbageHoles))
	a.randomHolesCb.Value = r.RandomGarbageHoles
	a.attackTableCb.Value = r.GuidelineGarbage
}

// bagRadio is wizardBag's inverse.
func bagRadio(bag config.Bag) string {
	switch bag.Normalized() {
	case config.BagDouble:
		return "double"
	case config.BagNone:
		return "none"
	default:
		return "single"
	}
}

// customRules reads the custom-rules widgets. A blank or junk number gets the
// preset's; GameRules.Normalized clamps the ranges.
func (a *App) customRules() config.GameRules {
	preset := config.ModernRules()
	return config.GameRules{
		NextCount:          editorInt(&a.nextCountEd, preset.NextCount),
		Ghost:              a.ghostCb.Value,
		Hold:               a.holdCb.Value,
		Bag:                a.wizardBag(),
		ShowHeadroom:       a.headroomCb.Value,
		GarbageHoles:       editorInt(&a.holesEd, preset.GarbageHoles),
		RandomGarbageHoles: a.randomHolesCb.Value,
		GuidelineGarbage:   a.attackTableCb.Value,
	}
}

func (a *App) wizardBag() config.Bag {
	switch a.bagEnum.Value {
	case "double":
		return config.BagDouble
	case "none":
		return config.BagNone
	default:
		return config.BagSingle
	}
}

// bagHint says what the bag means for repeats and droughts.
func bagHint(bag config.Bag) string {
	switch bag {
	case config.BagDouble:
		return "Two of each type in every fourteen pieces, shuffled together: fair over a longer stretch, so two of a kind can come back to back and a drought can last up to twenty-four pieces."
	case config.BagNone:
		return "Pure chance, the old-school way: every piece is drawn on its own, any type as likely as any other — three S's in a row and a forty-piece I drought are both fair game."
	default:
		return "The 7-bag randomizer: every seven pieces are the seven types shuffled, so every type turns up in every seven and a drought never lasts more than twelve."
	}
}

func (a *App) createWizardOverlay(gtx C) D {
	step := a.createWizStep
	if step == 0 {
		return D{}
	}
	stepTitle, body := "PLAYERS", a.wizardPlayersStep
	switch step {
	case wizStepType:
		stepTitle, body = "GAME TYPE", a.wizardTypeStep
	case wizStepRules:
		stepTitle, body = "GAME RULES", a.wizardRulesStep
	}
	nextLabel := "Next"
	if step == wizStepPlayers {
		nextLabel = "Create game"
		if a.createJoinEnum.Value == "invite" {
			nextLabel = "Choose players…"
		}
	}

	// The body scrolls when it is taller than the window leaves after the
	// modal's header, footer and chrome.
	bodyMaxY := max(gtx.Constraints.Max.Y-gtx.Dp(200), gtx.Dp(120))
	box := func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(13), "CREATE A NEW GAME", colFg).Layout),
			layout.Rigid(spacer(6)),
			layout.Rigid(a.pixel(unit.Sp(9), fmt.Sprintf("STEP %d OF %d — %s", step, wizStepCount, stepTitle), colAccent).Layout),
			layout.Rigid(spacer(14)),
			layout.Rigid(func(gtx C) D {
				gtx.Constraints.Min.Y = 0
				gtx.Constraints.Max.Y = min(gtx.Constraints.Max.Y, bodyMaxY)
				return material.List(a.th, &a.wizList).Layout(gtx, 1, func(gtx C, _ int) D { return body(gtx) })
			}),
			layout.Rigid(spacer(18)),
			layout.Rigid(func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return a.dangerButton(gtx, &a.wizCancelBtn, "Cancel") }),
					layout.Flexed(1, func(gtx C) D { return D{Size: gtx.Constraints.Min} }),
					layout.Rigid(func(gtx C) D {
						if step == wizStepType {
							return D{}
						}
						return layout.Inset{Right: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
							return a.secondaryButton(gtx, &a.wizBackBtn, "Back")
						})
					}),
					layout.Rigid(func(gtx C) D { return a.primaryButton(gtx, &a.wizNextBtn, nextLabel) }),
				)
			}),
		)
	}
	return layout.Center.Layout(gtx, func(gtx C) D {
		gtx.Constraints.Max.X = modalW(gtx, 480)
		return a.tutMark(gtx, tutWizard, func(gtx C) D { return framedBox(gtx, 20, colAccent, box) })
	})
}

func (a *App) wizardRadio(enum *widget.Enum, value, label string) layout.Widget {
	return func(gtx C) D {
		return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3)}.Layout(gtx, a.radio(enum, value, label))
	}
}

func (a *App) wizardSubRadio(enum *widget.Enum, value, label string) layout.Widget {
	return func(gtx C) D {
		return layout.Inset{Left: unit.Dp(24)}.Layout(gtx, a.wizardRadio(enum, value, label))
	}
}

// wizardCheckBox is a checkbox over a line on what it does.
func (a *App) wizardCheckBox(cb *widget.Bool, label, hint string) layout.Widget {
	return func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.checkBox(cb, label)),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.body(hint, colMuted)),
		)
	}
}

// wizardSlider is a labelled slider over a line on what it means. It snaps to
// whole numbers, mirrored into v.
func (a *App) wizardSlider(label string, f *widget.Float, rng knobRange, v *int, hint string) layout.Widget {
	return func(gtx C) D {
		if f.Update(gtx) {
			*v = rng.value(f.Value)
			f.Value = rng.pos(*v) // rest on the detent
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(a.body(label, colMuted)),
					layout.Rigid(hSpacer(8)),
					layout.Flexed(1, func(gtx C) D {
						gtx.Constraints.Max.Y = gtx.Dp(20) // a row, not a touch target
						s := material.Slider(a.th, f)
						s.Color = colAccent
						return s.Layout(gtx)
					}),
					layout.Rigid(hSpacer(8)),
					layout.Rigid(a.body(strconv.Itoa(*v), colFg)),
				)
			}),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.body(hint, colMuted)),
		)
	}
}

// wizardNumber is a labelled short editor. note, if any, goes after it.
func (a *App) wizardNumber(label string, ed *widget.Editor, hint string, note layout.Widget) layout.Widget {
	return func(gtx C) D {
		kids := []layout.FlexChild{
			layout.Rigid(a.body(label, colMuted)),
			layout.Rigid(hSpacer(6)),
			layout.Rigid(a.fixedEditor(48, ed, hint)),
		}
		if note != nil {
			kids = append(kids, layout.Rigid(hSpacer(10)), layout.Rigid(note))
		}
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx, kids...)
	}
}

// wizardTypeStep is step 1: the name, then one shared playfield or several.
func (a *App) wizardTypeStep(gtx C) D {
	multiple := a.wizardMultiple()
	spec := a.wizardSpec()
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.wizardNameField),
		layout.Rigid(spacer(14)),
		layout.Rigid(a.wizardRadio(&a.boardsEnum, "single", "Single playfield — everyone plays one shared board")),
		layout.Rigid(func(gtx C) D {
			if multiple {
				return D{}
			}
			return layout.Inset{Left: unit.Dp(24)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(spacer(4)),
					layout.Rigid(a.wizardNumber("Players:", &a.countEd, "1", func(gtx C) D {
						if spec.PlayerCount != 1 {
							return D{}
						}
						return a.body("(solo — you play for the high score)", colMuted)(gtx)
					})),
					layout.Rigid(func(gtx C) D {
						if spec.PlayerCount < 2 {
							return D{}
						}
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(spacer(4)),
							layout.Rigid(a.wizardRadio(&a.singleKindEnum, "coop", "Co-op — all players score together")),
							layout.Rigid(a.wizardRadio(&a.singleKindEnum, "competitive", "Competitive — each player scored individually, the top score wins")),
						)
					}),
				)
			})
		}),
		layout.Rigid(spacer(6)),
		layout.Rigid(a.wizardRadio(&a.boardsEnum, "multiple", "Multiple playfields — a team on each, every team scores together")),
		layout.Rigid(func(gtx C) D {
			if !multiple {
				return D{}
			}
			n := a.wizardPlayfieldCount()
			names := make([]string, n)
			for t := range names {
				names[t] = config.TeamLetter(t)
			}
			hint := fmt.Sprintf("Team %s — each on a board of its own, each attacking the others in turn. The last playfield standing wins.", strings.Join(names, " vs Team "))
			return layout.Inset{Left: unit.Dp(24)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(spacer(6)),
					layout.Rigid(a.wizardSlider(fmt.Sprintf("Playfields (%d–%d):", config.MinTeamCount, config.MaxTeamCount), &a.playfieldsFloat, playfieldsRange, &a.playfieldCount, hint)),
					layout.Rigid(spacer(10)),
					layout.Rigid(a.wizardNumber("Players per playfield:", &a.countEd, "1", func(gtx C) D {
						note := fmt.Sprintf("(%d seats: %d playfields × %d)", spec.PlayerCount, spec.Playfields(), spec.SeatsPerPlayfield())
						if spec.Mode == config.ModeCompetitive {
							note = "(a board each — the last player standing wins)"
						}
						return a.body(note, colMuted)(gtx)
					})),
				)
			})
		}),
	)
}

// wizardNameField is the name editor over what the name does, or why the game
// cannot have it.
func (a *App) wizardNameField(gtx C) D {
	name := a.wizardName()
	hint, col := "Unnamed: the game is listed and shared by an ID of its own.", colMuted
	if name != "" {
		hint = fmt.Sprintf("The game is called %s: the lobby lists it by that name, and its stream is %s.", name, config.GameStream(name))
	}
	if a.wizNameErr != "" {
		hint, col = a.wizNameErr, colErr
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.labeledEditor("Name:", colMuted, &a.gameNameEd, "optional")),
		layout.Rigid(spacer(4)),
		layout.Rigid(a.body(hint, col)),
	)
}

// wizardRulesStep is step 2: how long the game runs, then the Modern preset or
// each rule by hand.
func (a *App) wizardRulesStep(gtx C) D {
	custom := a.rulesEnum.Value == "custom"
	if a.wizardMultiple() && a.lengthEnum.Value == "survival" {
		// The floor rises on a single playfield only: drop a choice made before
		// going back for more.
		a.lengthEnum.Value = "topout"
	}
	spec := a.wizardSpec()
	lengthHint := "The game runs until a playfield tops out."
	switch {
	case spec.Survival != config.SurvivalNone:
		lengthHint = "Garbage rises from the floor on a clock that quickens with the level; the game ends when the board tops out — the time survived is the result."
	case spec.LineGoal > 0 && spec.Playfields() > 1:
		lengthHint = fmt.Sprintf("The first playfield to clear %d lines wins.", spec.LineGoal)
	case spec.LineGoal > 0 && spec.IndividualScoring():
		lengthHint = fmt.Sprintf("The game ends once the board has cleared %d lines; the top score wins.", spec.LineGoal)
	case spec.LineGoal > 0:
		lengthHint = fmt.Sprintf("The game ends once the crew has cleared %d lines.", spec.LineGoal)
	}
	kids := []layout.FlexChild{
		layout.Rigid(a.body("Game length:", colMuted)),
		layout.Rigid(a.wizardRadio(&a.lengthEnum, "topout", "Until top out")),
		layout.Rigid(hRow(6,
			a.wizardRadio(&a.lengthEnum, "lines", "A number of lines:"),
			a.fixedEditor(56, &a.lineGoalEd, strconv.Itoa(config.DefaultLineGoal)),
		)),
	}
	if !a.wizardMultiple() {
		kids = append(kids, layout.Rigid(a.wizardRadio(&a.lengthEnum, "survival", "Survival — the floor rises until you top out")))
		if spec.Survival != config.SurvivalNone {
			for _, tier := range config.SurvivalTiers() {
				kids = append(kids, layout.Rigid(a.wizardSubRadio(&a.survivalEnum, string(tier), survivalTierLabel(tier))))
			}
		}
	}
	kids = append(kids,
		layout.Rigid(spacer(4)),
		layout.Rigid(a.body(lengthHint, colMuted)),
		layout.Rigid(spacer(12)),
		layout.Rigid(a.wizardRadio(&a.rulesEnum, "modern", "Modern — every rule at its modern setting")),
		layout.Rigid(a.wizardRadio(&a.rulesEnum, "custom", "Custom — set each rule yourself")),
		layout.Rigid(spacer(10)),
		layout.Rigid(func(gtx C) D {
			if custom {
				return a.wizardCustomRules(gtx, spec)
			}
			return a.wizardModernRules(gtx, spec)
		}),
	)
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
}

// survivalTierLabel is a tier's name and pace.
func survivalTierLabel(tier config.Survival) string {
	p := game.SurvivalPaceOf(tier)
	rows := "one row"
	switch {
	case p.MinRows == p.MaxRows && p.MinRows > 1:
		rows = fmt.Sprintf("%d rows", p.MinRows)
	case p.MinRows != p.MaxRows:
		rows = fmt.Sprintf("%d to %d rows", p.MinRows, p.MaxRows)
	}
	return fmt.Sprintf("%s — %s every %s at level 1, every %s by level 15", tier, rows, secondsLabel(p.Start), secondsLabel(p.End))
}

// secondsLabel renders "2.5 s" or "3 s".
func secondsLabel(d time.Duration) string {
	return strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%.1f", d.Seconds()), "0"), ".") + " s"
}

// wizardModernRules lists the preset's rules, read-only.
func (a *App) wizardModernRules(gtx C, spec config.GameSpec) D {
	kids := []layout.FlexChild{
		layout.Rigid(a.body("The modern preset, as close as this game can offer:", colMuted)),
		layout.Rigid(spacer(8)),
	}
	for _, row := range modernSummary(spec) {
		label, value := row[0], row[1]
		kids = append(kids, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: unit.Dp(2), Bottom: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Start}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						gtx.Constraints.Min.X = gtx.Dp(120)
						return a.body(label, colAccent)(gtx)
					}),
					layout.Flexed(1, a.body(value, colFg)),
				)
			})
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
}

// modernSummary lists the preset's (rule, setting) pairs that apply to spec.
func modernSummary(spec config.GameSpec) [][2]string {
	r := config.ModernRules().Normalized(spec.Mode, spec.Survival)
	rows := [][2]string{
		{"Next pieces", fmt.Sprintf("%d — the NEXT well, and how far agents may look ahead", r.NextCount)},
		{"Ghost piece", "on — the landing preview of every player's piece"},
		{"Hold", "on — C or the HOLD button sets the falling piece aside for later, once per piece"},
		{"Piece bag", "the 7-bag — every seven pieces are the seven types, shuffled"},
		{"Hidden rows", "hidden — the board is the twenty-row playfield, nothing above it"},
	}
	if seats := spec.SeatsPerPlayfield(); seats > 1 {
		rows = append(rows,
			[2]string{"Board", fmt.Sprintf("%d columns +%d per player, %d rows — %d×%d for %d players",
				config.StandardWidth, config.DefaultExtraColumns, config.VisibleRows,
				config.SharedBoardWidth(seats, config.DefaultExtraColumns), config.VisibleRows, seats)},
			[2]string{"Pieces", fmt.Sprintf("the full bag for each of the %d players of a playfield — not dealt out between them", seats)},
		)
	}
	if spec.Playfields() > 1 {
		rows = append(rows,
			[2]string{"Garbage", fmt.Sprintf("%d hole per row, the rows of one attack lined up into a well", r.GarbageHoles)},
			[2]string{"Attacks", "the modern attack table — a single sends nothing, a double 1 row, a triple 2, a quad 4"},
		)
	} else if spec.Survival != config.SurvivalNone {
		rows = append(rows,
			[2]string{"Garbage", fmt.Sprintf("%d hole per row the floor raises, the holes lined up into a well that moves every %d rows", r.GarbageHoles, game.SurvivalWellSpan)},
		)
	}
	return rows
}

// wizardCustomRules is one control per rule that applies to spec.
func (a *App) wizardCustomRules(gtx C, spec config.GameSpec) D {
	seats := spec.SeatsPerPlayfield()
	garbage := spec.Playfields() > 1
	survival := spec.Survival != config.SurvivalNone
	kids := []layout.FlexChild{}
	if seats > 1 {
		colsHint := fmt.Sprintf("The shared board is %d columns for the first player and %d more for every player after — %d columns for %d players.",
			config.StandardWidth, a.extraCols, config.SharedBoardWidth(seats, a.extraCols), seats)
		rowsHint := fmt.Sprintf("The playfield is %d rows for the first player and %d more for every player after — %d rows for %d players.",
			config.VisibleRows, a.extraRows, config.VisibleRows+(seats-1)*a.extraRows, seats)
		splitHint := fmt.Sprintf("The seven piece types are dealt out between the %d players of a playfield — every type to somebody, at least one type each — and each of them only ever plays their own. Every playfield is dealt the same hands.", seats)
		if !a.splitPiecesCb.Value {
			splitHint = "Off: every player plays the same full bag, as always."
		}
		kids = append(kids,
			layout.Rigid(a.wizardSlider(fmt.Sprintf("Extra columns per player (%d–%d):", config.MinExtraColumns, config.MaxExtraColumns), &a.extraColsFloat, extraColsRange, &a.extraCols, colsHint)),
			layout.Rigid(spacer(10)),
			layout.Rigid(a.wizardSlider(fmt.Sprintf("Extra rows per player (%d–%d):", config.MinExtraRows, config.MaxExtraRows), &a.extraRowsFloat, extraRowsRange, &a.extraRows, rowsHint)),
			layout.Rigid(spacer(10)),
			layout.Rigid(a.wizardCheckBox(&a.splitPiecesCb, "Distribute the pieces between the players of a playfield", splitHint)),
			layout.Rigid(spacer(10)),
		)
	}
	kids = append(kids,
		layout.Rigid(a.wizardNumber(fmt.Sprintf("Next pieces (0–%d):", config.MaxNextCount), &a.nextCountEd, strconv.Itoa(config.ModernRules().NextCount), nil)),
		layout.Rigid(spacer(4)),
		layout.Rigid(a.body("The NEXT well every player sees — and exactly how far agents may look ahead. 0 hides it: nobody sees what's coming.", colMuted)),
		layout.Rigid(spacer(10)),
		layout.Rigid(a.wizardCheckBox(&a.holdCb, "Hold piece", "The hold queue: C or the HOLD button sets the falling piece aside and plays the next one, or swaps it back in later — once per piece.")),
		layout.Rigid(spacer(10)),
		layout.Rigid(a.wizardCheckBox(&a.ghostCb, "Show ghost piece", "Previews where each player's piece would hard-drop. Off, everyone eyeballs their drops.")),
	)
	if garbage {
		kids = append(kids,
			layout.Rigid(spacer(10)),
			layout.Rigid(a.wizardCheckBox(&a.attackTableCb, "Modern attack table", "Off: every cleared line sends one garbage row. On: the modern table — a single sends nothing, a double 1 row, a triple 2, a quad 4.")),
			layout.Rigid(spacer(10)),
			layout.Rigid(a.wizardNumber(fmt.Sprintf("Garbage holes (0–%d):", config.MaxGarbageHoles), &a.holesEd, strconv.Itoa(config.ModernRules().GarbageHoles), nil)),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.body("Empty cells in every garbage row an attack sends. 0 raises solid rows that never clear; a holed row clears like any line once its holes are filled.", colMuted)),
			layout.Rigid(spacer(10)),
			layout.Rigid(a.wizardCheckBox(&a.randomHolesCb, "Random hole positions", "Off: the rows of one attack share their hole columns, lining up into a well. On: every row draws its own — harder to dig out.")),
		)
	} else if survival {
		kids = append(kids,
			layout.Rigid(spacer(10)),
			layout.Rigid(a.wizardNumber(fmt.Sprintf("Garbage holes (%d–%d):", config.MinSurvivalHoles, config.MaxGarbageHoles), &a.holesEd, strconv.Itoa(config.ModernRules().GarbageHoles), nil)),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.body("Empty cells in every row the floor raises — at least one, so every row can be cleared. A raised row clears like any line once its holes are filled, and counts toward the level.", colMuted)),
			layout.Rigid(spacer(10)),
			layout.Rigid(a.wizardCheckBox(&a.randomHolesCb, "Random hole positions", fmt.Sprintf("Off: the holes line up into a well that moves every %d rows. On: every row draws its own — harder to dig out.", game.SurvivalWellSpan))),
		)
	}
	kids = append(kids,
		layout.Rigid(spacer(10)),
		layout.Rigid(a.body("Piece bag:", colMuted)),
		layout.Rigid(a.wizardRadio(&a.bagEnum, "single", "7-bag — every seven pieces are the seven types, shuffled")),
		layout.Rigid(a.wizardRadio(&a.bagEnum, "double", "Double bag — every fourteen pieces are two of each type, shuffled together")),
		layout.Rigid(a.wizardRadio(&a.bagEnum, "none", "No bag — every piece is a fresh random draw")),
		layout.Rigid(spacer(4)),
		layout.Rigid(a.body(bagHint(a.wizardBag()), colMuted)),
		layout.Rigid(spacer(10)),
		layout.Rigid(a.wizardCheckBox(&a.headroomCb, "Show hidden rows", fmt.Sprintf("The %d rows above the playfield, where every piece appears, drawn behind smoked glass on every board: see a piece the moment it spawns and a stack about to top out. Off, the board is the playfield alone.", config.HeadroomRows))),
	)
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
}

// wizardPlayersStep is step 3: the team names, then invite-only or open with an
// agent policy.
func (a *App) wizardPlayersStep(gtx C) D {
	open := a.createJoinEnum.Value == "open"
	hint := "Next you'll pick the players to invite; the game starts once every seat is filled and ready."
	if open {
		hint = "Anyone in the lobby can take a free seat, and players can enter and leave the game at any time — before it starts and while it runs. The game starts as soon as every playfield has a player who is ready."
	}
	spec := a.wizardSpec()
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			if spec.Mode != config.ModeTeams {
				return D{}
			}
			return a.wizardTeamNameEditors(gtx, spec)
		}),
		layout.Rigid(a.wizardRadio(&a.createJoinEnum, "invite", "Invite only — you choose who gets invited")),
		layout.Rigid(a.wizardRadio(&a.createJoinEnum, "open", "Open game — players can enter and leave at any time")),
		layout.Rigid(spacer(8)),
		layout.Rigid(a.body(hint, colMuted)),
		layout.Rigid(func(gtx C) D {
			if !open {
				return D{}
			}
			agentsHint := "Agents will not take seats in this game."
			maxLabel := "Max agents:"
			if a.allowAgentsCb.Value {
				agentsHint = "Idle agent players may take seats — up to the number below (capped at the game's seat count)."
				if spec.Mode == config.ModeTeams {
					agentsHint = "Idle agent players may take seats — up to the number below on each team (capped at the players per team)."
					maxLabel = "Max agents per team:"
				}
			}
			pauseHint := "An agent left as the only player in the game plays on by itself."
			if a.pauseAgentsCb.Value {
				pauseHint = "An agent left as the only player in the game stops playing until someone joins it."
			}
			return layout.Inset{Left: unit.Dp(24)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(spacer(12)),
					layout.Rigid(a.wizardCheckBox(&a.allowAgentsCb, "Allow agents to join", agentsHint)),
					layout.Rigid(func(gtx C) D {
						if !a.allowAgentsCb.Value {
							return D{}
						}
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(spacer(8)),
							layout.Rigid(a.wizardNumber(maxLabel, &a.maxAgentsEd, "1", nil)),
							layout.Rigid(spacer(8)),
							layout.Rigid(a.wizardCheckBox(&a.pauseAgentsCb, "Agents pause when alone", pauseHint)),
						)
					}),
				)
			})
		}),
	)
}

func (a *App) wizardTeamNameEditors(gtx C, spec config.GameSpec) D {
	n := spec.TeamCount
	kids := []layout.FlexChild{
		layout.Rigid(a.body("Team names:", colMuted)),
		layout.Rigid(spacer(4)),
	}
	defaults := config.DefaultTeamNames(n)
	for t := range min(n, len(a.teamNameEds)) {
		label := func(gtx C) D {
			gtx.Constraints.Min.X = gtx.Dp(90)
			return a.body(fmt.Sprintf("Playfield %d:", t+1), colMuted)(gtx)
		}
		kids = append(kids, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: unit.Dp(2), Bottom: unit.Dp(2)}.Layout(gtx,
				hRow(6, label, a.fixedEditor(160, &a.teamNameEds[t], defaults[t])))
		}))
	}
	kids = append(kids,
		layout.Rigid(spacer(4)),
		layout.Rigid(a.body(fmt.Sprintf("Each playfield's team, named after a piece colour unless you rename it (%d letters at most).", config.MaxTeamNameLen), colMuted)),
		layout.Rigid(spacer(12)),
	)
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
}
