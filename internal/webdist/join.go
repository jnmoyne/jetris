package webdist

import (
	"fmt"
	"net/url"
	"path"
	"strings"
)

// DefaultPage is the latest release's browser build. Not by its github.io name,
// which redirects over plain http: a page opened so gets no microphone.
const DefaultPage = "https://jetris.net/"

// JoinLink builds the link to a server, <page>/join.html?server=…[&name=…]: page
// is where the browser build is served from, server a WebSocket URL, all a
// browser can dial, and name what the join page calls it.
//
// A ws:// server from an https page fails too, as mixed content: that is the
// caller's to warn about.
func JoinLink(page, server, name string) (string, error) {
	return joinPageLink(page, server, name, "", "")
}

// ReplayLink is JoinLink with &replay=<gameID>, which opens that game's replay.
func ReplayLink(page, server, name, gameID string) (string, error) {
	if gameID == "" {
		return "", fmt.Errorf("replay link: no game ID")
	}
	return joinPageLink(page, server, name, "replay", gameID)
}

// GameLink is JoinLink with &game=<gameID>, which takes a seat in that open game.
func GameLink(page, server, name, gameID string) (string, error) {
	if gameID == "" {
		return "", fmt.Errorf("game link: no game ID")
	}
	return joinPageLink(page, server, name, "game", gameID)
}

// joinPageLink adds &key=id to the join link, unless id is "".
func joinPageLink(page, server, name, key, id string) (string, error) {
	su, err := url.Parse(server)
	if err != nil {
		return "", fmt.Errorf("server URL %q: %w", server, err)
	}
	switch su.Scheme {
	case "ws", "wss":
	case "nats", "tls":
		return "", fmt.Errorf("%s is a %s:// URL — a browser can only dial ws:// or wss://, so give the server's WebSocket listener instead (nats-server's websocket{} block, often port 8080 or 443)", server, su.Scheme)
	default:
		return "", fmt.Errorf("server URL %q: need a ws:// or wss:// URL", server)
	}

	base, err := url.Parse(page)
	if err != nil {
		return "", fmt.Errorf("page URL %q: %w", page, err)
	}
	if base.Scheme == "" || base.Host == "" {
		return "", fmt.Errorf("page URL %q: need a full URL, e.g. https://jetris.net/", page)
	}
	// ResolveReference drops the last element, right for a page
	// ("…/index.html") but not for a directory without its slash.
	if !strings.HasSuffix(base.Path, "/") && path.Ext(base.Path) == "" {
		base.Path += "/"
	}
	q := url.Values{"server": {server}}
	if name != "" {
		q.Set("name", name)
	}
	if id != "" {
		q.Set(key, id)
	}
	join, _ := url.Parse("join.html")
	join.RawQuery = q.Encode()
	return base.ResolveReference(join).String(), nil
}
