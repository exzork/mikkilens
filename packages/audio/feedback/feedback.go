// Package feedback is the speech bus: one priority queue that owns the output
// device.
//
// Every subsystem speaks through here, which is what makes audible
// confirmation structural rather than something each feature has to remember.
// The priority ordering encodes one rule -- an error must never wait behind
// forty queued chat messages -- and interrupted speech is put back on the
// queue rather than dropped, so preemption never silently loses a message.
//
// The tiers, in the order they are heard: the app's own voice (errors, open
// questions, command results), then donations, then the chat backlog.
package feedback

import (
	"container/heap"
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/exzork/mikkilens/packages/audio/devices"
	"github.com/exzork/mikkilens/packages/audio/earcons"
	"github.com/exzork/mikkilens/packages/audio/tts"
	"github.com/exzork/mikkilens/packages/core/config"
	"github.com/exzork/mikkilens/packages/core/i18n"
	"github.com/exzork/mikkilens/packages/core/intent"
)

// Priority is re-exported from intent so callers only import one of them. Lower
// values win and preempt everything above them.
type Priority = intent.Priority

const (
	Error    = intent.PriorityError
	Confirm  = intent.PriorityConfirm
	Result   = intent.PriorityResult
	Donation = intent.PriorityDonation
	Chat     = intent.PriorityChat
)

// Utterance is one thing waiting to be said.
type Utterance struct {
	Text     string
	Priority Priority
	Earcon   string
	Voice    string // empty means chosen from the priority and config
	Rate     string

	// Engine overrides the configured voice engine for this one utterance.
	// The settings page sends it so the sample button reads in the engine
	// just picked from the dropdown rather than the one last saved -- hearing
	// the old voice is indistinguishable from the dropdown doing nothing.
	Engine string

	// Volume is 0 to 100, and nil means the configured speech volume. A
	// pointer because zero is a volume she can choose -- chat turned all the
	// way down is a real setting, and it must not read as "unset".
	Volume *int

	// RequeueIfInterrupted puts the utterance back at its original place in the
	// queue when something preempts it. Chat sets it, so being cut off by an
	// error means the message is re-read rather than lost.
	RequeueIfInterrupted bool

	// ThroughHold lets this be spoken while the donation hold is on.
	//
	// The donation being announced sets it, and only it. The hold exists so
	// that nothing talks over an alert; the voice reading that alert out is
	// not something to protect the alert from, and holding it would leave the
	// donation announced after it had left the screen.
	ThroughHold bool

	// Group names a burst of utterances that belong together, so they can be
	// called off as one.
	//
	// Reading five search results is seven utterances, and the moment she
	// picks one the other six are wrong -- she is not waiting to hear options
	// four and five over the song she just started. Cancelling by priority
	// would take unrelated answers with it; this takes exactly the burst that
	// has been overtaken.
	Group string

	// OnSpoken reports whether the utterance finished. The chat reader waits on
	// it so messages cannot pile up faster than they can be heard.
	OnSpoken func(completed bool)

	created time.Time
}

// At is a volume for one utterance, for the callers that read chat and
// donations at a level of their own.
func At(volume int) *int { return &volume }

// Spoken is one line of the log page in the settings app.
type Spoken struct {
	Text      string  `json:"text"`
	Priority  string  `json:"priority"`
	Completed bool    `json:"completed"`
	At        float64 `json:"at"`
}

// Player is the part of the speaker the bus needs. Narrowing it to this is
// what lets the queue logic be tested without any audio hardware.
type Player interface {
	Play(tts.Audio) (bool, error)
	Stop()
	SetDevice(*devices.Device)
}

// Synthesizer turns text into audio. Swappable for the same reason.
type Synthesizer func(ctx context.Context, text string, options tts.Options) (tts.Audio, error)

const historyLimit = 200

// Bus serializes all speech onto one device, with preemption.
type Bus struct {
	mu         sync.Mutex
	cond       *sync.Cond
	queue      utteranceHeap
	counter    int
	current    *Utterance
	chatHeld   time.Time
	chatMuted  bool
	chatHurry  float32 // 1 is the configured rate; see SetChatHurry
	running    bool
	idle       chan struct{}
	history    []Spoken
	worker     sync.WaitGroup
	stopping   chan struct{}
	settings   config.Config
	locale     *i18n.Locale
	player     Player
	synthesize Synthesizer

	// calledOff counts how many times each group has been cleared.
	//
	// Stopping the player cannot cut off an utterance that is still being
	// synthesized: it is told to stop before it has started, and starting
	// clears that. A second of synthesis is exactly the window she picks a
	// song in, so the count is taken when an utterance leaves the queue and
	// checked again before it is played -- a group cleared in between means
	// this one is no longer wanted.
	calledOff map[string]int

	// cleared counts how many times each priority has been cleared, for the
	// same reason: an utterance being spoken when its tier is cleared is cut
	// off, and the worker must not then put it back on the queue the clearing
	// just emptied. Pausing chat did exactly that -- the line being read was
	// requeued a moment after the clear, and read out during the pause.
	cleared map[Priority]int

	// onSpeaking is told when the speakers start and stop carrying speech, so
	// the wake word can be switched off while MikkiLens is talking: her name is
	// the trigger, and it comes back through the microphone like anyone else
	// saying it.
	onSpeaking func(bool)

	// synthesizing is whether the worker is rendering right now, and upcoming
	// is a chat message waiting for it to finish so its own rendering can
	// start. ahead is that rendering once it has started. See PrepareChat.
	synthesizing bool
	upcoming     *Utterance
	ahead        *rendering
}

// rendering is one utterance being synthesized ahead of being asked for.
type rendering struct {
	text    string
	options tts.Options
	cancel  context.CancelFunc

	done  chan struct{} // closed once audio and err are set
	audio tts.Audio
	err   error
}

// OnSpeaking installs the hook. Nil removes it.
func (b *Bus) OnSpeaking(hook func(bool)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onSpeaking = hook
}

// speakingHook reads it back under the lock.
func (b *Bus) speakingHook() func(bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.onSpeaking
}

// New builds a bus around one output device.
func New(settings config.Config, locale *i18n.Locale, device *devices.Device) *Bus {
	return NewWith(settings, locale, tts.NewSpeaker(device), tts.Synthesize)
}

// NewWith builds a bus with an explicit player and synthesizer, which is how
// the tests get instant, silent speech.
func NewWith(settings config.Config, locale *i18n.Locale, player Player, synthesize Synthesizer) *Bus {
	bus := &Bus{
		settings:   settings,
		locale:     locale,
		player:     player,
		synthesize: synthesize,
		idle:       make(chan struct{}),
		stopping:   make(chan struct{}),
	}
	bus.cond = sync.NewCond(&bus.mu)
	close(bus.idle) // an empty bus starts out idle
	return bus
}

// -- lifecycle ----------------------------------------------------------------

// Start begins speaking whatever is queued.
func (b *Bus) Start() {
	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
		return
	}
	b.running = true
	b.stopping = make(chan struct{})
	b.mu.Unlock()

	b.worker.Add(1)
	go b.run()
}

// Stop drops the queue and shuts the worker down.
func (b *Bus) Stop() {
	b.mu.Lock()
	if !b.running {
		b.mu.Unlock()
		return
	}
	b.running = false
	b.queue = nil
	b.upcoming = nil
	if b.ahead != nil {
		b.ahead.cancel()
		b.ahead = nil
	}
	close(b.stopping)
	b.markIdleLocked()
	b.cond.Broadcast()
	b.mu.Unlock()

	b.player.Stop()
	b.worker.Wait()
}

// SetDevice changes where the voice comes out.
func (b *Bus) SetDevice(device *devices.Device) { b.player.SetDevice(device) }

// SetConfig applies changed settings without a restart.
func (b *Bus) SetConfig(settings config.Config) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.settings = settings
}

// Config is the settings currently in force.
func (b *Bus) Config() config.Config {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.settings
}

// SetLocale switches the language mid-run.
func (b *Bus) SetLocale(locale *i18n.Locale) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.locale = locale
}

// Locale is the language currently in use.
func (b *Bus) Locale() *i18n.Locale {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.locale
}

// -- queueing -----------------------------------------------------------------

// Say queues something to be said and returns immediately.
func (b *Bus) Say(text string, priority Priority) {
	b.Enqueue(Utterance{Text: text, Priority: priority})
}

// SayEarcon queues speech behind a tone.
func (b *Bus) SayEarcon(text string, priority Priority, earcon string) {
	b.Enqueue(Utterance{Text: text, Priority: priority, Earcon: earcon})
}

// SayKey queues a locale key. This is the normal way to say anything fixed.
func (b *Bus) SayKey(key string, priority Priority, args ...i18n.Args) {
	b.Enqueue(Utterance{
		Text:     b.Locale().T(key, args...),
		Priority: priority,
		Earcon:   defaultEarcon(priority),
	})
}

// SayKeyReplacing queues a locale key in a group, first dropping anything from
// that group still waiting or being said. It is for status that only matters
// as of now, where an older line not yet heard is no longer true. A line that
// replaces another skips its tone, so a status that keeps changing is not a
// tone every time it does.
func (b *Bus) SayKeyReplacing(group, key string, priority Priority, args ...i18n.Args) {
	earcon := defaultEarcon(priority)
	if b.ClearGroup(group) > 0 {
		earcon = ""
	}
	b.Enqueue(Utterance{
		Text:     b.Locale().T(key, args...),
		Priority: priority,
		Earcon:   earcon,
		Group:    group,
	})
}

// Error queues a locale key at the highest priority, so it preempts whatever
// is being said.
func (b *Bus) Error(key string, args ...i18n.Args) {
	b.Enqueue(Utterance{
		Text:     b.Locale().T(key, args...),
		Priority: Error,
		Earcon:   "error",
	})
}

// SayDonation queues something someone paid to have read.
//
// It sits above chat and below the app's own voice: a donation preempts the
// chat backlog, so it is heard while it is still current rather than twenty
// messages later, but it never talks over an error or an open question.
//
// Like chat, it is re-read rather than lost when something preempts it --
// more so, since dropping a message someone paid for is the one failure here
// that costs the streamer something.
func (b *Bus) SayDonation(text string, onSpoken func(bool)) {
	settings, locale := b.Config(), b.Locale()
	b.Enqueue(Utterance{
		Text:                 text,
		Priority:             Donation,
		Earcon:               "donation",
		ThroughHold:          true,
		Voice:                settings.VoiceForDonation(locale.DefaultVoice()),
		Rate:                 settings.Speech.DonationRate,
		Volume:               At(settings.Speech.DonationVolume),
		RequeueIfInterrupted: true,
		OnSpoken:             onSpoken,
	})
}

// SayChat queues a chat message. Interrupted messages are re-read, not lost.
//
// Ordinary messages get no tone. One beep is an acknowledgement; a beep before
// every message for an hour is a metronome, and it doubles the time chat takes
// to get through. The voice already says who is speaking, which is the part
// that actually needed marking.
//
// Super chats keep theirs. They are rare, and someone paying to be heard is
// worth distinguishing from the stream of ordinary messages.
func (b *Bus) SayChat(text string, paid bool, onSpoken func(bool)) {
	b.Enqueue(b.chatUtterance(text, paid, onSpoken))
}

// chatUtterance is what SayChat queues, built apart from queueing it so that
// PrepareChat renders exactly the same thing.
func (b *Bus) chatUtterance(text string, paid bool, onSpoken func(bool)) Utterance {
	settings, locale := b.Config(), b.Locale()

	priority, earcon := Chat, ""
	if paid {
		// The same tier a Tako or Trakteer alert holds chat for, because it is
		// the same thing: somebody paid, and it is worth hearing while it is
		// still current rather than twenty messages later.
		//
		// The voice stays the chat voice. It is still chat, still her audience
		// talking, and the tone is what marks it out.
		priority, earcon = Donation, "superchat"
	}

	return Utterance{
		Text:                 text,
		Priority:             priority,
		Earcon:               earcon,
		Voice:                settings.VoiceForChat(locale.DefaultVoice()),
		Rate:                 b.chatRate(settings.Speech.ChatRate),
		Volume:               At(settings.Speech.ChatVolume),
		RequeueIfInterrupted: true,
		OnSpoken:             onSpoken,
	}
}

// PrepareChat renders the chat message the reader expects to read next, while
// the one before it is still being heard.
//
// Chat is read one message at a time, and until now each one was rendered
// only once the one before it had finished: the whole of the voice's work was
// heard as silence between two people. OmniVoice on a card that is also
// running a game and an encoder takes a second or more for a line, which is
// longer than the gap itself. Rendering the next line while this one plays
// puts that second where nobody hears it.
//
// It is a hint, not a promise, and nothing is queued by it. The reader still
// says the message with SayChat when its turn comes; if the text matches, the
// audio is already there. If it does not -- the message was skipped, muted,
// or overtaken by a super chat -- the rendering is thrown away and the only
// cost was work the card did while the voice was talking anyway.
//
// One message of lookahead and no more. A second would be a second render
// competing with the first for the same card, and chat that moves on makes
// every message after the next one a guess.
func (b *Bus) PrepareChat(text string, paid bool) {
	utterance := b.chatUtterance(text, paid, nil)
	if trimmed := trimSpace(utterance.Text); trimmed == "" {
		return
	} else {
		utterance.Text = trimmed
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.running {
		return
	}
	if b.ahead != nil && b.ahead.text == unmention(utterance.Text) {
		return // already under way
	}
	if b.synthesizing || len(b.queue) > 0 {
		// Waits for the worker to render what is in front of it. Starting now
		// would have the two take turns on the same card, and delay the line
		// that is about to be heard for the sake of one that is not. The
		// reader asks the moment it has queued a line, which is usually before
		// the worker has even picked that line up -- so something still queued
		// counts as busy too.
		b.upcoming = &utterance
		return
	}
	b.startAheadLocked(utterance)
}

// startAheadLocked begins rendering one utterance in the background,
// replacing any rendering already under way.
func (b *Bus) startAheadLocked(utterance Utterance) {
	if b.ahead != nil {
		b.ahead.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), synthesisTimeout)
	started := &rendering{
		text:    unmention(utterance.Text),
		options: optionsFor(utterance, b.settings, b.locale),
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	b.ahead = started

	go func() {
		defer cancel()
		started.audio, started.err = b.synthesize(ctx, started.text, started.options)
		close(started.done)
	}()
}

// takeAhead hands over the rendering made ahead of time for this text, or nil
// when there is none that fits. A rendering that does not fit is cancelled:
// whatever it was for is not what is being said next.
func (b *Bus) takeAhead(text string, options tts.Options) *rendering {
	b.mu.Lock()
	prepared := b.ahead
	b.ahead = nil
	b.mu.Unlock()

	if prepared == nil {
		return nil
	}
	if prepared.text != text || !sameRendering(prepared.options, options) {
		select {
		case <-prepared.done:
			// Finished, so keeping it costs nothing, and the line it is for
			// may well come next anyway -- an error said in between a chat
			// line and the next is not a reason to render the next one twice.
			b.mu.Lock()
			if b.ahead == nil {
				b.ahead = prepared
			}
			b.mu.Unlock()
		default:
			// Still running, and in the way of what is wanted now.
			prepared.cancel()
		}
		return nil
	}
	return prepared
}

// sameRendering reports whether audio rendered with one set of options can be
// played for another.
//
// The rate is left out. Chat is hurried by how far behind it is, which moves a
// few percent with every message that arrives, so it is almost never the same
// between the moment a line is prepared and the moment it is read. Hearing one
// line at the rate chosen a message earlier is not something anybody can
// notice; rendering it again from the start because of that would throw away
// the whole reason for preparing it.
func sameRendering(prepared, wanted tts.Options) bool {
	prepared.Rate, wanted.Rate = "", ""
	return prepared == wanted
}

// Enqueue adds an utterance, preempting anything less important that is
// already being spoken.
func (b *Bus) Enqueue(utterance Utterance) {
	if trimmed := trimSpace(utterance.Text); trimmed == "" {
		slog.Warn("refusing to queue empty speech", "priority", utterance.Priority.String())
		return
	} else {
		utterance.Text = trimmed
	}
	utterance.created = time.Now()

	if utterance.Earcon != "" {
		b.Earcon(utterance.Earcon)
	}

	b.mu.Lock()
	b.counter++
	heap.Push(&b.queue, queued{
		priority: int(utterance.Priority),
		sequence: b.counter,
		what:     utterance,
	})
	b.markBusyLocked()
	preempt := b.current != nil && utterance.Priority < b.current.Priority
	b.cond.Signal()
	b.mu.Unlock()

	if preempt {
		b.player.Stop()
	}
}

// Earcon plays a tone immediately, bypassing the queue entirely.
//
// This is the whole point of earcons: the acknowledgement lands the instant the
// hotkey is pressed, about a second before any synthesized voice could, and it
// plays over whatever is already being said.
func (b *Bus) Earcon(name string) {
	settings := b.Config()
	wave, err := earcons.Render(name, float64(settings.Speech.EarconVolume)/100)
	if err != nil {
		slog.Error("unknown earcon", "name", name, "error", err)
		return
	}
	device := b.currentDevice()
	go func() {
		if _, err := devices.Play(device, wave, earcons.SampleRate, 1, nil); err == nil {
			return
		} else if settings.Speech.OutputDevice == "" {
			slog.Warn("could not play an earcon", "name", name, "error", err)
			return
		}

		// A headset that dropped and came back leaves the endpoint resolved at
		// startup invalid, and every tone after that was lost to a line in the
		// log -- the acknowledgement she works by, gone until a restart. So
		// resolve the configured device again and try once. The speaker is told
		// the new one too, because the voice was about to fail the same way.
		fresh, resolveErr := devices.Resolve(settings.Speech.OutputDevice, devices.Output)
		if resolveErr != nil {
			slog.Warn("could not play an earcon", "name", name, "error", err)
			return
		}
		b.SetDevice(fresh)
		if _, err := devices.Play(fresh, wave, earcons.SampleRate, 1, nil); err != nil {
			slog.Warn("could not play an earcon", "name", name, "error", err)
		}
	}()
}

func (b *Bus) currentDevice() *devices.Device {
	if speaker, ok := b.player.(*tts.Speaker); ok {
		return speaker.Device()
	}
	return nil
}

// -- queue control ------------------------------------------------------------

// Clear drops everything pending at one priority and reports how many went.
//
// "Skip to now" uses it to throw away the chat backlog without touching a
// confirmation prompt that is still waiting for an answer.
func (b *Bus) Clear(priority Priority) int {
	b.mu.Lock()
	var dropped []Utterance
	kept := b.queue[:0]
	for _, entry := range b.queue {
		if entry.priority != int(priority) {
			kept = append(kept, entry)
		} else {
			dropped = append(dropped, entry.what)
		}
	}
	b.queue = kept
	heap.Init(&b.queue)

	if b.cleared == nil {
		b.cleared = map[Priority]int{}
	}
	b.cleared[priority]++

	if len(b.queue) == 0 && b.current == nil {
		b.markIdleLocked()
	}
	b.cond.Broadcast()
	b.mu.Unlock()

	b.notifyDropped(dropped)
	return len(dropped)
}

// notifyDropped tells whoever was waiting on each utterance that it will not
// be heard.
//
// The chat reader waits on every line it queues. A line dropped from the queue
// without a word used to leave it waiting for good, still "reading" chat and
// saying nothing, until she signed in again.
func (b *Bus) notifyDropped(dropped []Utterance) {
	for _, utterance := range dropped {
		if utterance.OnSpoken != nil {
			b.notify(utterance, false)
		}
	}
}

// ClearGroup drops everything pending in one group and cuts off the member
// being spoken right now. It reports how many were dropped.
//
// The interruption is the point rather than a side effect. She presses 2 while
// result three is being read, and what has to happen is that the voice stops
// mid-word and the song starts -- not that she listens to the rest of a list
// she has already chosen from.
//
// Nothing is requeued: these are called off, not postponed, and a group member
// sets no requeue flag precisely so that being cut off here is final.
func (b *Bus) ClearGroup(group string) int {
	if group == "" {
		return 0
	}

	b.mu.Lock()
	var dropped []Utterance
	kept := b.queue[:0]
	for _, entry := range b.queue {
		if entry.what.Group != group {
			kept = append(kept, entry)
		} else {
			dropped = append(dropped, entry.what)
		}
	}
	b.queue = kept
	heap.Init(&b.queue)

	if b.calledOff == nil {
		b.calledOff = map[string]int{}
	}
	b.calledOff[group]++

	interrupt := b.current != nil && b.current.Group == group
	if len(b.queue) == 0 && b.current == nil {
		b.markIdleLocked()
	}
	b.cond.Broadcast()
	b.mu.Unlock()

	if interrupt {
		b.player.Stop()
	}
	b.notifyDropped(dropped)
	return len(dropped)
}

// PendingGroup reports whether anything from one group is still queued or
// being spoken.
//
// What "the list has finished being read" means, asked once per line as each
// one ends: the last of them to find nothing left behind it is the one that
// gives the music back.
func (b *Bus) PendingGroup(group string) bool {
	if group == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.current != nil && b.current.Group == group {
		return true
	}
	for _, entry := range b.queue {
		if entry.what.Group == group {
			return true
		}
	}
	return false
}

// SpeakingGroup is the group of the utterance being spoken, or "" for none.
//
// The key that picks a song asks this: cancelling costs nothing when the
// reading has already finished, but knowing whether it was still going is what
// decides whether she is cut off mid-sentence or simply answered.
func (b *Bus) SpeakingGroup() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current == nil {
		return ""
	}
	return b.current.Group
}

// SpeakingText is the text of the utterance being spoken, or "" for none.
//
// The wake word asks this. Her name is the trigger, so the only speech that
// can set the detector off is speech that says her name -- and that is
// something this knows and can be asked, rather than something to be assumed
// of everything MikkiLens ever says.
func (b *Bus) SpeakingText() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current == nil {
		return ""
	}
	return b.current.Text
}

// ClearAll drops everything pending.
func (b *Bus) ClearAll() int {
	b.mu.Lock()
	dropped := make([]Utterance, 0, len(b.queue))
	for _, entry := range b.queue {
		dropped = append(dropped, entry.what)
	}
	b.queue = nil
	if b.cleared == nil {
		b.cleared = map[Priority]int{}
	}
	for _, priority := range []Priority{Error, Confirm, Result, Donation, Chat} {
		b.cleared[priority]++
	}
	if b.current == nil {
		b.markIdleLocked()
	}
	b.cond.Broadcast()
	b.mu.Unlock()

	b.notifyDropped(dropped)
	return len(dropped)
}

// InterruptCurrent cuts off whatever is being said right now.
func (b *Bus) InterruptCurrent() { b.player.Stop() }

// -- the mute -----------------------------------------------------------------

// SetChatMuted holds chat back until it is turned off again, and cuts off a
// message being read right now.
//
// Held, not dropped, and that is the whole design. Something happens in the
// room -- a guest arrives, someone speaks to her, a song starts -- and what
// she needs is for the voice in her ear to stop this second. What she does not
// need is to have paid for that with the twenty messages that arrived while it
// was quiet. Muting silences; unmuting reads the backlog, oldest first, exactly
// as pausing the reader does.
//
// It is deliberately not the donation hold with a long deadline. The hold is a
// few seconds of getting out of an alert's way and it expires on its own; this
// stays until she says otherwise, and the two have to be able to be true at
// once without either cancelling the other.
//
// Only chat and the paid tier are muted. An error, a confirmation, or an answer
// she asked for still speaks straight through -- those are about her, not about
// the stream, and a mute that swallowed "OBS is not responding" would be a way
// to go off the air quietly.
func (b *Bus) SetChatMuted(muted bool) {
	b.mu.Lock()
	if b.chatMuted == muted {
		b.mu.Unlock()
		return
	}
	b.chatMuted = muted
	// Requeued by the worker and then kept there by the gate, so this
	// interrupts the message rather than losing it.
	interrupt := muted && b.current != nil && heldByHold(*b.current)
	b.cond.Broadcast()
	b.mu.Unlock()

	if interrupt {
		b.player.Stop()
	}
}

// ToggleChatMuted flips the mute and reports what it is now, which is what one
// key has to do: there is no second key for the other direction, and she
// cannot see which way it is set.
func (b *Bus) ToggleChatMuted() bool {
	b.mu.Lock()
	muted := !b.chatMuted
	b.mu.Unlock()

	b.SetChatMuted(muted)
	return muted
}

// ChatMuted reports whether chat is being held back by the mute.
func (b *Bus) ChatMuted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.chatMuted
}

// -- the donation hold --------------------------------------------------------

// HoldChat keeps chat messages queued but unspoken until the deadline passes,
// and cuts off a chat message already being read.
//
// A donation alert comes up on screen with its own voice over it, and two
// voices at once is the one thing worse than chat being read late. Holding
// rather than dropping is what makes it safe to cut a message off mid-word:
// the interrupted message goes back on the queue at its original place and is
// read from the start once the alert is over, so nothing anyone said is lost
// to a donation landing on top of it.
//
// Only chat is held. A microphone failure, or an answer she asked for, still
// speaks straight through an alert -- those are about her, not about the
// stream, and silencing them would leave her waiting on a reply that never
// comes.
func (b *Bus) HoldChat(until time.Time) {
	b.mu.Lock()
	if !until.After(b.chatHeld) {
		// Already held at least this long. Nothing to extend, and no second
		// waker to start.
		held := b.chatHeld
		b.mu.Unlock()
		slog.Debug("chat already held", "until", held)
		return
	}
	b.chatHeld = until
	// Requeued by the worker, and then kept there by the gate above, so this
	// interruption postpones the message rather than restarting it under the
	// alert.
	interrupt := b.current != nil && heldByHold(*b.current)
	b.mu.Unlock()

	if interrupt {
		b.player.Stop()
	}
	go b.wakeAfterHold(until)
}

// ReleaseChat lifts the hold early.
func (b *Bus) ReleaseChat() {
	b.mu.Lock()
	b.chatHeld = time.Time{}
	b.cond.Broadcast()
	b.mu.Unlock()
}

// ChatHeld reports whether chat is being held back, and until when.
func (b *Bus) ChatHeld() (bool, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return time.Now().Before(b.chatHeld), b.chatHeld
}

// wakeAfterHold nudges the worker once the hold has expired. Without it a held
// queue would sit there until the next thing was enqueued, which on a quiet
// chat could be minutes after the alert finished.
func (b *Bus) wakeAfterHold(until time.Time) {
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()

	select {
	case <-timer.C:
	case <-b.stopping:
	}
	b.mu.Lock()
	b.cond.Broadcast()
	b.mu.Unlock()
}

// chatBlockedLocked reports whether the next thing to say is a chat message
// that the hold is keeping back.
//
// Testing only the front of the queue is what keeps the hold from blocking
// anything else: chat is the lowest priority, so if a chat message is at the
// front then there is nothing more important waiting behind it.

// heldByHold reports whether the donation hold covers this utterance.
//
// What the audience is owed, as against what she is owed. Super chats sit in
// the donation tier now, and a super chat read over a Tako or Trakteer alert
// would be two paid messages at once -- the exact thing the hold exists to
// prevent.
func heldByHold(utterance Utterance) bool {
	if utterance.ThroughHold {
		return false
	}
	return utterance.Priority == Chat || utterance.Priority == Donation
}
func (b *Bus) chatBlockedLocked() bool {
	if len(b.queue) == 0 {
		return false
	}
	if !b.chatMuted && !time.Now().Before(b.chatHeld) {
		return false
	}
	return heldByHold(b.queue[0].what)
}

// Pending is how many utterances are waiting.
func (b *Bus) Pending() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.queue)
}

// WaitUntilIdle blocks until nothing is queued or being spoken.
func (b *Bus) WaitUntilIdle(timeout time.Duration) bool {
	b.mu.Lock()
	idle := b.idle
	b.mu.Unlock()

	if timeout <= 0 {
		<-idle
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-idle:
		return true
	case <-timer.C:
		return false
	}
}

// History is what has been said, newest last, capped so a long stream cannot
// grow it without bound.
func (b *Bus) History() []Spoken {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Spoken(nil), b.history...)
}

// -- worker -------------------------------------------------------------------

func (b *Bus) run() {
	defer b.worker.Done()

	for {
		b.mu.Lock()
		for b.running && (len(b.queue) == 0 || b.chatBlockedLocked()) {
			b.markIdleLocked()
			b.cond.Wait()
		}
		if !b.running {
			b.mu.Unlock()
			return
		}
		entry := heap.Pop(&b.queue).(queued)
		utterance := entry.what
		b.current = &utterance
		b.synthesizing = true // cleared by render; see there
		// Taken under the same lock that a clearing would need, so a group
		// cleared from here on is one this utterance can see.
		wanted := b.calledOff[utterance.Group]
		clearings := b.cleared[utterance.Priority]
		b.mu.Unlock()

		completed := b.speak(utterance, wanted, clearings)

		b.mu.Lock()
		b.current = nil
		if !completed && utterance.RequeueIfInterrupted && b.running &&
			b.cleared[utterance.Priority] == clearings {
			// Back at its original position, so an interrupted message is read
			// again rather than dropped or shuffled behind newer ones.
			heap.Push(&b.queue, entry)
		} else if len(b.queue) == 0 {
			b.markIdleLocked()
		}
		b.record(utterance, completed)
		b.mu.Unlock()

		if utterance.OnSpoken != nil {
			b.notify(utterance, completed)
		}
	}
}

// synthesisTimeout is the longest one utterance is given to become audio.
const synthesisTimeout = 60 * time.Second

// optionsFor is how one utterance is to be rendered under the given settings.
func optionsFor(utterance Utterance, settings config.Config, locale *i18n.Locale) tts.Options {
	voice := utterance.Voice
	if voice == "" {
		voice = settings.Voice(locale.DefaultVoice())
	}
	rate := utterance.Rate
	if rate == "" {
		rate = settings.Speech.Rate
	}
	engine := utterance.Engine
	if engine == "" {
		engine = settings.Speech.Engine
	}
	return tts.Options{
		Engine: engine,
		Voice:  voice,
		Rate:   rate,

		// The language the local voice reads in, and the online voice to fall
		// back to if it cannot run. The locale's own voice rather than the
		// configured one: that setting may well name a local voice, which the
		// online service has never heard of.
		Language:    settings.Language.Output,
		OnlineVoice: locale.DefaultVoice(),

		NoCache: utterance.Priority == Chat || utterance.Priority == Donation,
	}
}

func (b *Bus) speak(utterance Utterance, wanted, clearings int) bool {
	settings, locale := b.Config(), b.Locale()

	volume := settings.Speech.Volume
	if utterance.Volume != nil {
		volume = *utterance.Volume
	}

	ctx, cancel := context.WithTimeout(context.Background(), synthesisTimeout)
	defer cancel()

	// unmention, not utterance.Text: the "@" in front of a name is punctuation
	// the voice should not read. Everything that keeps a record of this --
	// the history, the callbacks -- keeps the original.
	text := unmention(utterance.Text)
	options := optionsFor(utterance, settings, locale)

	started := time.Now()
	audio, prepared, err := b.render(ctx, text, options)
	logTiming(utterance, options.Engine, options.Voice, started, audio, prepared, err)
	if err != nil {
		slog.Error("could not synthesize speech", "text", clip(utterance.Text, 60), "error", err)
		b.Earcon("error")
		// Not requeued: retrying would fail in exactly the same way, and a
		// message that never stops being retried blocks everything behind it.
		return true
	}

	// Called off while it was being synthesized: she picked a song, and the
	// rest of the list went with it. Reported as not completed, and group
	// members never requeue, so this is where it ends.
	if b.wasCalledOff(utterance.Group, wanted) {
		return false
	}
	// The same for a whole tier: chat paused, or skipped to now, while this
	// line was still being rendered.
	if b.wasCleared(utterance.Priority, clearings) {
		return false
	}

	// A hold that arrived while this was being synthesized has to be caught
	// here, because interrupting cannot catch it: the player is told to stop
	// before it has started, and starting clears that. Chat is always
	// synthesized fresh, so there is about a second of this window on every
	// message, and a donation landing in it would otherwise be talked over --
	// which is the whole thing the hold exists to prevent.
	//
	// Reported as not completed, so it goes back on the queue at its original
	// place and is read from the start once the alert is over, exactly as an
	// interrupted one is.
	if heldByHold(utterance) {
		if held, _ := b.ChatHeld(); held || b.ChatMuted() {
			return false
		}
	}

	// Announced around the playback itself rather than around the whole
	// utterance: synthesis happens first and can take a second, and the
	// microphone has nothing to fear from it.
	if hook := b.speakingHook(); hook != nil {
		hook(true)
		defer hook(false)
	}

	// Loudness is applied here rather than asked of the voice, so that a
	// volume she has just changed is heard on the next sentence -- including
	// the sentence confirming she changed it, which comes back cached.
	completed, err := b.player.Play(audio.AtVolume(volume))
	if err != nil {
		slog.Error("could not play speech", "error", err)
		b.Earcon("error")
		return true
	}
	return completed
}

// render is the audio for one utterance: the rendering PrepareChat started, if
// it was for this, and otherwise a fresh one. It reports which.
//
// Either way the line after this one is started the moment this one is
// rendered, if the reader has said what it will be: from here until the end
// of playback, the card has nothing else to do.
//
// The worker marks itself as synthesizing when it takes the utterance off the
// queue, not here, so that PrepareChat never sees the gap between the two as a
// moment when nothing is being rendered.
func (b *Bus) render(ctx context.Context, text string, options tts.Options) (tts.Audio, bool, error) {
	defer func() {
		b.mu.Lock()
		b.synthesizing = false
		if next := b.upcoming; next != nil && b.running {
			b.upcoming = nil
			b.startAheadLocked(*next)
		}
		b.mu.Unlock()
	}()

	if prepared := b.takeAhead(text, options); prepared != nil {
		select {
		case <-prepared.done:
			if prepared.err == nil {
				return prepared.audio, true, nil
			}
			// Failed or ran out of time on its own. Worth one more try now
			// that it is actually wanted, rather than an error for a line the
			// voice may well be able to say.
		case <-ctx.Done():
			prepared.cancel()
			return tts.Audio{}, true, ctx.Err()
		}
	}
	audio, err := b.synthesize(ctx, text, options)
	return audio, false, err
}

// logTiming writes how long one sentence took to become sound, for the engine
// log on the Catatan page.
//
// Queued is the wait behind whatever was being said before it, synth the voice
// itself, and rtf how that compares to the length of what came out: under one
// is faster than speaking, and a chat voice drifting towards one is a voice
// that cannot keep up with chat. A sentence that came back from the cache
// shows as a synth of a few milliseconds, which is itself worth seeing. So
// does one rendered ahead by PrepareChat, and ahead says which it was: synth is
// then only what was still left to wait for.
func logTiming(utterance Utterance, engine, voice string, started time.Time,
	audio tts.Audio, ahead bool, err error) {
	synth := time.Since(started)
	queued := time.Duration(0)
	if !utterance.created.IsZero() {
		queued = started.Sub(utterance.created)
	}
	fields := []any{
		"priority", utterance.Priority.String(),
		"engine", engine, "voice", voice,
		"chars", len([]rune(utterance.Text)),
		"queued_ms", queued.Milliseconds(),
		"synth_ms", synth.Milliseconds(),
	}
	if ahead {
		fields = append(fields, "ahead", true)
	}
	if err == nil {
		seconds := audio.Duration()
		fields = append(fields, "audio_s", fmt.Sprintf("%.2f", seconds))
		if seconds > 0 {
			fields = append(fields, "rtf", fmt.Sprintf("%.2f", synth.Seconds()/seconds))
		}
	} else {
		fields = append(fields, "failed", true)
	}
	fields = append(fields, "text", clip(utterance.Text, 40))
	slog.Info("speech timing", fields...)
}

// wasCalledOff reports whether the utterance's group has been cleared since it
// left the queue.
func (b *Bus) wasCalledOff(group string, wanted int) bool {
	if group == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calledOff[group] != wanted
}

// wasCleared reports whether the utterance's priority has been cleared since it
// left the queue.
func (b *Bus) wasCleared(priority Priority, clearings int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cleared[priority] != clearings
}

func (b *Bus) record(utterance Utterance, completed bool) {
	b.history = append(b.history, Spoken{
		Text:      utterance.Text,
		Priority:  utterance.Priority.String(),
		Completed: completed,
		At:        float64(time.Now().UnixNano()) / 1e9,
	})
	if len(b.history) > historyLimit {
		b.history = b.history[len(b.history)-historyLimit:]
	}
}

// notify keeps a bad callback from taking the bus down with it.
func (b *Bus) notify(utterance Utterance, completed bool) {
	defer func() {
		if problem := recover(); problem != nil {
			slog.Error("speech callback panicked", "panic", problem)
		}
	}()
	utterance.OnSpoken(completed)
}

func (b *Bus) markIdleLocked() {
	select {
	case <-b.idle: // already closed
	default:
		close(b.idle)
	}
}

func (b *Bus) markBusyLocked() {
	select {
	case <-b.idle:
		b.idle = make(chan struct{})
	default:
	}
}

func defaultEarcon(priority Priority) string {
	switch priority {
	case Error:
		return "error"
	case Confirm:
		return "confirm"
	case Donation:
		return "donation"
	case Chat:
		return "chat"
	default:
		return ""
	}
}

func clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit]
}

func trimSpace(text string) string {
	start, end := 0, len(text)
	for start < end && isSpace(text[start]) {
		start++
	}
	for end > start && isSpace(text[end-1]) {
		end--
	}
	return text[start:end]
}

func isSpace(character byte) bool {
	switch character {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	}
	return false
}
