package nativeui

// The switches behind the bar buttons of both screens. Each shows or hides one
// panel; the menu columns start away and everything else starts on. Screen size
// only changes where a panel goes (formfactor.go), never whether it shows.
// Every flip is saved (prefs.SavePanels) and survives the session. The lobby's
// switches are its own, not the game's.

import "jetris/internal/prefs"

// hudVisible: the game's menu column.
func (a *App) hudVisible() bool { return a.hudShown }

// padVisible: the on-screen control pad. The touch gestures work without it.
func (a *App) padVisible() bool { return a.padShown }

// oppVisible: the opponents' playfields.
func (a *App) oppVisible() bool { return a.oppShown }

// chatVisible: the chat strip under the board.
func (a *App) chatVisible() bool { return a.chatShown }

// lobbyMenuVisible: the lobby's menu column.
func (a *App) lobbyMenuVisible() bool { return a.lobbyMenuShown }

// lobbyPlayersVisible: the list of who is in the lobby.
func (a *App) lobbyPlayersVisible() bool { return a.lobbyPlayersShown }

// lobbyChatVisible: the lobby's chat strip.
func (a *App) lobbyChatVisible() bool { return a.lobbyChatShown }

func (a *App) setDefaultPanels() { a.SetPanels(prefs.DefaultPanels()) }

// SetPanels applies the saved switches. Call it before Run.
func (a *App) SetPanels(p prefs.Panels) {
	a.hudShown, a.oppShown, a.padShown, a.chatShown = p.Menu, p.Opponents, p.Pad, p.Chat
	a.lobbyMenuShown, a.lobbyPlayersShown, a.lobbyChatShown = p.LobbyMenu, p.LobbyPlayers, p.LobbyChat
}

func (a *App) panels() prefs.Panels {
	return prefs.Panels{
		Menu: a.hudShown, Opponents: a.oppShown, Pad: a.padShown, Chat: a.chatShown,
		LobbyMenu: a.lobbyMenuShown, LobbyPlayers: a.lobbyPlayersShown, LobbyChat: a.lobbyChatShown,
	}
}

// persistPanels saves the switches. A failure is ignored: neither screen has an
// error line, and the session keeps its own state.
func (a *App) persistPanels() {
	if a.panelsSave != nil {
		_ = a.panelsSave(a.panels())
	}
}
