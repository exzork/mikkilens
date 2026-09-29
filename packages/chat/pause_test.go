package chat_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/exzork/mikkilens/packages/chat"
	"github.com/exzork/mikkilens/packages/core/config"
)

// A long stream passes the two thousand messages the buffer holds. The reader's
// place used to be an index into the buffer as it stood, so the first trim left
// it past the end for good: chat "being read", nothing said, and "lanjutkan
// chat" answered with "chat memang sedang dibacakan".
func TestReadingCarriesOnPastTheBufferCap(t *testing.T) {
	settings := config.Default().Chat
	settings.MaxBacklog = 0
	ingest, bus, reader := setup(t, settings)
	reader.Start(false)

	flood := make([]chat.Message, 0, 2100)
	for index := 0; index < 2100; index++ {
		flood = append(flood, message(index))
	}
	ingest.Accept(flood)
	reader.SkipToNow()

	ingest.Accept([]chat.Message{message(5000)})
	reader.Resume()

	waitFor(t, "the message after the trim to be read", func() bool {
		for _, said := range bus.chat() {
			if strings.Contains(said, "pesan 5000") {
				return true
			}
		}
		return false
	})
}

// cuttingBus holds each chat line until it is interrupted, like a line that
// is still being read when she pauses.
type cuttingBus struct {
	*fakeBus
	mu      sync.Mutex
	pending func(bool)
	hold    bool
}

func (b *cuttingBus) SayChat(text string, paid bool, onSpoken func(bool)) {
	b.mu.Lock()
	hold := b.hold
	if hold {
		b.pending = onSpoken
	}
	b.mu.Unlock()
	if hold {
		b.fakeBus.SayChat(text, paid, nil)
		return
	}
	b.fakeBus.SayChat(text, paid, onSpoken)
}

func (b *cuttingBus) InterruptCurrent() {
	b.mu.Lock()
	pending := b.pending
	b.pending, b.hold = nil, false
	b.mu.Unlock()
	b.fakeBus.InterruptCurrent()
	if pending != nil {
		pending(false)
	}
}

// The message she paused on is the first one read when she resumes. The
// reader had already moved past it, so it used to be skipped.
func TestTheMessageCutOffByAPauseIsReadOnResume(t *testing.T) {
	ingest := chat.NewIngest(nil, chat.IngestOptions{})
	bus := &cuttingBus{fakeBus: newFakeBus(), hold: true}
	reader := chat.NewReader(ingest, bus, bus.locale, config.Default().Chat, nil)
	t.Cleanup(reader.Stop)
	reader.Start(true)

	ingest.Accept([]chat.Message{message(1), message(2)})
	reader.Notify()
	waitFor(t, "the first message to start", func() bool { return len(bus.chat()) == 1 })

	reader.Pause()
	time.Sleep(300 * time.Millisecond)
	reader.Resume()

	waitFor(t, "both messages to be read", func() bool { return len(bus.chat()) == 3 })
	said := bus.chat()
	if !strings.Contains(said[1], "pesan 1") || !strings.Contains(said[2], "pesan 2") {
		t.Errorf("after resuming, read %v; want pesan 1 again, then pesan 2", said[1:])
	}
}
