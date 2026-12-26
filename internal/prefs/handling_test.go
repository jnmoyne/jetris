//go:build !js

package prefs

import "testing"

func TestHandlingRoundTrip(t *testing.T) {
	tempStores(t)
	if h, err := LoadHandling(); err != nil || h != DefaultHandling() {
		t.Fatalf("fresh handling = %+v, %v, want the defaults", h, err)
	}
	for _, tc := range []struct{ save, want Handling }{
		{Handling{85, 35, 12, 45}, Handling{85, 35, 12, 45}},
		{Handling{9000, -5, 9000, 9000}, Handling{MaxHandlingMs, 0, MaxSDF, MaxHandlingMs}},
		// The guard's 0 is a value of its own, off.
		{Handling{85, 35, 12, 0}, Handling{85, 35, 12, 0}},
	} {
		if err := SaveHandling(tc.save); err != nil {
			t.Fatal(err)
		}
		if h, err := LoadHandling(); err != nil || h != tc.want {
			t.Fatalf("saved %+v, loaded %+v, %v, want %+v", tc.save, h, err, tc.want)
		}
	}
}

func TestHandlingTolerantLoad(t *testing.T) {
	tempStores(t)
	for text, want := range map[string]Handling{
		// Keys newer than the file take their defaults.
		`{"das_ms": 90, "arr_ms": 15}`:                                   {90, 15, DefaultSDF, DefaultDropGuardMs},
		`{"das_ms": 500, "arr_ms": 20, "sdf": 99, "drop_guard_ms": 500}`: {MaxHandlingMs, 20, MaxSDF, MaxHandlingMs},
		`{"das_ms": 100, "arr_ms": 20, "sdf": 0, "drop_guard_ms": -1}`:   {100, 20, DefaultSDF, 0},
	} {
		writeStoreText(t, handlingStore, text)
		if h, err := LoadHandling(); err != nil || h != want {
			t.Errorf("%s: loaded %+v, %v, want %+v", text, h, err, want)
		}
	}
	for _, text := range []string{"not json", `{"das_ms": 90, "arr_ms": "x"}`} {
		writeStoreText(t, handlingStore, text)
		if h, err := LoadHandling(); err == nil || h != DefaultHandling() {
			t.Errorf("%s: loaded %+v, %v, want the defaults and an error", text, h, err)
		}
	}
}
