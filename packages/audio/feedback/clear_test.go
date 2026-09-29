package feedback_test

import (
	"testing"
	"time"

	"github.com/exzork/mikkilens/packages/audio/feedback"
)

// A chat line dropped from the queue has to say so. The reader waits on every
// line it queues, and a line cleared without a word left it waiting for good:
// still "reading" chat, saying nothing, until she signed in again.
func TestClearingTellsTheWaitingReaderTheLineWasNotHeard(t *testing.T) {
	bus, _ := newBus(t, 0.01)
	// Not started, so the line is still queued when it is cleared.
	told := make(chan bool, 1)
	bus.SayChat("halo kak", false, func(completed bool) { told <- completed })

	if dropped := bus.Clear(feedback.Chat); dropped != 1 {
		t.Fatalf("dropped %d, want 1", dropped)
	}
	select {
	case completed := <-told:
		if completed {
			t.Error("a cleared line was reported as heard")
		}
	case <-time.After(time.Second):
		t.Fatal("the cleared line never reported back")
	}
}

// Pausing chat cuts off the line being read and clears the rest. The cut-off
// line used to be put back on the queue a moment after the clear, and was then
// read out in full during the pause.
func TestALineCutOffByClearingIsNotReadAfterwards(t *testing.T) {
	bus, player := newBus(t, 0.5)
	bus.Start()
	bus.SayChat("dipotong", false, nil)
	player.waitForStart(t)

	bus.InterruptCurrent()
	bus.Clear(feedback.Chat)
	drain(t, bus)
	time.Sleep(50 * time.Millisecond)

	for _, played := range player.playedTexts() {
		if played == "dipotong" {
			t.Fatal("a line cut off by a pause was read out anyway")
		}
	}
}
