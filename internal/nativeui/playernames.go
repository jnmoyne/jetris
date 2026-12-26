package nativeui

import (
	"fmt"
	"math/rand"
)

// The prefixes of a dealt name: anonymousPrefix for a player who left the field
// blank, watcherPrefix for whoever opened a replay link.
const (
	anonymousPrefix = "Anonymous_"
	watcherPrefix   = "Watcher_"
)

// playerNames are the handles of dealt names. Every entry must pass
// config.ValidatePlayerName with a prefix and two digits
// (TestPlayerNamesValid). web/join.html carries the same list.
var playerNames = []string{
	"TSpinGod",
	"PerfectClear",
	"BackToBack",
	"JetStreamer",
	"MatrixMaster",
	"DPC_Enthusiast",
	"Maxout",
	"HyperTapper",
	"RollingPro",
	"Sub40Sprint",
	"AllClearPro",
	"MatrixRunner",
	"GravityDefier",
	"RenMaster",
	"OpenerGod",
	"SprintKing",
	"KPP_Elite",
	"TetraChamp",
	"LinePiecePls",
	"BlockParty",
	"HolyMolyTSpin",
	"GarbageSender",
	"MisdropMistake",
	"BrickLayer",
	"WellProtected",
	"HoldMyI_Piece",
	"WhereIsTheI_Piece",
	"GarbageCollector",
	"TSpinToWin",
	"BlockHead",
	"NakNakNak",
	"OopsWrongRotate",
	"AccidentalCombo",
	"PanickedStacking",
	"GhostPiece",
	"Tetromino",
	"Z_Block",
	"Skyline",
	"Das_Charge",
	"ComboBreaker",
	"Gravity",
	"FortyLines",
	"ZeroGravity",
	"GridRunner",
	"O_Piece",
	"L_Block",
	"S_Block",
	"PubSubPro",
	"AckWait",
	"LeafNode",
	"SuperCluster",
	"RaftLeader",
	"KeyValueKid",
	"SubjectMapper",
}

// dealName deals a random name, such as Anonymous_TSpinGod07.
func dealName(prefix string) string {
	return fmt.Sprintf("%s%s%02d", prefix, playerNames[rand.Intn(len(playerNames))], rand.Intn(100))
}
