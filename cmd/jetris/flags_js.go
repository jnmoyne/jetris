//go:build js

package main

import (
	"net/url"
	"strings"
	"syscall/js"

	"jetris/internal/config"
)

// applyPageParams reads the page's query string, which stands in for the
// command line in a browser:
//
//	server, user, password  the server to preselect
//	name                    what to call that server
//	player                  the player's name, which skips the login screen
//	replay                  a game ID, to watch its replay (webdist.ReplayLink)
//	game                    a game ID, to join the game (webdist.GameLink)
//
// web/join.html collects the player's name and comes here with it.
func applyPageParams(cfg *config.Config) {
	loc := js.Global().Get("location")
	if !loc.Truthy() {
		return
	}
	q, err := url.ParseQuery(strings.TrimPrefix(loc.Get("search").String(), "?"))
	if err != nil {
		return
	}
	set := func(field *string, v string) {
		if v != "" {
			*field = v
		}
	}
	set(&cfg.NATSURL, q.Get("server"))
	set(&cfg.NATSUser, q.Get("user"))
	set(&cfg.NATSPassword, q.Get("password"))
	set(&cfg.ServerLabel, q.Get("name"))
	set(&cfg.PlayerName, strings.TrimSpace(q.Get("player")))
	set(&cfg.ReplayGameID, strings.TrimSpace(q.Get("replay")))
	set(&cfg.JoinGameID, strings.TrimSpace(q.Get("game")))
}
