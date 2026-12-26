//go:build !js

package prefs

import "testing"

func TestVoiceRoundTrip(t *testing.T) {
	tempStores(t)
	if v, err := LoadVoice(); err != nil || v != DefaultVoice() {
		t.Fatalf("fresh voice = %+v, %v, want the defaults", v, err)
	}
	for _, tc := range []struct{ save, want Voice }{
		{Voice{GateDb: 0, Listen: false}, Voice{GateDb: 0, Listen: false}},
		{Voice{GateDb: 900, Listen: true}, Voice{GateDb: MaxGateDb, Listen: true}},
	} {
		if err := SaveVoice(tc.save); err != nil {
			t.Fatal(err)
		}
		if v, err := LoadVoice(); err != nil || v != tc.want {
			t.Fatalf("saved %+v, loaded %+v, %v, want %+v", tc.save, v, err, tc.want)
		}
	}
}

func TestVoiceTolerantLoad(t *testing.T) {
	tempStores(t)
	writeStoreText(t, voiceStore, `{"gate_db": 20}`)
	if v, err := LoadVoice(); err != nil || v != (Voice{GateDb: 20, Listen: true}) {
		t.Fatalf("voice from a gate-only file = %+v, %v, want the default listen", v, err)
	}
	writeStoreText(t, voiceStore, "not json")
	if v, err := LoadVoice(); err == nil || v != DefaultVoice() {
		t.Fatalf("unparsable file: voice = %+v, %v, want the defaults and an error", v, err)
	}
}
