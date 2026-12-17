package feedback_test

import (
	"testing"

	"github.com/exzork/mikkilens/packages/audio/feedback"
)

// What her log showed on 2026-12-17: OBS flapping every two seconds, each
// flap queuing "disconnected" (an error) and "reconnected" above chat, the
// queue thirty seconds behind and no chat read at all. Only the latest state
// is still true, so only it is said, and chat comes straight after.
func TestAFlappingStatusLeavesOnlyTheLatestLineAheadOfChat(t *testing.T) {
	bus, player := newBus(t, 0.01)
	// Not started, so everything below is still waiting when it is replaced.
	bus.SayChat("halo kak", false, nil)
	for range 20 {
		bus.SayKeyReplacing("obs-status", "obs.disconnected", feedback.Error)
		bus.SayKeyReplacing("obs-status", "obs.reconnected", feedback.Result)
	}

	bus.Start()
	drain(t, bus)

	played := player.playedTexts()
	want := []string{bus.Locale().T("obs.reconnected"), "halo kak"}
	if len(played) != len(want) {
		t.Fatalf("played %q, want %q", played, want)
	}
	for index := range want {
		if played[index] != want[index] {
			t.Fatalf("played %q, want %q", played, want)
		}
	}
}

// Replacing is per group: a status line must not take an unrelated answer
// with it.
func TestReplacingLeavesOtherSpeechAlone(t *testing.T) {
	bus, player := newBus(t, 0.01)
	bus.Say("jawaban lain", feedback.Result)
	bus.SayKeyReplacing("obs-status", "obs.disconnected", feedback.Error)

	bus.Start()
	drain(t, bus)

	if played := player.playedTexts(); !contains(played, "jawaban lain") {
		t.Errorf("an unrelated answer was dropped: %q", played)
	}
}
