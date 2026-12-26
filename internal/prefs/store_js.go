//go:build js

package prefs

import (
	"errors"
	"syscall/js"
)

// The browser's stores, localStorage keys.
const (
	favoritesStore = "jetris.favorites"
	seededStore    = "jetris.favorites.seeded"
	handlingStore  = "jetris.handling"
	keymapStore    = "jetris.keys"
	panelsStore    = "jetris.panels"
	voiceStore     = "jetris.voice"
)

// ConfigDir has nothing to name in the browser.
func ConfigDir() (string, error) {
	return "", errors.New("no config directory in the browser")
}

// localStorage fails when the browser blocks the site's data: the accessor
// throws, which Value.Call turns into a panic and Value.Get does not.
func localStorage() (store js.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("localStorage is not available")
		}
	}()
	store = js.Global().Get("Reflect").Call("get", js.Global(), "localStorage")
	if !store.Truthy() {
		return store, errors.New("localStorage is not available")
	}
	return store, nil
}

// readStore reads a store; found is false when there is none.
func readStore(name string) (data []byte, found bool, err error) {
	store, err := localStorage()
	if err != nil {
		return nil, false, err
	}
	v := store.Call("getItem", name)
	if v.IsNull() || v.IsUndefined() {
		return nil, false, nil
	}
	return []byte(v.String()), true, nil
}

func writeStore(name string, data []byte) (err error) {
	store, err := localStorage()
	if err != nil {
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("localStorage refused the write (quota?)")
		}
	}()
	store.Call("setItem", name, string(data))
	return nil
}
