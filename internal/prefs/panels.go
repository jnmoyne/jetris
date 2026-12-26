package prefs

// Panels is which of the two screens' switchable panels are showing.
type Panels struct {
	Menu      bool `json:"menu"`
	Opponents bool `json:"opponents"`
	Pad       bool `json:"pad"`
	Chat      bool `json:"chat"`

	LobbyMenu    bool `json:"lobby_menu"`
	LobbyPlayers bool `json:"lobby_players"`
	LobbyChat    bool `json:"lobby_chat"`
}

// DefaultPanels shows everything but the two menu columns.
func DefaultPanels() Panels {
	return Panels{
		Menu: false, Opponents: true, Pad: true, Chat: true,
		LobbyMenu: false, LobbyPlayers: true, LobbyChat: true,
	}
}

// LoadPanels reads the saved switches, the defaults when there are none or, with
// the error, when they do not read.
func LoadPanels() (Panels, error) {
	p := DefaultPanels()
	if err := load(panelsStore, &p); err != nil {
		return DefaultPanels(), err
	}
	return p, nil
}

func SavePanels(p Panels) error { return save(panelsStore, p) }
