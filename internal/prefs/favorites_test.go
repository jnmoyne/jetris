//go:build !js

package prefs

import (
	"encoding/json"
	"slices"
	"testing"
)

// An emptied list stays empty: the defaults do not come back.
func TestFavoritesRoundTrip(t *testing.T) {
	tempStores(t)

	favs, err := LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(favs, DefaultFavorites()) {
		t.Fatalf("fresh favorites = %+v, want the defaults %+v", favs, DefaultFavorites())
	}

	want := []Favorite{JetrisEUWS, {Label: "home", URL: "nats://192.168.1.5:4222"}}
	if err := SaveFavorites(want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("reloaded favorites = %+v, want %+v", got, want)
	}

	if err := SaveFavorites(nil); err != nil {
		t.Fatal(err)
	}
	got, err = LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("favorites after deleting all = %+v, want none (the defaults must not come back)", got)
	}
}

// A list saved without the seeded marker, the demo server deleted, gets every
// other current default once, in its default place, and keeps what it had.
func TestFavoritesSeedNewDefaults(t *testing.T) {
	tempStores(t)
	home := Favorite{Label: "home", URL: "nats://192.168.1.5:4222"}
	old, _ := json.Marshal([]Favorite{oldJetrisEUWS, oldJetrisAPWS, home, oldJetrisEU})
	writeStoreText(t, favoritesStore, string(old))

	got, err := LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	want := []Favorite{JetrisEUWS, JetrisUSWestWS, JetrisAPWS, JetrisEU, JetrisUSWest, JetrisAP, oldJetrisEUWS, oldJetrisAPWS, home, oldJetrisEU}
	if !slices.Equal(got, want) {
		t.Fatalf("seeded favorites = %+v, want %+v", got, want)
	}
	if _, found, err := readStore(seededStore); !found || err != nil {
		t.Fatalf("seeded marker not written: %v", err)
	}

	// Reloading is stable.
	again, err := LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(again, want) {
		t.Fatalf("reloaded favorites = %+v, want %+v", again, want)
	}

	// US west, deleted, is not offered a second time.
	if err := SaveFavorites([]Favorite{JetrisEUWS, JetrisAPWS}); err != nil {
		t.Fatal(err)
	}
	got, err = LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []Favorite{JetrisEUWS, JetrisAPWS}) {
		t.Fatalf("favorites after deleting US west = %+v, want it gone for good", got)
	}

	// Without any default to follow, the newcomers go to the front.
	tempStores(t)
	writeStoreText(t, favoritesStore, `[{"label":"home","url":"nats://192.168.1.5:4222"}]`)
	got, err = LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []Favorite{JetrisEUWS, JetrisUSWestWS, JetrisAPWS, JetrisEU, JetrisUSWest, JetrisAP, home}) {
		t.Fatalf("seeding a list without the originals = %+v, want the Jetris servers first, the deleted demo server still gone", got)
	}
}

func TestFavoritesTolerantLoad(t *testing.T) {
	tempStores(t)
	writeStoreText(t, favoritesStore, `[{"label":"","url":" nats://a:4222 "},{"label":"nourl"}]`)
	got, err := LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	// Without the seeded marker, the six Jetris servers are offered too.
	if len(got) != 7 || got[6].URL != "nats://a:4222" || got[6].Label != "nats://a:4222" {
		t.Fatalf("tolerant load = %+v, want the Jetris servers then one entry labeled by its URL", got)
	}

	writeStoreText(t, favoritesStore, `{not json`)
	got, err = LoadFavorites()
	if err == nil {
		t.Fatal("corrupt favorites file loaded without error")
	}
	if !slices.Equal(got, DefaultFavorites()) {
		t.Fatalf("corrupt file fallback = %+v, want the defaults", got)
	}
}

// An earlier release's official servers load untouched, flagged Outdated, and
// RemoveOutdated drops exactly them.
func TestFavoritesOutdated(t *testing.T) {
	tempStores(t)
	for _, r := range retiredDefaults {
		if Official(r.URL) {
			t.Fatalf("%s is retired and official at once: move it out of retiredDefaults", r.URL)
		}
		if !Outdated(r.URL) {
			t.Fatalf("Outdated(%s) = false for a retired default", r.URL)
		}
	}
	for _, d := range DefaultFavorites() {
		if !Official(d.URL) || Outdated(d.URL) {
			t.Fatalf("%s: Official=%v Outdated=%v, want a current default official and not outdated", d.URL, Official(d.URL), Outdated(d.URL))
		}
	}
	home := Favorite{Label: "home", URL: "nats://192.168.1.5:4222"}
	if Official(home.URL) || Outdated(home.URL) {
		t.Fatal("a bookmark of the player's own is neither official nor outdated")
	}

	oldEU := Favorite{Label: "Jetris EU central", URL: "ws://172.239.19.14:4223"}
	oldAP := oldJetrisAP
	old, _ := json.Marshal([]Favorite{oldEU, home, JetrisUSWS, oldAP})
	writeStoreText(t, favoritesStore, string(old))
	got, err := LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []Favorite{oldEU, oldAP, home} {
		if !slices.Contains(got, f) {
			t.Fatalf("loaded favorites = %+v: %s went missing (loading must not remove anything)", got, f.URL)
		}
	}
	cleaned, n := RemoveOutdated(got)
	if n != 2 || slices.ContainsFunc(cleaned, func(f Favorite) bool { return Outdated(f.URL) }) {
		t.Fatalf("RemoveOutdated dropped %d of %+v, leaving %+v; want the two old IPs gone", n, got, cleaned)
	}
	if len(cleaned) != len(got)-2 || !slices.Contains(cleaned, home) || !slices.Contains(cleaned, JetrisUSWS) {
		t.Fatalf("RemoveOutdated left %+v, want everything but the old IPs, in order", cleaned)
	}
	if i, j := slices.Index(cleaned, home), slices.Index(cleaned, JetrisUSWS); i > j {
		t.Fatalf("RemoveOutdated reordered the list: %+v", cleaned)
	}
	if out, n := RemoveOutdated(nil); out == nil || n != 0 {
		t.Fatalf("RemoveOutdated(nil) = %#v, %d; want an empty non-nil list", out, n)
	}
}

// A renamed official server takes its current label, in the saved list too; the
// player's own labels are left alone.
func TestFavoritesRefreshOfficialLabels(t *testing.T) {
	tempStores(t)
	home := Favorite{Label: "home", URL: "nats://192.168.1.5:4222"}
	if err := SaveFavorites([]Favorite{{Label: "Jetris US central (demo.nats.io)", URL: JetrisUSWS.URL}, home}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []Favorite{JetrisUSWS, home}) {
		t.Fatalf("loaded favorites = %+v, want the demo server under its current label and home untouched", got)
	}
	data, _, err := readStore(favoritesStore)
	if err != nil {
		t.Fatal(err)
	}
	var saved []Favorite
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(saved, got) {
		t.Fatalf("file after load = %+v, want the relabeled list saved back", saved)
	}
}
