// Package nativeui is Jetris's Gio front end. It draws the lobby and the
// engine straight into an OS window (or the browser page's canvas), reading
// their Updates channels directly.
package nativeui

import (
	"context"
	"image/color"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"gioui.org/app"
	"gioui.org/gesture"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/gamepad"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
	"jetris/internal/prefs"
	"jetris/internal/qr"
	"jetris/internal/voice"
	"jetris/internal/webdist"
)

type (
	C      = layout.Context
	D      = layout.Dimensions
	colorN = color.NRGBA
)

type screenKind int

const (
	screenLogin screenKind = iota
	screenLobby
	screenGame
	screenArchive // a finished game's last playfields, from the history list
	screenReplay  // an archived game replayed from its replay stream
)

const flashDur = 600 * time.Millisecond

const (
	countdownAnimDur = 450 * time.Millisecond // each countdown number's pop-in
	countdownStalled = 3 * time.Second        // without a new number, nobody runs it any more
	countdownBaseSp  = 96.0                   // its settled size, in the pixel face
)

// The chrome's colors (the boards' are internal/render's).
var (
	colBg           = color.NRGBA{R: 0x0d, G: 0x0d, B: 0x16, A: 0xff}
	colPanel        = color.NRGBA{R: 0x16, G: 0x16, B: 0x24, A: 0xff}
	colBorder       = color.NRGBA{R: 0x2c, G: 0x2c, B: 0x44, A: 0xff} // panel frames
	colShadow       = color.NRGBA{A: 0x8c}                            // hard offset shadow under buttons/dialogs
	colFg           = color.NRGBA{R: 0xe6, G: 0xe6, B: 0xe6, A: 0xff}
	colMuted        = color.NRGBA{R: 0x8a, G: 0x8a, B: 0x9e, A: 0xff}
	colAccent       = color.NRGBA{R: 0x27, G: 0xaa, B: 0xe1, A: 0xff} // NATS brand blue
	colNATSGreen    = color.NRGBA{R: 0x8d, G: 0xc6, B: 0x3f, A: 0xff} // NATS brand green
	colErr          = color.NRGBA{R: 0xff, G: 0x55, B: 0x55, A: 0xff}
	colGold         = color.NRGBA{R: 0xff, G: 0xcc, B: 0x00, A: 0xff} // countdown numbers
	colGo           = color.NRGBA{R: 0x00, G: 0xff, B: 0x88, A: 0xff} // countdown "GO!"
	colWarn         = color.NRGBA{R: 0xff, G: 0xdd, B: 0x00, A: 0xff} // RTT warning start (at 75 ms)
	colOrange       = color.NRGBA{R: 0xff, G: 0x8c, B: 0x00, A: 0xff} // RTT warning end (at 150 ms)
	colLobby        = color.NRGBA{R: 0x7f, G: 0xb2, B: 0xff, A: 0xff} // lobby messages in a game's chat
	colStrobe       = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff} // line-clear row strobe
	colFocus        = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff} // keyboard-focus outline: the board's frame or the chat's ring
	colIntent       = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff} // outline of the piece being steered (the pre-rendered move)
	colAckedOutline = color.NRGBA{R: 0x8a, G: 0x8a, B: 0x9e, A: 0xff} // outline where the acks have the piece (Optimistic async)
)

// gameRowBtns are one game listing's buttons.
type gameRowBtns struct {
	join     widget.Clickable
	joinTeam [config.MaxTeamCount]widget.Clickable // teams mode: one join button per team
	spectate widget.Clickable
	share    widget.Clickable // open games: the share link's QR code
	reinvite widget.Clickable // invite-only creator: re-open the invitee picker
	del      widget.Clickable // abandoned games: opens the confirmation
	delYes   widget.Clickable
	delNo    widget.Clickable
}

// App holds all UI state. Fields marked (mu) are shared between the UI
// goroutine and the pumps, NATS callbacks and lifecycle goroutines, and are
// guarded by mu; the others, every widget included, are the UI goroutine's
// alone.
type App struct {
	mu  sync.Mutex
	win *app.Window
	th  *material.Theme
	ctx context.Context // the app's lifetime, set by Run
	js  jetstream.JetStream
	kv  jetstream.KeyValue
	nc  *nats.Conn // js, kv and nc: nil until the player connects (mu)

	// Set at construction, immutable after.
	needConn     bool // the login screen has the connection picker
	connContexts []string
	connSelected string            // the nats CLI's current context
	connCtxURLs  map[string]string // each context's URL, for display ("" when unknown)
	connCfg      config.Config     // the CLI flags: --user and --password go with URL connects
	// The preference writers: prefs.Save*, stubbed by the tests.
	favSave      func([]prefs.Favorite) error
	handlingSave func(prefs.Handling) error
	keymapSave   func(prefs.Keymap) error
	panelsSave   func(prefs.Panels) error
	voiceSave    func(prefs.Voice) error
	autoLogin    bool // a name came with the connection: the login screen submits itself, once

	// Server probes (mu), by connEntry.key, or probeKeyLAN for the embedded one.
	connProbes    map[string]probeResult // the last results
	connProbing   map[string]bool        // under way
	connRound     map[string]bool        // the refresh round's still out
	connRoundDone bool                   // its last result is in: applyRefreshRound may sort and select
	connRefreshed bool                   // the page has refreshed since it opened

	// The LAN party's servers (mu), up from the first embedded login until the
	// window closes. lanMu serializes starting and stopping them.
	lanMu         sync.Mutex
	embSrv        natspkg.EmbeddedServer
	embAddr       string // "<lan-ip>:<port>", for desktop builds and agents
	embWSAddr     string // "<lan-ip>:<wsport>", for the browser build
	webSrv        *webdist.Server
	embHTTPAddr   string // "<lan-ip>:<httpport>", what the phones open
	embHTTPScheme string // "https", or "http" with no place to keep the certificate
	embName       string // the party's name, the join link's label
	usingEmbedded bool   // the current connection is to embSrv

	// The server's name and URL for the screens (connectionParts), apart
	// because the URL gives way first where room is short. (mu)
	connName, connURL string
	// The NATS link (link.go): when it dropped, zero while it is up. (mu)
	linkDownAt time.Time
	linkErr    string

	screen screenKind // (mu)

	// The lobby joined and the game screen's game. (mu)
	lobby       *lobby.Lobby
	lobbyCancel context.CancelFunc
	eng         *engine.Engine
	engCancel   context.CancelFunc
	gamePlayers []lobby.PlayerSummary

	// The login under way, and the newer release found. (mu)
	loggingIn      bool
	loginErr       string
	loginCollision bool
	updateTag      string // "" for none (NotifyUpdate)
	updateURL      string

	// What the game screen shows, written by pumpEngine. (mu)
	score int
	level int
	award awardBanner // the last scored clear (award.go)

	teamScores   []int // by team index
	teamLevels   []int
	rtt          time.Duration // the latest publish to echo round trip
	gameStatus   string
	countdown    int       // -1 none, 0 GO!, else the seconds left
	countdownAt  time.Time // when that number arrived
	gameOver     bool
	won          bool
	myReady      bool
	readyPlayers []lobby.PlayerSummary
	readyNote    string // what the table still waits for (GameListing.ReadyBlocker)

	// Board effects (mu), cells as {row, col}.
	flash   map[[2]int]time.Time // own board: rejected writes with no target (a spawn, lock or gravity step)
	casWant map[[2]int]time.Time // own board: where a rejected step wanted the piece
	// The recoil that goes with casWant (trackRecoil): when, and from where
	// relative to the piece, in cells.
	casKickAt   time.Time
	casKickFrom [2]float64
	// The spectators' flashes, by board: the player's index (competitive) or
	// team (teams).
	specFlash map[int]map[[2]int]time.Time
	fireworks *fireworksShow // nil until something to celebrate
	// A spectator's winner show (resolveOutcome): when the game was seen
	// decided, and its rank in its history bucket, provisional until the
	// archive record lands.
	decidedAt     time.Time
	liveRank      int // 0 = not yet ranked
	liveOf        int
	liveRankFinal bool
	// Rows blinking on the own board: cleared (white) or garbage just landed
	// (the attacker's color).
	rowStrobes map[int]rowStrobe
	// The garbage row count last seen on the own board: growth strobes and
	// shakes. garbageSeen keeps a rejoin from strobing the whole stack.
	garbageRows int
	garbageSeen bool
	shakeStart  time.Time
	// The same for a spectator's boards, keyed like specFlash.
	specRowStrobes  map[int]map[int]rowStrobe
	specGarbageRows map[int]int

	chatLog []lobby.ChatMessage // written by pumpLobby (mu)

	// The NATS-messages panel (mu, natslog.go).
	msgShow      bool           // mirrors showMsgs, and gates collection
	msgLog       []streamMsg    // the tail of the game stream's messages
	msgGroupOf   map[string]int // each atomic batch's ordinal, which picks its tint
	msgGroupSeen []string       // its keys in order, to bound it
	msgGroupSeq  int

	// The login screen.
	loginEd      widget.Editor
	loginBtn     widget.Clickable
	collisionYes widget.Clickable
	collisionNo  widget.Clickable
	// Its connection page: a server browser of sections (favorites, contexts,
	// command line) and a LAN party tab.
	connTab        string
	connTabBtns    [2]widget.Clickable
	connSel        string                       // the selected row's key, "url:<url>" or "ctx:<name>"
	favorites      []prefs.Favorite             // the FAVORITES rows
	connSecClosed  map[string]bool              // sections collapsed, by title
	connSecBtns    map[string]*widget.Clickable // by section title
	connRowBtns    map[string]*widget.Clickable // by entry key
	connDelBtns    map[string]*widget.Clickable // the favorites' ✕, by entry key
	connBrowserLst widget.List
	connAddOpen    bool // the add-favorite form is up
	connAddScroll  bool // scroll to it on the next frame
	connAddRowBtn  widget.Clickable
	connAddLabelEd widget.Editor
	connAddURLEd   widget.Editor
	connAddBtn     widget.Clickable
	connAddCancel  widget.Clickable
	connNameEd     widget.Editor // the LAN party's name; empty = the default
	connHostEd     widget.Editor // its IP; empty = lanIP
	connPortEd     widget.Editor
	connWSPortEd   widget.Editor
	connHTTPPortEd widget.Editor
	lanIP          string           // this machine's detected LAN address
	connRefreshAll widget.Clickable // "↻ Refresh all servers"
	connCheckBtn   widget.Clickable // LAN party: Check embedded server
	// The favorites' cleanup (shown while one is prefs.Outdated) and reset
	// rows, and the reset's confirmation.
	connCleanupBtn  widget.Clickable
	connResetRowBtn widget.Clickable
	connResetOpen   bool
	connResetYes    widget.Clickable
	connResetNo     widget.Clickable
	scrimTag        int // the modals' scrim (modalOver): its address is the pointer tag

	// The LAN party's join link as a QR code (lanqr.go).
	qrShowBtn widget.Clickable
	qrOKBtn   widget.Clickable
	qrOpen    bool
	qrLink    string
	qrCode    *qr.Code // qrLink's

	// The key bindings and their dialog (keymap.go).
	keys         keyBinds
	keysLineBtns [keyLineCount]widget.Clickable
	keysSlotBtns [keySlotButtonCount]widget.Clickable
	keysDoneBtn  widget.Clickable
	keysResetBtn widget.Clickable
	keysLine     int    // the legend line being edited, -1 for none
	keysSlot     int    // the slot waiting for a key, -1 for none
	keysErr      string // why the last press was refused
	keysTag      int    // its address is the dialog's key target

	// Sharing and pinning (share.go): the replay screen's buttons, the
	// game-over box's, and the modal with the link.
	replayPinBtn     widget.Clickable
	replayShareBtn   widget.Clickable
	replayMsgsBtn    widget.Clickable // the replay's NATS MSGS switch
	replayMsgsShown  bool             // the transactions panel is up (natstxn.go)
	gameOverPinBtn   widget.Clickable
	gameOverShareBtn widget.Clickable
	gameOverNote     string // why a pin was refused (mu)
	shareOKBtn       widget.Clickable
	shareCopyBtn     widget.Clickable
	shareOpen        bool
	shareScreen      screenKind // the screen it was opened over: it closes with it
	shareTitle       string
	shareNote        string
	shareLink        string
	shareWhy         string // why there is no link
	shareCode        *qr.Code
	shareCopiedAt    time.Time // the button reads COPIED for shareCopiedFor
	shareCopyOK      bool      // the last copy reached the clipboard
	// What a share link asked for on landing in the lobby, each taken once:
	// a replay to open, a game to join. (mu)
	linkedReplay string
	linkedJoin   string

	connPicked bool  // a row was clicked since the refresh began: keep that selection
	favOrder   []int // the favorites' display order, fastest first; nil = the list's own

	// The create-game wizard: the shape, the rules, who may join, the agents.
	createBtn      widget.Clickable
	createWizStep  int         // 0 while closed
	createJoinEnum widget.Enum // "open" or "invite"
	boardsEnum     widget.Enum // "single" (one playfield) or "multiple" (teams)
	singleKindEnum widget.Enum // single playfield: "coop" or "competitive" (scored per seat)
	lengthEnum     widget.Enum // "topout", "lines" (lineGoalEd) or "survival" (survivalEnum, single playfield only)
	lineGoalEd     widget.Editor
	survivalEnum   widget.Enum // a config.Survival
	wizBackBtn     widget.Clickable
	wizNextBtn     widget.Clickable
	wizCancelBtn   widget.Clickable
	wizList        widget.List
	countEd        widget.Editor // players per playfield
	gameNameEd     widget.Editor // blank = the generated ID
	wizNameErr     string        // why the name cannot be used; blocks the step
	teamNameEds    [config.MaxTeamCount]widget.Editor
	// The sliders' positions and the whole numbers they snap to: the columns
	// and rows each seat past the first adds to a board, and the playfields.
	extraColsFloat  widget.Float
	extraCols       int
	extraRowsFloat  widget.Float
	extraRows       int
	playfieldsFloat widget.Float
	playfieldCount  int
	splitPiecesCb   widget.Bool // deal the seven piece types out between a board's players
	allowAgentsCb   widget.Bool
	maxAgentsEd     widget.Editor // per team in a teams game, else in the whole game
	pauseAgentsCb   widget.Bool   // an agent left alone waits for company
	rulesEnum       widget.Enum   // "modern" (config.ModernRules) or "custom"
	holdCb          widget.Bool
	headroomCb      widget.Bool   // draw the hidden rows above the playfield
	bagEnum         widget.Enum   // a config.Bag: "single", "double" or "none"
	nextCountEd     widget.Editor // 0..config.MaxNextCount
	holesEd         widget.Editor // per garbage row, 0..config.MaxGarbageHoles
	randomHolesCb   widget.Bool   // each garbage row draws its own holes, not each attack
	attackTableCb   widget.Bool   // the modern attack table, not one row per line

	// The lobby.
	quitBtn    widget.Clickable
	chatEd     widget.Editor
	chatBtn    widget.Clickable
	playerList widget.List
	gameList   widget.List
	archiveLst widget.List
	// The history's sort ("score" or "date") and filters (checked = shown).
	histSortEnum     widget.Enum
	histHumansCb     widget.Bool
	histMixedCb      widget.Bool
	histAgentsOnlyCb widget.Bool
	histPinnedCb     widget.Bool // only the pinned replays
	chatList         widget.List
	gameBtns         map[string]*gameRowBtns
	uninviteBtns     map[string]*widget.Clickable // by "<gameID>|<inviteeID>"
	confirmDeleteID  string                       // the game whose row asks to confirm its deletion

	// The game screen's "Are you sure you want to leave?".
	confirmLeave   bool // (mu)
	leaveFreesSeat bool // it is a running open game: leaving frees the seat
	leaveYesBtn    widget.Clickable
	leaveNoBtn     widget.Clickable

	lobbyErr string // the red strip under the lobby banner (mu)

	// The invitee picker, up while invitePickerGameID is set. A selection is
	// applied at once: it sends or retracts the invitation, or takes or frees
	// our own seat.
	invitePickerGameID string
	invitePicker       map[string]*inviteChoice // by player ID
	invitePickerErr    string
	invitePickerMode   config.GameMode // this and the next four: the game's
	invitePickerPC     int             // player count
	invitePickerTS     int             // team size
	invitePickerTC     int             // team count
	invitePickerNames  []string        // team names, nil = the letters
	inviteSelfSel      widget.Bool     // our own row: playing
	inviteSelfTeam     widget.Enum     // the same in teams mode: the team index, or ""
	inviteSelfLastTeam string          // our own seat choice as last applied
	inviteList         widget.List
	inviteMeasure      widget.Bool      // never drawn: measures checkbox widths
	inviteCloseBtn     widget.Clickable // keeps the game and its invites
	inviteCancelBtn    widget.Clickable // deletes them
	// The pop-up of an invitation to us.
	inviteAcceptBtn  widget.Clickable
	inviteDeclineBtn widget.Clickable

	// The How to play tour (tutorial.go).
	tutBtn widget.Clickable
	tut    tutorial

	readyBtn widget.Clickable
	backBtn  widget.Clickable
	showMsgs widget.Bool // "Show NATS messages"
	labEnum  widget.Enum // labSync or labAsync (lab.go)
	ghostCb  widget.Bool // the wizard's "Show ghost piece": a rule of the game, not a view option
	msgList  widget.List
	// The NATS panel's divider.
	msgDrag    gesture.Drag
	msgPanelDp float32 // the height chosen, 0 = the default
	msgGrabY   float32 // the press's offset inside the divider
	// Their addresses are tags: the board's keys (and the whole game screen's
	// pointer area), the chat panel's and the playfield's pointer areas.
	boardTag int
	chatTag  int
	fieldTag int
	// Whether the keys drove the piece last frame, and for which engine: the
	// board takes the focus when they start to.
	playingSeen    bool
	playingSeenEng *engine.Engine

	// The on-screen pad (controls.go). holdBoxBtn is the HOLD box, tapped.
	padUp, padLeft, padDown, padRight, padCCW, pad180, padCW, padDrop, padHold widget.Clickable
	holdBoxBtn                                                                 widget.Clickable
	touchUI                                                                    bool // a touch screen: thumb-size pad. From the page, or the first touch
	// The form factor (formfactor.go).
	deviceHint   deviceKind // the browser's word on the device, if deviceHinted
	deviceHinted bool
	form         screenForm // this frame's
	// The game screen's panel switches (panels.go) and their buttons.
	hudShown, padShown, oppShown, chatShown     bool
	barHudBtn, barPadBtn, barChatBtn, barOppBtn widget.Clickable
	// The voice chat (voice.go).
	voice          *voice.Session // the screen's session (mu)
	voiceRoom      string         // its room: a game ID, config.LobbyVoiceRoom, or "" (mu)
	voiceStarting  bool           // a lobby session is on its way (mu)
	micOn          bool           // the mic button's standing answer, for the sessions to come (mu)
	voiceDevice    func() voice.Device
	voicePrefs     prefs.Voice // what a new session starts from (mu)
	barMicBtn      widget.Clickable
	voiceGateDb    int
	voiceGateFloat widget.Float
	voiceDirty     bool // the gate moved and is not saved yet
	voiceListenCb  widget.Bool
	voiceListenWas bool
	voiceChanEnum  widget.Enum
	hudTag         int            // its address is the pointer tag of a menu column drawn over the board
	chatSeen       int            // messages the chat last showed: the bar's unread dot
	screenEng      *engine.Engine // whose game the screen state above is
	// The lobby screen's panel switches, its own, and their buttons.
	lobbyMenuShown, lobbyPlayersShown, lobbyChatShown    bool
	barLobbyMenuBtn, barLobbyPlayersBtn, barLobbyChatBtn widget.Clickable
	lobbyMenuTag                                         int // its address is the pointer tag of a menu column drawn over the panel
	lobbyChatSeen                                        int // messages the lobby chat last showed
	lobbyTab                                             string
	lobbyTabBtns                                         [3]widget.Clickable // games, history, server log
	logLst                                               widget.List
	playerStripLst                                       widget.List // the players as a strip under the panel
	// The page's touch diagnostic (view_js.go, ?touchdebug=1).
	touchDebug           bool
	touchPresses, frames int
	casFlashes           atomic.Int64 // our moves the server rejected
	gest                 boardGesture // the playfield's touch gestures (gesture.go)
	oppCell              int          // the opponents' cell last frame, for the tests
	specCell             int          // the same of a spectator's boards
	// The keyboard's and pad's auto-repeat (autoshift.go), one machine per
	// axis, and the HANDLING knobs that drive it, in ms (sdf: times gravity).
	shift, soft                         autoShift
	dasMs, arrMs, sdf                   int
	dasFloat, arrFloat, sdfFloat        widget.Float
	handlingDirty                       bool // a knob moved and is not saved yet
	padLeftWas, padRightWas, padDownWas bool // the pad arms' Pressed() last frame
	dropHeld                            bool // the space bar is down: one drop per press
	// Shift holds the piece on its RELEASE, and only if no Tab came between:
	// a shifted Tab is the board/chat switch.
	holdArmed      bool
	dropGuard      dropGuard // the accidental-drop guard (dropguard.go)
	dropGuardMs    int       // its window, 0 = off
	dropGuardFloat widget.Float
	// The game controller (gamepad.go).
	gamepad     gamepad.Source // set once by Run; mu is for teardown
	gamepadOpen func() gamepad.Source
	gamepadHeld map[prefs.KeyAction]int // how many of its buttons hold each move (D-pad and stick)
	gamepadSeen bool                    // one is or was there: the legend shows its section
	// Gesture moves made in the gap between a lock and the next spawn, sent
	// when the piece appears; the rest measures that gap for the diagnostic.
	heldMoves                 []engine.MoveType
	pieceGapStart             time.Time
	spawnGapLast, spawnGapMax time.Duration
	heldPeak                  int
	// The move-buffer strip: its length last frame, and when it last grew.
	bufN      int
	bufGrewAt time.Time

	gameChatEd    widget.Editor
	gameChatBtn   widget.Clickable
	gameChatList  widget.List
	hudList       widget.List // the game screen's menu column
	lobbyMenuList widget.List
	loginList     widget.List
	loginColH     int         // the login column's height last frame, which places it
	bv            browserView // the browser page's side (view_js.go)

	// The archive viewer.
	archiveSel      *config.ArchiveRecord // the game shown
	archiveBtns     []widget.Clickable    // one per history row
	archiveBackBtn  widget.Clickable
	archiveChatList widget.List
	archiveColLst   widget.List // the whole screen, where its panels stack

	// The replay screen.
	replayBtns      []widget.Clickable // one per history row
	replayBackBtn   widget.Clickable
	replayPlayBtn   widget.Clickable
	replayStartBtn  widget.Clickable
	replayRewBtn    widget.Clickable // back ten recorded seconds
	replayFwdBtn    widget.Clickable // on ten recorded seconds
	replayEndBtn    widget.Clickable
	replaySpeedBtns [len(replaySpeeds)]widget.Clickable
	replayScrub     gesture.Drag
	replayTag       int         // its address is the screen's key target
	replayView      *replayView // nil = none (mu, for its load fields)

	// The board strips, which scroll sideways when wider than the window.
	specBoardsList     widget.List
	specTeamBoardsList widget.List
	archiveBoardsList  widget.List
	replayBoardsList   widget.List
	// The roster-with-stats panels, and the endings' stacked columns.
	archiveRosterList widget.List
	replayRosterList  widget.List
	replayColList     widget.List
	specEndList       widget.List
}

// New builds the App; Run creates its window.
func New(js jetstream.JetStream, kv jetstream.KeyValue) *App {
	a := &App{
		js:           js,
		kv:           kv,
		countdown:    -1,
		gameBtns:     map[string]*gameRowBtns{},
		uninviteBtns: map[string]*widget.Clickable{},
	}
	a.resetBoardFX()
	a.resetMsgGroups()
	// The wizard's defaults. Custom rules start from the Modern preset's, so
	// that choosing them changes nothing by itself.
	a.setCustomRules(config.ModernRules())
	a.setExtraColumns(config.DefaultExtraColumns)
	a.setExtraRows(config.DefaultExtraRows)
	a.setPlayfieldCount(config.DefaultTeamCount)
	a.splitPiecesCb.Value = false
	a.boardsEnum.Value = "single"
	a.singleKindEnum.Value = "coop"
	a.lengthEnum.Value = "topout"
	a.survivalEnum.Value = string(config.SurvivalNormal)
	a.rulesEnum.Value = "modern"
	a.createJoinEnum.Value = "invite"

	a.labEnum.Value = labAsync
	a.SetHandling(defaultDASMs, defaultARRMs, defaultSDF, defaultDropGuardMs)
	a.SetKeymap(prefs.DefaultKeymap())
	a.keysLine, a.keysSlot = -1, -1
	a.setDefaultPanels()
	a.SetVoice(prefs.DefaultVoice())
	a.voiceDevice = voice.NewDevice
	a.gamepadOpen = gamepad.Open
	a.voiceChanEnum.Value = voiceChanTeam

	singleLine(&a.loginEd, hintPlain, true)
	singleLine(&a.chatEd, key.HintAny, true)
	singleLine(&a.gameChatEd, key.HintAny, true)
	singleLine(&a.gameNameEd, hintPlain, false)
	singleLine(&a.countEd, key.HintNumeric, false)
	a.countEd.SetText("2")
	for _, ed := range []*widget.Editor{&a.lineGoalEd, &a.maxAgentsEd, &a.nextCountEd, &a.holesEd} {
		singleLine(ed, key.HintNumeric, false)
		ed.Filter = "0123456789"
	}
	a.lineGoalEd.SetText(strconv.Itoa(config.DefaultLineGoal))
	a.maxAgentsEd.SetText("1")
	for t, name := range config.DefaultTeamNames(config.MaxTeamCount) {
		singleLine(&a.teamNameEds[t], hintPlain, false)
		a.teamNameEds[t].SetText(name)
	}

	a.lobbyTab = lobbyTabGames
	a.histSortEnum.Value = "score"
	a.histHumansCb.Value = true
	a.histMixedCb.Value = true
	a.histAgentsOnlyCb.Value = true
	// The board strips stay at the zero axis, horizontal.
	for _, l := range []*widget.List{
		&a.inviteList, &a.wizList, &a.playerList, &a.gameList, &a.archiveLst, &a.archiveChatList, &a.archiveColLst,
		&a.chatList, &a.logLst, &a.playerStripLst, &a.msgList, &a.gameChatList, &a.hudList, &a.lobbyMenuList,
		&a.loginList, &a.archiveRosterList, &a.replayRosterList, &a.replayColList, &a.specEndList,
	} {
		l.Axis = layout.Vertical
	}
	for _, l := range []*widget.List{&a.archiveChatList, &a.chatList, &a.msgList, &a.gameChatList} {
		l.ScrollToEnd = true
	}
	return a
}

// singleLine makes ed a one-line field. The hint picks a phone's keyboard;
// submit has Enter submit it.
func singleLine(ed *widget.Editor, hint key.InputHint, submit bool) {
	ed.SingleLine, ed.InputHint, ed.Submit = true, hint, submit
}

// NewWithPicker builds the App whose login screen picks the server: the
// favorites, the nats CLI's contexts (selected is its current one) and the LAN
// party. The app dials when the player hits Play, and quitting the lobby comes
// back here. Of cfg, --server and --context only choose what starts selected,
// and --user and --password apply to URL connects.
//
// cfg.PlayerName (--name, or the page's ?player=) also submits the screen,
// once, and so does a replay link, under a dealt name. A game link with no
// name waits for one.
func NewWithPicker(cfg config.Config, contexts []string, selected string, favorites []prefs.Favorite) *App {
	a := New(nil, nil)
	a.needConn = true
	a.connCfg = cfg
	if cfg.PlayerName == "" && cfg.ReplayGameID != "" {
		cfg.PlayerName = dealName(watcherPrefix)
	}
	if cfg.PlayerName != "" {
		a.loginEd.SetText(cfg.PlayerName)
		a.autoLogin = true
	}
	a.linkedReplay = cfg.ReplayGameID
	a.linkedJoin = cfg.JoinGameID
	a.connContexts = slices.Clone(contexts)
	a.connSelected = selected
	a.favorites = slices.Clone(favorites)
	a.favSave = prefs.SaveFavorites
	a.handlingSave = prefs.SaveHandling
	a.keymapSave = prefs.SaveKeymap
	a.panelsSave = prefs.SavePanels
	a.voiceSave = prefs.SaveVoice
	a.connProbes = map[string]probeResult{}
	a.connProbing = map[string]bool{}
	a.connRound = map[string]bool{}
	a.connSecClosed = map[string]bool{}
	a.connSecBtns = map[string]*widget.Clickable{}
	a.connRowBtns = map[string]*widget.Clickable{}
	a.connDelBtns = map[string]*widget.Clickable{}
	a.connTab = connTabBrowser
	a.connBrowserLst.Axis = layout.Vertical
	singleLine(&a.connAddLabelEd, hintPlain, true)
	singleLine(&a.connAddURLEd, key.HintURL, true)
	for _, p := range []struct {
		ed  *widget.Editor
		def int
	}{{&a.connPortEd, config.DefaultEmbeddedPort}, {&a.connWSPortEd, config.DefaultEmbeddedWSPort}, {&a.connHTTPPortEd, config.DefaultEmbeddedHTTPPort}} {
		singleLine(p.ed, key.HintNumeric, true)
		p.ed.Filter = "0123456789"
		p.ed.SetText(strconv.Itoa(p.def))
	}
	singleLine(&a.connNameEd, hintPlain, true)
	a.connNameEd.SetText(config.DefaultEmbeddedName)
	// Shown so that the player can correct it: the interface detected may not
	// be the one friends can reach.
	a.lanIP = natspkg.LanIP()
	singleLine(&a.connHostEd, hintPlain, true)
	a.connHostEd.SetText(a.lanIP)

	if cfg.NATSContext != "" && !slices.Contains(a.connContexts, cfg.NATSContext) {
		a.connContexts = append(a.connContexts, cfg.NATSContext)
		slices.Sort(a.connContexts)
	}
	a.connCtxURLs = map[string]string{}
	for _, c := range a.connContexts {
		a.connCtxURLs[c] = natspkg.ContextURL(c)
	}

	// The favorites come before the CLI's current context: they are the
	// player's own list.
	favorite := a.firstDialableFavorite()
	switch {
	case cfg.NATSURL != "" && dialable(cfg.NATSURL):
		a.connSel = urlKey(cfg.NATSURL)
	case cfg.NATSContext != "":
		a.connSel = ctxKey(cfg.NATSContext)
	case favorite != "":
		a.connSel = favorite
	case selected != "":
		a.connSel = ctxKey(selected)
	case len(a.connContexts) > 0:
		a.connSel = ctxKey(a.connContexts[0])
	}
	return a
}

// dialable reports whether this build can dial a URL (a browser: only ws://
// and wss://). The others are listed greyed out. A variable so that the
// desktop tests can play the browser.
var dialable = natspkg.Dialable

// firstDialableFavorite is the selection key of the first favorite this build
// can dial and that is not prefs.Outdated, or "".
func (a *App) firstDialableFavorite() string {
	for _, f := range a.favorites {
		if dialable(f.URL) && !prefs.Outdated(f.URL) {
			return urlKey(f.URL)
		}
	}
	return ""
}

// Shutdown leaves as cleanly as closing the window does, from outside it (a
// Ctrl-C in the terminal). Safe at any time, and more than once.
func (a *App) Shutdown() { a.teardown() }

// pickerActive reports whether the login screen has the connection picker:
// always, but for the tests' bare New apps.
func (a *App) pickerActive() bool { return a.needConn }

// newUITheme is the theme of the window and of the layout tests.
func newUITheme() *material.Theme {
	th := material.NewTheme()
	th.Shaper = text.NewShaper(text.WithCollection(uiFontCollection()))
	th.Palette.Bg = colBg
	th.Palette.Fg = colFg
	th.Palette.ContrastBg = colAccent
	th.Palette.ContrastFg = colBg
	return th
}

// The window's smallest size: room for the menu column and the pad beside a
// playfield at its smallest cell, with the buffer strip and the chat under it.
const (
	minWinW = unit.Dp(760)
	minWinH = unit.Dp(720)
)

// Run creates the window and runs its event loop until it is closed. It needs
// a goroutine other than the one that calls app.Main().
func (a *App) Run(ctx context.Context) error {
	a.ctx = ctx
	a.win = new(app.Window)
	a.win.Option(app.Title("Jetris"), app.Size(unit.Dp(1280), unit.Dp(820)), app.MinSize(minWinW, minWinH))
	gp := a.gamepadOpen()
	a.mu.Lock()
	a.gamepad = gp
	a.mu.Unlock()
	gp.Start(a.invalidate)

	a.th = newUITheme()

	var ops op.Ops
	for {
		switch e := a.win.Event().(type) {
		case app.DestroyEvent:
			a.teardown()
			return e.Err
		case app.ViewEvent:
			a.attachView(e)
		case app.FrameEvent:
			// frameBegin and frameEnd are the browser page's (view_js.go).
			a.frameBegin()
			gtx := app.NewContext(&ops, e)
			a.layout(gtx)
			a.tutorialObserve(gtx.Ops)
			e.Frame(gtx.Ops)
			a.frameEnd(gtx)
		}
	}
}

// layout draws the frame. A larger window is more dp of room, not bigger dp:
// only the playfields grow into it.
func (a *App) layout(gtx C) D {
	a.form = a.formOf(gtx)
	a.reconcileVoice()
	// Ahead of the screen it stands over, which is then drawn as the tour's
	// new step has it.
	a.tutorialUpdate(gtx)
	paint.Fill(gtx.Ops, colBg)
	a.frames++
	a.touchDebugFrame()
	var d D
	tourGame := a.tutorialScene() == tutSceneGame
	screen := a.getScreen()
	if screen != a.shareScreen {
		a.shareOpen = false // the share modal closes with its screen
	}
	switch screen {
	case screenLogin:
		d = a.layoutLogin(gtx)
	case screenLobby:
		if tourGame {
			d = a.layoutGameEngine(gtx, a.tut.gameEngine())
		} else {
			d = a.layoutLobby(gtx)
		}
	case screenGame:
		d = a.layoutGame(gtx)
	case screenArchive:
		d = a.layoutArchive(gtx)
	case screenReplay:
		d = a.layoutReplay(gtx)
	}
	// The game screen has its version in the menu column: the corner is the
	// chat button's.
	if screen != screenGame && !tourGame {
		a.versionBadge(gtx)
	}
	a.tutorialOverlay(gtx)
	// Deferred, to cover what the screens themselves defer (crownBoardOnTop).
	macro := op.Record(gtx.Ops)
	scanlines(gtx)
	op.Defer(gtx.Ops, macro.Stop())
	return d
}

func (a *App) getScreen() screenKind {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.screen
}

func (a *App) getLobby() *lobby.Lobby {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lobby
}

func (a *App) getEngine() *engine.Engine {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.eng
}

// lanAddrs are the LAN party's "<host>:<port>" addresses, all "" unless the
// current connection is to the embedded server.
func (a *App) lanAddrs() (nats, ws, http string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.usingEmbedded {
		return "", "", ""
	}
	return a.embAddr, a.embWSAddr, a.embHTTPAddr
}

func (a *App) snapshotGamePlayers() []lobby.PlayerSummary {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.gamePlayers)
}

// invalidate asks for a frame from OUTSIDE the UI goroutine. Layout code must
// use animate: Gio drops a window.Invalidate made during a frame that an
// external wake-up started, which in the browser is most of them.
func (a *App) invalidate() {
	if a.win != nil {
		a.win.Invalidate()
	}
}

// animate asks for the next frame from within the current one.
func animate(gtx C) {
	gtx.Execute(op.InvalidateCmd{})
}
