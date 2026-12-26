// Package prefs keeps the player's preferences: in files under ConfigDir on the
// desktop, in localStorage in the browser.
package prefs

import (
	"encoding/json"
	"slices"
	"strings"
)

// Favorite is one bookmarked NATS server.
type Favorite struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// The official servers, each over WebSocket and over plain NATS.
var (
	JetrisEUWS     = Favorite{Label: "Jetris EU central", URL: "wss://eu-central.jetris.net:4223"}
	JetrisUSWestWS = Favorite{Label: "Jetris US west", URL: "wss://us-west.jetris.net:4223"}
	JetrisAPWS     = Favorite{Label: "Jetris AP south", URL: "wss://ap-south.jetris.net:4223"}
	JetrisUSWS     = Favorite{Label: "Demo.nats.io (US central)", URL: "wss://demo.nats.io:8443"}
	JetrisEU       = Favorite{Label: "Jetris EU central", URL: "nats://eu-central.jetris.net:4222"}
	JetrisUSWest   = Favorite{Label: "Jetris US west", URL: "nats://us-west.jetris.net:4222"}
	JetrisAP       = Favorite{Label: "Jetris AP south", URL: "nats://ap-south.jetris.net:4222"}
	JetrisUS       = Favorite{Label: "Demo.nats.io (US central)", URL: "nats://demo.nats.io:4222"}
)

// DefaultFavorites is a fresh install's list. The WebSocket entries come first:
// they are all a browser can dial, and the first dialable one is selected.
func DefaultFavorites() []Favorite {
	return []Favorite{JetrisEUWS, JetrisUSWestWS, JetrisAPWS, JetrisUSWS, JetrisEU, JetrisUSWest, JetrisAP, JetrisUS}
}

// The official servers under their former names.
var (
	oldJetrisEUWS     = Favorite{Label: "Jetris EU central", URL: "wss://eu-central.jetris.johnnyxmas.com:4223"}
	oldJetrisUSWestWS = Favorite{Label: "Jetris US west", URL: "wss://us-west.jetris.johnnyxmas.com:4223"}
	oldJetrisAPWS     = Favorite{Label: "Jetris AP south", URL: "wss://ap-south.jetris.johnnyxmas.com:4223"}
	oldJetrisEU       = Favorite{Label: "Jetris EU central", URL: "nats://eu-central.jetris.johnnyxmas.com:4222"}
	oldJetrisUSWest   = Favorite{Label: "Jetris US west", URL: "nats://us-west.jetris.johnnyxmas.com:4222"}
	oldJetrisAP       = Favorite{Label: "Jetris AP south", URL: "nats://ap-south.jetris.johnnyxmas.com:4222"}
)

// originalDefaults are what a list saved without the seeded marker, by an early
// release, was offered: one it lacks was deleted, and stays so.
var originalDefaults = []Favorite{oldJetrisEUWS, oldJetrisAPWS, JetrisUSWS, oldJetrisEU, oldJetrisAP, JetrisUS}

// retiredDefaults are earlier releases' official servers, which Outdated flags
// in a saved list. When an official server changes URL or goes, move its old
// entry here.
var retiredDefaults = []Favorite{
	oldJetrisEUWS, oldJetrisUSWestWS, oldJetrisAPWS, oldJetrisEU, oldJetrisUSWest, oldJetrisAP,
	{Label: "Jetris (EU central)", URL: "nats://172.105.76.148:4222"},
	{Label: "Jetris EU central", URL: "nats://172.239.19.14:4222"},
	{Label: "Jetris EU central", URL: "ws://172.239.19.14:4223"},
	{Label: "Jetris (AP south)", URL: "nats://172.104.52.4:4222"},
	{Label: "Jetris AP south", URL: "nats://172.104.188.44:4222"},
	{Label: "Jetris AP south", URL: "ws://172.104.188.44:4223"},
}

// Official reports whether url is a current official server.
func Official(url string) bool {
	return slices.ContainsFunc(DefaultFavorites(), func(f Favorite) bool { return f.URL == url })
}

// Outdated reports whether url is a former official server.
func Outdated(url string) bool {
	return !Official(url) && slices.ContainsFunc(retiredDefaults, func(f Favorite) bool { return f.URL == url })
}

// RemoveOutdated returns favs without its outdated entries, never nil, and how
// many it dropped.
func RemoveOutdated(favs []Favorite) ([]Favorite, int) {
	out := make([]Favorite, 0, len(favs))
	for _, f := range favs {
		if !Outdated(f.URL) {
			out = append(out, f)
		}
	}
	return out, len(favs) - len(out)
}

// LoadFavorites reads the saved list: the defaults when there is none or, with
// the error, when it does not read. An empty one stays empty.
//
// A saved list follows the source's official one, and is saved back when that
// changed it: a default it was never offered (the seeded marker says) is
// inserted, once, and official servers take their current labels. Nothing is
// ever removed.
func LoadFavorites() ([]Favorite, error) {
	data, found, err := readStore(favoritesStore)
	if err != nil || !found {
		return DefaultFavorites(), err
	}
	favs, err := decodeFavorites(data)
	if err != nil {
		return DefaultFavorites(), err
	}
	merged, added := seedNewDefaults(favs, loadSeeded())
	relabeled := refreshOfficialLabels(merged)
	if added || relabeled {
		if err := SaveFavorites(merged); err != nil {
			return merged, err
		}
	}
	return merged, nil
}

// refreshOfficialLabels gives the official servers in favs their current labels,
// and reports whether it changed any.
func refreshOfficialLabels(favs []Favorite) bool {
	changed := false
	for i := range favs {
		for _, d := range DefaultFavorites() {
			if favs[i].URL == d.URL && favs[i].Label != d.Label {
				favs[i].Label = d.Label
				changed = true
			}
		}
	}
	return changed
}

// seedNewDefaults inserts into favs every default neither offered before nor in
// it, after the nearest preceding default it has, else at the front. It reports
// whether it added any.
func seedNewDefaults(favs []Favorite, seeded []string) ([]Favorite, bool) {
	index := func(url string) int {
		return slices.IndexFunc(favs, func(f Favorite) bool { return f.URL == url })
	}
	added := false
	defaults := DefaultFavorites()
	for i, d := range defaults {
		if slices.Contains(seeded, d.URL) || index(d.URL) >= 0 {
			continue
		}
		at := 0
		for _, prev := range slices.Backward(defaults[:i]) {
			if k := index(prev.URL); k >= 0 {
				at = k + 1
				break
			}
		}
		favs = slices.Insert(favs, at, d)
		added = true
	}
	return favs, added
}

// SaveFavorites writes the list, and the seeded marker: every current default
// has now been offered.
func SaveFavorites(favs []Favorite) error {
	if favs == nil {
		favs = []Favorite{} // "[]", not "null"
	}
	if err := save(favoritesStore, favs); err != nil {
		return err
	}
	return saveSeeded()
}

// loadSeeded returns the default URLs offered so far.
func loadSeeded() []string {
	data, found, err := readStore(seededStore)
	var urls []string
	if err == nil && found && json.Unmarshal(data, &urls) == nil {
		return urls
	}
	for _, f := range originalDefaults {
		urls = append(urls, f.URL)
	}
	return urls
}

// saveSeeded marks every current default as offered.
func saveSeeded() error {
	var urls []string
	for _, f := range DefaultFavorites() {
		urls = append(urls, f.URL)
	}
	data, err := json.Marshal(urls)
	if err != nil {
		return err
	}
	return writeStore(seededStore, append(data, '\n'))
}

// decodeFavorites drops entries without a URL, and labels by it those without a
// label.
func decodeFavorites(data []byte) ([]Favorite, error) {
	var favs []Favorite
	if err := json.Unmarshal(data, &favs); err != nil {
		return nil, err
	}
	out := make([]Favorite, 0, len(favs))
	for _, f := range favs {
		f.URL = strings.TrimSpace(f.URL)
		f.Label = strings.TrimSpace(f.Label)
		if f.URL == "" {
			continue
		}
		if f.Label == "" {
			f.Label = f.URL
		}
		out = append(out, f)
	}
	return out, nil
}
