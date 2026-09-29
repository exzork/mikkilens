package chat

import (
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/exzork/mikkilens/packages/audio/speakable"
	"github.com/exzork/mikkilens/packages/core/config"
	"github.com/exzork/mikkilens/packages/core/i18n"
	"github.com/exzork/mikkilens/packages/core/intent"
)

// Playback is a cursor over the ingest buffer, never a tap on the connection.
//
// "Pause" stops speaking while messages keep arriving. "Resume" continues from
// where it stopped, oldest first, so nothing is skipped. "Skip to now" jumps
// the cursor forward and says how many were dropped, so the gap is never
// silent.

// minGap is the silence between one message and the next.
//
// It has to stay audibly longer than the pause inside a message, because the
// two are now doing different jobs. A message is read as "<name>, <what they
// said>" rather than "<name> says: <what they said>" -- the word was the same
// on every line and carried nothing -- so the comma after the name is what
// separates who from what, and this gap is what separates one person from the
// next. If the gap were the shorter of the two, a name would sound like the
// tail of the message before it.
//
// Half a second rather than the old fiftieth of one: fifty milliseconds is
// below what anybody hears as a break, which was survivable while the word
// "says" was doing the separating and is not survivable now.
const minGap = 500 * time.Millisecond

// Bus is the part of the speech bus the reader needs.
type Bus interface {
	SayChat(text string, paid bool, onSpoken func(bool))

	// PrepareChat says which message is likely to be read next, so its voice
	// can be rendered while the one before it is still being heard. It queues
	// nothing; the message is still said with SayChat when its turn comes.
	PrepareChat(text string, paid bool)

	Say(text string, priority intent.Priority)
	SayKey(key string, priority intent.Priority, args ...i18n.Args)
	Clear(priority intent.Priority) int
	InterruptCurrent()

	// SetChatHurry reads chat faster while it is behind. One is the rate she
	// configured; the bus holds the total at its own ceiling.
	SetChatHurry(hurry float32)
}

// Reader reads chat aloud, with a cursor she controls.
type Reader struct {
	mu       sync.Mutex
	ingest   *Ingest
	bus      Bus
	locale   *i18n.Locale
	settings config.Chat

	cursor     int
	playing    bool
	lastSpoken string
	onBacklog  func(count int)

	// lastCaughtUp is when skipping ahead was last announced, so a flood is
	// one sentence rather than one every few seconds.
	lastCaughtUp time.Time

	running bool
	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
}

// NewReader builds a reader over one ingest buffer.
func NewReader(ingest *Ingest, bus Bus, locale *i18n.Locale, settings config.Chat, onBacklog func(int)) *Reader {
	return &Reader{
		ingest: ingest, bus: bus, locale: locale,
		settings: settings, onBacklog: onBacklog,
	}
}

// Start begins reading.
//
// The cursor starts at the end: on connecting she wants what happens next, not
// an hour of history read at her.
func (r *Reader) Start(playing bool) {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return
	}
	r.cursor = r.ingest.Len()
	r.playing = playing
	r.running = true
	r.wake = make(chan struct{}, 1)
	r.stop = make(chan struct{})
	r.done = make(chan struct{})
	stop, done := r.stop, r.done
	r.mu.Unlock()

	go r.run(stop, done)
}

// Stop ends reading.
func (r *Reader) Stop() {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	r.running = false
	stop, done := r.stop, r.done
	r.mu.Unlock()

	close(stop)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

// SetConfig applies changed chat settings live.
func (r *Reader) SetConfig(settings config.Chat) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settings = settings
}

// SetLocale switches the language mid-run.
func (r *Reader) SetLocale(locale *i18n.Locale) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.locale = locale
}

// Notify tells the reader that new messages have landed.
func (r *Reader) Notify() {
	r.mu.Lock()
	wake := r.wake
	r.mu.Unlock()

	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	r.reportBacklog()
}

// Playing reports whether chat is being read.
func (r *Reader) Playing() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.playing
}

// Backlog is how many messages are waiting.
func (r *Reader) Backlog() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return max(0, r.ingest.Len()-r.cursor)
}

func (r *Reader) reportBacklog() {
	r.mu.Lock()
	callback := r.onBacklog
	r.mu.Unlock()
	if callback == nil {
		return
	}
	defer func() {
		if problem := recover(); problem != nil {
			slog.Error("backlog callback panicked", "panic", problem)
		}
	}()
	callback(r.Backlog())
}

// -- commands -----------------------------------------------------------------

// Pause stops reading. Messages keep arriving and keep their place.
func (r *Reader) Pause() bool {
	r.mu.Lock()
	if !r.playing {
		r.mu.Unlock()
		// A redundant pause still says something: silence here would read as
		// the command having been missed entirely.
		r.bus.SayKey("chat.already_paused", intent.PriorityResult)
		return false
	}
	r.playing = false
	r.mu.Unlock()

	// Cut off the sentence in progress rather than finishing it.
	r.bus.InterruptCurrent()
	r.bus.Clear(intent.PriorityChat)
	r.bus.Clear(intent.PriorityDonation)
	r.bus.SayKey("chat.paused", intent.PriorityResult)
	return true
}

// Resume starts reading again, from where it stopped.
func (r *Reader) Resume() bool {
	r.mu.Lock()
	if r.playing {
		r.mu.Unlock()
		r.bus.SayKey("chat.already_playing", intent.PriorityResult)
		return false
	}
	r.playing = true
	r.mu.Unlock()

	r.bus.SayKey("chat.resumed", intent.PriorityResult)
	r.Notify()
	return true
}

// SkipToNow jumps to the newest message, saying how many were skipped so the
// gap is never silent.
func (r *Reader) SkipToNow() int {
	r.mu.Lock()
	total := r.ingest.Len()
	skipped := max(0, total-r.cursor)
	r.cursor = total
	locale := r.locale
	r.mu.Unlock()

	r.bus.Clear(intent.PriorityChat)
	r.bus.Clear(intent.PriorityDonation)
	r.bus.InterruptCurrent()

	if skipped > 0 {
		r.bus.Say(locale.T("chat.skipped", i18n.Args{"count": skipped}), intent.PriorityResult)
	} else {
		r.bus.SayKey("chat.up_to_date", intent.PriorityResult)
	}
	r.reportBacklog()
	return skipped
}

// ReportBacklog says how far behind she is.
func (r *Reader) ReportBacklog() int {
	backlog := r.Backlog()
	if backlog == 0 {
		r.bus.SayKey("chat.up_to_date", intent.PriorityResult)
		return 0
	}

	r.mu.Lock()
	locale := r.locale
	r.mu.Unlock()

	r.bus.Say(locale.T("chat.behind", i18n.Args{
		"count": backlog, "minutes": r.backlogMinutes(),
	}), intent.PriorityResult)
	return backlog
}

func (r *Reader) backlogMinutes() int {
	pending := r.PendingMessages()
	if len(pending) == 0 {
		return 0
	}
	age := float64(time.Now().UnixNano())/1e9 - pending[0].ReceivedAt
	return max(1, int(age/60+0.5))
}

// PendingMessages is everything not yet read, which is what a summary is made
// from.
func (r *Reader) PendingMessages() []Message {
	r.mu.Lock()
	cursor := r.cursor
	r.mu.Unlock()
	pending, _ := r.ingest.From(cursor)
	return pending
}

// hurry reads chat faster the further behind it is.
//
// It is the gentler half of catching up and it happens first: speeding up
// clears a backlog without costing anybody their message, where skipping ahead
// throws messages away. So nothing changes while the backlog is small, the
// rate climbs as it fills, and only past the cap does catchUp start dropping.
func (r *Reader) hurry() {
	r.mu.Lock()
	limit := r.settings.MaxBacklog
	r.mu.Unlock()

	r.bus.SetChatHurry(hurryFor(r.Backlog(), limit))
}

// hurryFor is how much faster to read, given how many messages are waiting.
//
// Flat until half the cap, because a couple of messages in hand is the
// ordinary state of a busy chat and is not worth changing her voice over.
// From there it climbs to the ceiling at the cap, so the fastest reading and
// the first dropped message arrive together rather than the rate jumping at
// the moment messages start going missing.
func hurryFor(backlog, limit int) float32 {
	if limit <= 0 {
		// Catching up is switched off, so nothing is ever dropped -- which
		// makes reading faster the only way back. The numbers below stand in
		// for a cap nobody set.
		limit = 20
	}
	from := max(1, limit/2)
	if backlog <= from {
		return 1
	}
	if backlog >= limit {
		return maxHurry
	}
	return 1 + (maxHurry-1)*float32(backlog-from)/float32(limit-from)
}

// maxHurry is the most the reading is sped up by.
//
// The same number as the bus's own ceiling rather than a smaller one, because
// this is a multiplier on the rate she configured: at +0% the two agree, and at
// a faster configured rate the bus is what holds the total down. A lower number
// here would mean somebody reading chat at its ordinary pace could never reach
// the ceiling at all.
const maxHurry = 1.8

// catchUpEvery is the least time between two "skipped ahead" sentences.
//
// The skipping itself is not rate limited -- falling behind again is answered
// again, at once -- only saying so is. A stream that floods for a minute would
// otherwise spend that minute announcing that it is skipping, which is both the
// noise she was trying to get away from and time not spent reading chat.
const catchUpEvery = 30 * time.Second

// catchUp drops the oldest messages once the reading has fallen too far behind.
//
// Chat arrives in bursts and is read one message at a time, so a busy minute
// leaves the reading minutes behind: she hears, at length, what was said before
// the thing everyone is talking about now, and answers it live. The cure is the
// one she already has by voice -- skip to now -- applied without her having to
// notice and ask for it.
//
// Only ordinary messages go. A super chat, a membership or a gift is somebody
// spending money to be heard, and those are left in the buffer to be read next,
// however far behind the reading is.
func (r *Reader) catchUp() {
	r.mu.Lock()
	r.keepCursorHeldLocked()
	limit, locale, cursor := r.settings.MaxBacklog, r.locale, r.cursor
	r.mu.Unlock()
	if limit <= 0 {
		return
	}

	pending, _ := r.ingest.From(cursor)
	excess := len(pending) - limit
	if excess <= 0 {
		return
	}

	// Backwards, because removing a message shifts everything after it: taken
	// from the end of the skipped run, the indexes in front of it still stand.
	dropped := 0
	for offset := excess - 1; offset >= 0; offset-- {
		if pending[offset].IsEvent() {
			continue
		}
		r.ingest.Remove(cursor + offset)
		dropped++
	}
	if dropped == 0 {
		return
	}

	r.mu.Lock()
	announce := time.Since(r.lastCaughtUp) >= catchUpEvery
	if announce {
		r.lastCaughtUp = time.Now()
	}
	r.mu.Unlock()

	slog.Info("skipped ahead to catch up with chat", "dropped", dropped, "limit", limit)
	if announce {
		r.bus.Say(locale.T("chat.caught_up", i18n.Args{"count": dropped}), intent.PriorityResult)
	}
	r.reportBacklog()
}

// -- filtering ----------------------------------------------------------------

func (r *Reader) shouldRead(message Message) bool {
	r.mu.Lock()
	settings := r.settings
	lastSpoken := r.lastSpoken
	r.mu.Unlock()

	// Past the message that says "and the others", the rest of a bulk gift is
	// dropped: the count has been given once already.
	if message.IsGiftReceived && settings.MaxGiftRecipients > 0 &&
		message.GiftIndex > settings.MaxGiftRecipients+1 &&
		message.GiftTotal > settings.MaxGiftRecipients {
		return false
	}
	for _, muted := range settings.MutedUsers {
		if strings.EqualFold(muted, message.Author) {
			return false
		}
	}
	// Exempting every event, not just super chats: a membership carries no
	// words of its own, so the emote-only filter silenced all of them.
	if settings.SkipEmoteOnly && message.IsEmoteOnly() && !message.IsEvent() {
		return false
	}
	if settings.CollapseDuplicates && message.Text != "" &&
		strings.TrimSpace(message.Text) == lastSpoken && !message.IsEvent() {
		return false
	}
	return true
}

// giftOverflow decides what to do with one recipient of a bulk gift.
//
// It reports how many are being folded away, and whether this message is the
// one that says so. Everything past that is dropped by shouldRead: the count
// has already been given, and repeating it fifty times would be worse than
// reading the names.
//
// A batch whose giving message was never seen has no index and no total, so
// nothing is folded and every recipient is read -- the same as before the cap
// existed, which is the safe way to be wrong.
func giftOverflow(message Message, settings config.Chat) (remaining int, folded bool) {
	cap := settings.MaxGiftRecipients
	if cap <= 0 || message.GiftIndex <= cap {
		return 0, false
	}
	if message.GiftTotal <= cap {
		return 0, false
	}
	return message.GiftTotal - cap, message.GiftIndex == cap+1
}

// Render turns a message into the sentence that gets spoken.
func (r *Reader) Render(message Message) string {
	r.mu.Lock()
	settings, locale := r.settings, r.locale
	r.mu.Unlock()

	// Written for a voice rather than for eyes: the handle as a name that can
	// be said, and the message with its shorthand and laughter written out.
	// See speakable.Name and speakable.Chat for what that means and why.
	text := speakable.Chat(trimTo(message.Text, settings.MaxMessageChars), locale.Language)
	message.Author = speakable.Name(message.Author)
	if message.GifterName != "" {
		message.GifterName = speakable.Name(message.GifterName)
	}
	switch {
	case message.IsSuperchat:
		return locale.T("chat.superchat", i18n.Args{
			"author": message.Author, "amount": message.Amount, "text": text,
		})

	case message.IsGift:
		// How many is the whole point: one is a kindness and fifty is an
		// event. The level is named when YouTube says which one it was.
		count := max(1, message.GiftCount)
		if message.GiftLevel != "" {
			return locale.T("chat.gift_level", i18n.Args{
				"author": message.Author, "count": count, "level": message.GiftLevel,
			})
		}
		return locale.T("chat.gift", i18n.Args{"author": message.Author, "count": count})

	case message.IsGiftReceived:
		// One past the cap stands in for the whole rest of the batch, so a
		// fifty-gift drop is a few names and a number rather than four minutes
		// of names.
		if remaining, folded := giftOverflow(message, settings); folded {
			return locale.T("chat.gift_others", i18n.Args{"count": remaining})
		}
		// Naming the giver is the point of reading these at all. When the
		// giving message was never seen -- connecting halfway through a batch
		// -- it says the rest rather than thanking nobody.
		if message.GifterName == "" {
			return locale.T("chat.gift_received_unknown", i18n.Args{"author": message.Author})
		}
		return locale.T("chat.gift_received", i18n.Args{
			"author": message.Author, "gifter": message.GifterName,
		})

	case message.IsMember:
		// A milestone says how long they have kept it, which is the thing
		// worth acknowledging; a new membership says which tier they chose.
		// Both fall back to the plain sentence when YouTube omits the detail,
		// which it does on some channels.
		switch {
		case message.MemberMonths > 0 && message.MemberLevel != "":
			return locale.T("chat.member_months_level", i18n.Args{
				"author": message.Author, "months": message.MemberMonths,
				"level": message.MemberLevel, "text": text,
			})
		case message.MemberMonths > 0:
			return locale.T("chat.member_months", i18n.Args{
				"author": message.Author, "months": message.MemberMonths, "text": text,
			})
		case message.MemberLevel != "" && message.IsMemberUpped:
			return locale.T("chat.member_upgraded", i18n.Args{
				"author": message.Author, "level": message.MemberLevel,
			})
		case message.MemberLevel != "":
			return locale.T("chat.member_level", i18n.Args{
				"author": message.Author, "level": message.MemberLevel,
			})
		}
		return locale.T("chat.member", i18n.Args{"author": message.Author})
	default:
		return locale.T("chat.message", i18n.Args{"author": message.Author, "text": text})
	}
}

// -- worker -------------------------------------------------------------------

// taken is a message the reader has moved past, and where it came from, so it
// can be given back if it is never heard.
type taken struct {
	message Message
	at      int
	jumped  bool
}

// next takes the message to read, preferring super chats when configured.
func (r *Reader) next() (taken, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	message, offset, jumped, ok := r.upcomingLocked()
	if !ok {
		return taken{}, false
	}
	at := r.cursor + offset
	if jumped {
		// Pull it out of the queue without disturbing the rest, so the
		// ordinary messages behind it keep their place.
		r.ingest.Remove(at)
		return taken{message, at, true}, true
	}
	r.cursor++
	return taken{message, at, false}, true
}

// giveBack puts a message the reading was paused in the middle of back in
// front of the cursor, so resuming starts with it.
//
// Before this, the cursor had already moved past it when the pause cut it off,
// so the one message she paused on was never read -- resuming carried on from
// the one after.
func (r *Reader) giveBack(message taken) {
	r.mu.Lock()
	defer r.mu.Unlock()

	switch {
	case message.jumped:
		r.ingest.Insert(r.cursor, message.message)
	case r.cursor == message.at+1:
		r.cursor = message.at
	default:
		// The cursor has moved on since -- skipped to now -- and this message
		// went with everything else.
		return
	}
	// Otherwise collapsing duplicates would take it for a repeat of itself.
	r.lastSpoken = ""
}

// pauseSettle is how long a message cut off by a pause is given to report
// back. It is normally a few milliseconds; a line still being rendered when the
// pause came reports once the voice has finished with it.
const pauseSettle = 5 * time.Second

// upcomingLocked finds the message next would take, without taking it: where
// it sits past the cursor, and whether it was chosen out of order because it
// is a super chat.
func (r *Reader) upcomingLocked() (message Message, offset int, jumped, ok bool) {
	r.keepCursorHeldLocked()
	pending, total := r.ingest.From(r.cursor)
	if r.cursor >= total || len(pending) == 0 {
		return Message{}, 0, false, false
	}
	if r.settings.ReadSuperchatsFirst {
		for offset, message := range pending {
			if message.IsSuperchat {
				return message, offset, true, true
			}
		}
	}
	return pending[0], 0, false, true
}

// keepCursorHeldLocked moves the cursor up to the oldest message the buffer
// still holds. Only a reader left paused through two thousand messages ever
// falls that far behind, and the indexes it would work from past that point
// belong to messages that are gone.
func (r *Reader) keepCursorHeldLocked() {
	r.cursor = max(r.cursor, r.ingest.Oldest())
}

// prepareNext tells the bus which message will most likely be read after the
// one being read now, and reports whether there was one to tell it about.
//
// Only a guess: a super chat can arrive in front of it, catching up can drop
// it, a pause can come first. Nothing moves the cursor here, so a wrong guess
// costs a rendering the bus throws away and never a message.
func (r *Reader) prepareNext() bool {
	r.mu.Lock()
	message, _, _, ok := r.upcomingLocked()
	r.mu.Unlock()

	if !ok || !r.shouldRead(message) {
		return false
	}
	r.bus.PrepareChat(r.Render(message), message.IsPaid())
	return true
}

func (r *Reader) run(stop <-chan struct{}, done chan struct{}) {
	defer close(done)

	r.mu.Lock()
	wake := r.wake
	r.mu.Unlock()

	idle := time.NewTicker(250 * time.Millisecond)
	defer idle.Stop()

	for {
		select {
		case <-stop:
			return
		default:
		}

		if !r.Playing() {
			select {
			case <-stop:
				return
			case <-wake:
			case <-idle.C:
			}
			continue
		}

		// Before taking the next one: the point is to read what is current,
		// which means deciding how fast to read and what to skip before
		// choosing what to read.
		r.hurry()
		r.catchUp()

		took, ok := r.next()
		if !ok {
			select {
			case <-stop:
				return
			case <-wake:
			case <-idle.C:
			}
			continue
		}
		message := took.message
		if !r.shouldRead(message) {
			continue
		}

		spoken := make(chan struct{})
		var once sync.Once
		var heard atomic.Bool
		r.bus.SayChat(r.Render(message), message.IsPaid(), func(completed bool) {
			// Recorded only once it has actually been heard. An interrupted
			// message is re-read rather than lost, so marking it read when it
			// was merely queued would drop it if MikkiLens closed in between.
			if completed {
				heard.Store(true)
				r.ingest.ReadCursorFor().Record(message)
			}
			once.Do(func() { close(spoken) })
		})

		r.mu.Lock()
		r.lastSpoken = strings.TrimSpace(message.Text)
		r.mu.Unlock()
		r.reportBacklog()

		// Wait for it to finish, so messages cannot pile up faster than they
		// can be heard, but stay responsive to a pause. The next one is
		// rendered meanwhile, if it has arrived by then.
		if r.waitSpoken(spoken, stop) {
			return
		}
		if !r.Playing() && !heard.Load() {
			// Paused while this one was being read. Wait for the bus to say
			// how it ended, and give it back if it was cut off.
			select {
			case <-spoken:
			case <-stop:
				return
			case <-time.After(pauseSettle):
			}
			if !heard.Load() {
				r.giveBack(took)
			}
			continue
		}
		time.Sleep(minGap)
	}
}

// waitSpoken blocks until the message has been read, the reader is paused, or
// the reader stops. It reports whether the reader is shutting down.
//
// It also tells the bus what comes next, as soon as there is something: at
// once if the next message is already waiting, or on the first tick after it
// arrives if it was said while this one was being read.
func (r *Reader) waitSpoken(spoken <-chan struct{}, stop <-chan struct{}) bool {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	prepared := r.prepareNext()
	for {
		select {
		case <-spoken:
			return false
		case <-stop:
			return true
		case <-ticker.C:
			if !r.Playing() {
				return false
			}
			if !prepared {
				prepared = r.prepareNext()
			}
		}
	}
}
