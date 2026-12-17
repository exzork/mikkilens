// Package engine is the running application: it wires audio, recognition and
// dispatch together.
//
// Ownership is deliberately linear -- one microphone stream, one speech bus,
// one router -- so there is exactly one place to look when something stops
// working.
//
// Two things happen off the main goroutine. Recognition loads in the
// background, because blocking startup on a model download would leave her
// listening to silence with nothing to explain it; and each command runs on
// its own goroutine so the hotkey and the audio callbacks stay responsive.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/exzork/mikkilens/packages/audio/assets"
	"github.com/exzork/mikkilens/packages/audio/capture"
	"github.com/exzork/mikkilens/packages/audio/devices"
	"github.com/exzork/mikkilens/packages/audio/feedback"
	"github.com/exzork/mikkilens/packages/audio/hotkey"
	"github.com/exzork/mikkilens/packages/audio/silero"
	"github.com/exzork/mikkilens/packages/audio/stt"
	"github.com/exzork/mikkilens/packages/audio/tts"
	"github.com/exzork/mikkilens/packages/audio/wake"
	"github.com/exzork/mikkilens/packages/chat"
	"github.com/exzork/mikkilens/packages/controllers/obs"
	"github.com/exzork/mikkilens/packages/controllers/tako"
	"github.com/exzork/mikkilens/packages/controllers/trakteer"
	"github.com/exzork/mikkilens/packages/controllers/youtube"
	"github.com/exzork/mikkilens/packages/core/config"
	"github.com/exzork/mikkilens/packages/core/i18n"
	"github.com/exzork/mikkilens/packages/core/intent"
	"github.com/exzork/mikkilens/packages/core/paths"
	"github.com/exzork/mikkilens/packages/core/state"
)

// Engine is one running MikkiLens.
type Engine struct {
	mu       sync.RWMutex
	settings config.Config
	locale   *i18n.Locale

	store       *state.Store
	bus         *feedback.Bus
	commands    *intent.Set
	router      *intent.Router
	transcriber *stt.Transcriber

	// installer fetches the whisper.cpp build, the speech model and the wake
	// word files on a machine that has none of them. It lives here rather than
	// in the recognition package because what it mostly does is talk: every
	// stage is announced, and the status page reads its progress.
	installer *assets.Installer

	// runCtx is the context Start was given, kept so that work begun from an
	// HTTP handler outlives the request that asked for it.
	//
	// A context on a struct is usually the wrong shape, and it is the right one
	// here for a specific reason: saving the settings page can start a two
	// gigabyte download, and the request context is cancelled the moment the
	// reply is written. Hung off the request, the download would be killed a
	// few milliseconds after it began -- which looks exactly like an engine
	// that ignored the setting. This ties it to the life of the application
	// instead, so closing MikkiLens still stops it.
	runCtx context.Context

	microphone  *capture.Stream
	removeWake  func()
	wake        *wake.Detector
	wakeError   string
	hotkey      hotkey.Watcher
	hotkeyError string
	muteKey     hotkey.Watcher
	muteError   string
	bindings    []hotkey.Watcher
	obs         *obs.Controller
	obsSeen     bool

	// chatProblem is why chat is not connected, as last announced, so each
	// reason is said once on the way in rather than on every retry. Empty
	// while connected, and cleared when she asks for a retry so that its
	// outcome is said whatever it is.
	chatProblem string

	// obsClosedAt is when she last had OBS closed, so its disconnection is
	// not announced as a fault; see obsClosedOnPurpose.
	obsClosedAt time.Time

	// switching serialises channel changes, and expectedProfile is the one
	// MikkiLens asked OBS for. Both exist because switching a profile makes OBS
	// announce the change back, and that announcement is indistinguishable from
	// her picking the profile from the menu herself -- so without them every
	// deliberate switch would immediately trigger a second one on top of it,
	// racing the first and saying so twice.
	switching       sync.Mutex
	expectedProfile string
	expectedAt      time.Time
	youtube         *youtube.Controller
	ingest          *chat.Ingest
	tako            *tako.Watcher
	takoWarned      bool
	trakteer        *trakteer.Watcher
	trakteerWarned  bool
	reader          *chat.Reader

	// songs is the last music search, waiting for her to pick one of them, and
	// typing is where the desktop app waits to be asked for the box she types
	// the next search into.
	songs  results
	typing typing

	// playing is the song coming out of the speakers, and duckTimer is what
	// lifts it back up once MikkiLens has finished talking over it.
	playing   playback
	duckTimer *time.Timer

	// wakeGated remembers whether the utterance now being spoken is one the
	// wake word was switched off for.
	//
	// Switching it back on is not the mirror of switching it off: the detector
	// stays deaf for a tail afterwards, so calling it for an utterance that
	// never gated anything would make her deaf for a second and a half at the
	// end of every sentence MikkiLens speaks -- which is the opposite of what
	// this is for. So the decision is made once, when speech starts, and read
	// back when it ends.
	wakeGated atomic.Bool

	listening  sync.Mutex
	listenBusy bool
	release    chan struct{}
	stopping   bool

	// OpenBrowser is how the engine opens a URL. The desktop app replaces it so
	// the OAuth consent screen lands in her real browser rather than nowhere.
	OpenBrowser func(url string)
}

// New builds an engine. Nothing is started until Start is called.
func New(settings config.Config, locale *i18n.Locale) *Engine {
	store := state.New()
	bus := feedback.New(settings, locale, outputDevice(settings))

	engine := &Engine{
		settings:    settings,
		locale:      locale,
		store:       store,
		bus:         bus,
		transcriber: stt.New(settings.STT, settings.Language.STT),
		installer:   assets.NewInstaller(),
		release:     make(chan struct{}),
	}
	engine.commands = engine.loadCommands()
	engine.router = intent.NewRouter(engine.commands, bus, locale,
		time.Duration(settings.Speech.ConfirmTimeoutS*float64(time.Second)))

	engine.registerBuiltinHandlers()

	// Switch the wake word off while MikkiLens is talking. Looked up each time
	// rather than captured, because changing the wake word or its threshold
	// swaps the detector underneath this.
	// The music is lifted back up on a timer rather than the moment an
	// utterance ends, so a run of chat messages reads over one continuous dip
	// instead of making the song surge between every sentence. Created stopped.
	engine.duckTimer = time.AfterFunc(time.Hour, func() {
		engine.playing.ducked.Store(false)
	})
	engine.duckTimer.Stop()

	// One hook, two jobs: the wake word goes deaf for speech that could set it
	// off, and the music steps back so the voice is not competing with it.
	bus.OnSpeaking(func(speaking bool) {
		engine.gateWakeWord(speaking)
		engine.duckMusic(speaking)
	})
	return engine
}

// Going deaf only for the speech that could actually set the wake word off.
//
// The gate exists for one thing: her name is the trigger, so a sentence
// MikkiLens speaks that says her name comes out of the speakers and back into
// the microphone, where the detector cannot tell that voice from hers.
//
// It used to be applied to everything MikkiLens said, which made her deaf for
// the whole of it and for a second and a half afterwards. Reading chat, that
// is most of a stream: messages arrive closer together than the tail is long,
// so from the first message to the last there was no way in at all -- and
// "jeda chat" is exactly the command someone wants while chat is being read
// over them. It was already the wrong rule for a list of songs, which is why
// that had an exception of its own; chat is the same problem, much bigger.
//
// So the question is asked of the sentence rather than assumed of all of them.
// Nothing in "budi123: halo kak" can trigger a detector listening for her
// name, and while it is read she stays reachable. A message that does say her
// name -- and viewers say it constantly -- still closes the gate, so this
// costs nothing on a machine whose speakers do feed the microphone, and on
// headphones, where none of it feeds back at all, it simply never gets in her
// way.
func (e *Engine) gateWakeWord(speaking bool) {
	detector := e.Wake()
	if detector == nil {
		return
	}

	if !speaking {
		// Only undo what was done. See Engine.wakeGated.
		if e.wakeGated.Swap(false) {
			detector.SetSpeaking(false)
		}
		return
	}

	gate := e.speechCanWake()
	e.wakeGated.Store(gate)
	if gate {
		detector.SetSpeaking(true)
	}
}

// speechCanWake reports whether what is being said could trigger the detector.
func (e *Engine) speechCanWake() bool {
	// A list of results is answered while it is still being read, and is the
	// one place where being deaf is worse than a false trigger would be.
	if e.readingAList() {
		return false
	}

	word := e.Config().Wake.Model
	if strings.TrimSpace(word) == "" {
		// No wake word to compare against. Deafness is the safe answer: a
		// detector that fires on its own voice is worse than one that waits.
		return true
	}
	return mentionsWakeWord(e.bus.SpeakingText(), word)
}

// mentionsWakeWord reports whether text says the wake word.
//
// Compared with everything but letters and digits thrown away, because the two
// sides are written differently for different reasons: the wake word is a
// model name -- "mikkilens", and someone's own model may well be "hey_mikki"
// -- while the text is a sentence, with capitals, punctuation and a comma
// after her name. Stripping both to bare characters is what lets "Hey Mikki,
// halo!" match a model called "hey_mikki" without either having to know how
// the other is spelled.
func mentionsWakeWord(text, word string) bool {
	stripped := func(value string) string {
		var builder strings.Builder
		for _, letter := range strings.ToLower(value) {
			if unicode.IsLetter(letter) || unicode.IsDigit(letter) {
				builder.WriteRune(letter)
			}
		}
		return builder.String()
	}

	needle := stripped(word)
	if needle == "" {
		return true
	}
	return strings.Contains(stripped(text), needle)
}

func outputDevice(settings config.Config) *devices.Device {
	device, err := devices.Resolve(settings.Speech.OutputDevice, devices.Output)
	if err != nil {
		slog.Error("no output device available; MikkiLens will not be able to speak", "error", err)
		return nil
	}
	return device
}

// -- accessors ----------------------------------------------------------------

func (e *Engine) Config() config.Config {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.settings
}

func (e *Engine) Locale() *i18n.Locale {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.locale
}

func (e *Engine) State() *state.Store           { return e.store }
func (e *Engine) Bus() *feedback.Bus            { return e.bus }
func (e *Engine) Router() *intent.Router        { return e.router }
func (e *Engine) Transcriber() *stt.Transcriber { return e.transcriber }

func (e *Engine) Commands() *intent.Set {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.commands
}

func (e *Engine) Wake() *wake.Detector {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.wake
}

// WakeError is why there is no wake word running, or "" when there is one.
//
// It is kept rather than only spoken at startup, because the settings page is
// where she goes when the wake word does not answer -- and by then the
// sentence that explained it has scrolled past.
func (e *Engine) WakeError() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.wakeError
}

// HotkeyError is why there is no hotkey running, most often another
// application already holding the combination.
func (e *Engine) HotkeyError() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.hotkeyError
}

func (e *Engine) Hotkey() hotkey.Watcher {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.hotkey
}

// MuteKeyError is why the mute key is not watched, or "" when it is.
func (e *Engine) MuteKeyError() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.muteError
}

func (e *Engine) MuteKey() hotkey.Watcher {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.muteKey
}

func (e *Engine) OBS() *obs.Controller {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.obs
}

func (e *Engine) YouTube() *youtube.Controller {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.youtube
}

func (e *Engine) ChatIngest() *chat.Ingest {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.ingest
}

func (e *Engine) ChatReader() *chat.Reader {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.reader
}

func (e *Engine) Microphone() *capture.Stream {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.microphone
}

// -- commands -----------------------------------------------------------------

func (e *Engine) loadCommands() *intent.Set {
	path := paths.CommandsFile(e.settings.Language.Output)
	set, err := intent.SetFromFile(path)
	if err != nil {
		slog.Error("could not load the command file", "path", path, "error", err)
		e.bus.SayKey("commands.reload_failed", feedback.Error, i18n.Args{"reason": err.Error()})
		// An empty set still starts: she can fix the file and say "reload".
		return &intent.Set{
			Commands: map[string]intent.Command{},
			Warnings: []string{err.Error()},
		}
	}
	return set
}

// ReloadCommands re-reads the command file without a restart, which matters
// because restarting mid-stream loses the OBS connection and the chat backlog.
func (e *Engine) ReloadCommands() {
	settings := e.Config()
	path := paths.CommandsFile(settings.Language.Output)

	set, err := intent.SetFromFile(path)
	if err != nil {
		e.bus.SayKey("commands.reload_failed", feedback.Error, i18n.Args{"reason": err.Error()})
		return
	}
	e.AdoptCommands(set)
	e.bus.SayKey("commands.reloaded", feedback.Result, i18n.Args{"count": set.Len()})
	e.announceCommandWarnings()
}

// AdoptCommands swaps in a new command set, keeping the handlers already wired.
func (e *Engine) AdoptCommands(set *intent.Set) {
	e.mu.Lock()
	e.commands = set
	e.mu.Unlock()
	e.router.SetCommands(set)
}

// announceCommandWarnings speaks the first problem in the command file. An
// ambiguous phrase is a command she will simply find does not work, with
// nothing on screen to explain why.
func (e *Engine) announceCommandWarnings() {
	warnings := e.Commands().Warnings
	for _, warning := range warnings {
		slog.Warn("command file", "problem", warning)
	}
	if len(warnings) > 0 {
		e.bus.SayKey("listen.ambiguous", feedback.Error, i18n.Args{"phrase": warnings[0]})
	}
}

// -- built-in handlers --------------------------------------------------------

func (e *Engine) registerBuiltinHandlers() {
	e.router.RegisterAll(map[string]intent.Handler{
		"help":            e.handleHelp,
		"reload_commands": func(map[string]string) error { e.ReloadCommands(); return nil },
	})
	// Registered up front, before the services connect, so an unavailable
	// feature says "YouTube is not connected" rather than the much less useful
	// "that command does not exist".
	e.router.RegisterAll(youTubeHandlers(e))
	e.router.RegisterAll(chatHandlers(e))
	e.router.RegisterAll(visionHandlers(e))
	e.router.RegisterAll(obsHandlers(e))
	e.router.RegisterAll(channelHandlers(e))
	e.router.RegisterAll(clockHandlers(e))
	e.router.RegisterAll(helloHandlers(e))
	e.router.RegisterAll(searchHandlers(e))
	e.router.RegisterAll(musicHandlers(e))
	e.router.RegisterAll(musicPlaybackHandlers(e))
	e.router.RegisterAll(volumeHandlers(e))
	e.router.RegisterAll(sessionHandlers(e))
}

func (e *Engine) handleHelp(map[string]string) error {
	locale := e.Locale()
	e.bus.Say(locale.T("commands.help_intro"), feedback.Result)
	for _, phrase := range e.Commands().SpokenPhrases() {
		e.bus.Say(locale.T("commands.help_item", i18n.Args{"phrase": phrase}), feedback.Result)
	}
	return nil
}

// -- lifecycle ----------------------------------------------------------------

// Start brings everything up and says so when it is ready.
func (e *Engine) Start(ctx context.Context) {
	e.mu.Lock()
	e.runCtx = ctx
	e.mu.Unlock()

	e.bus.Start()
	e.bus.SayKey("app.starting", feedback.Result)
	e.announceCommandWarnings()

	// Loading recognition can take a while the first time, so it happens in
	// parallel with bringing the microphone up: she hears "ready" as soon as
	// there is something to be ready about.
	loaded := make(chan struct{})
	go func() {
		defer close(loaded)
		// Anything missing comes down first, because recognition that loads
		// before the model arrives only reports that there is nothing to load.
		e.installBuiltinVoices()
		e.installAssets(ctx)
		e.loadRecognition(ctx)
	}()

	e.startMicrophone()
	e.startWakeWord()
	e.startHotkey()
	e.startMuteKey()
	e.startBindings()
	e.startOBS()
	e.startTako()
	e.startTrakteer()
	// Same guarantee at the other end: whatever a previous run cached is about
	// a broadcast that may well have finished while MikkiLens was closed.
	if controller := e.YouTube(); controller != nil {
		controller.InvalidateBroadcast()
	}
	devices.SetLeadIn(time.Duration(e.Config().Speech.LeadInMs) * time.Millisecond)
	e.applyUnderstander(e.Config())

	e.startYouTube(ctx)

	select {
	case <-loaded:
	case <-time.After(3 * time.Minute):
		slog.Warn("speech recognition is still loading")
	case <-ctx.Done():
	}
	e.bus.SayKey("app.ready", feedback.Result)
}

// installAssets fetches whatever this machine is still missing, and says so.
//
// It blocks until the download finishes, because the thing waiting on it is
// recognition, and recognition without a model is not something to start and
// retry later -- it is the whole application, unable to hear.
//
// What it is emphatically not is silent. A progress bar says nothing out
// loud, so every stage is announced as it begins, and the one that matters most --
// being able to hear at all -- is announced again when it lands, before the
// two large optional downloads that follow it.
func (e *Engine) installAssets(ctx context.Context) {
	settings := e.Config()

	// Only local recognition needs any of this. Somebody pointing recognition
	// at their own endpoint has already answered this question.
	speech := settings.STT.AutoInstall && wantsLocalRecognition(settings.STT)
	wanted := assets.Missing(speech, settings.Wake.Enabled, settings.STT.ModelSize)

	// The local voice, when it is the one she has chosen. Fetched now rather
	// than at the first sentence, for the same reason as everything else here:
	// the first sentence is the one that explains the download.
	//
	// Before the music, because this is how MikkiLens talks and that is a
	// feature. Both go in front of the graphics build; see WithVoice.
	wanted = assets.WithVoice(wanted, assets.MissingVoice(settings.Speech.Engine))

	// The two music programs come down with everything else rather than at the
	// first song. Fetched lazily, the first "putar nomor dua" of a machine's
	// life spent a minute and a half downloading before any music came out --
	// which is a fine thing to wait for at first launch and a terrible one to
	// wait for mid-stream.
	if settings.Music.Enabled {
		wanted = assets.WithMusic(wanted, assets.MissingPlayer(
			settings.Music.YtDlpPath, settings.Music.FFmpegPath))
	}

	// OmniVoice, last of everything and only when it is the one she has
	// chosen. It is two gigabytes -- larger than the rest of this list put
	// together -- and nothing falls back to it, so nothing here is waiting on
	// it. Anything it went in front of would be made to wait for no reason.
	wanted = assets.WithOmni(wanted, assets.MissingOmni(settings.Speech.Engine))

	// And the graphics runtime in front of it, when there is a card. This is
	// the piece that decides whether OmniVoice is a voice she can stream with
	// or one she can only record with; see assets.MissingCUDA.
	wanted = assets.WithCUDA(wanted, assets.MissingCUDA(settings.Speech.Engine))

	if wanted.Empty() {
		return
	}

	locale := e.Locale()
	e.bus.Say(locale.T("assets.starting", i18n.Args{
		"size": megabytes(wanted.Bytes),
	}), feedback.Result)

	done := make(chan struct{})
	err := e.installer.Install(ctx, wanted, settings.STT.ModelSize,
		func(progress assets.Progress) {
			e.announceStage(progress, wanted)
			if progress.Failed != "" || (progress.Done && progress.Stage == lastOf(wanted)) {
				select {
				case <-done:
				default:
					close(done)
				}
			}
		}, nil)
	if err != nil {
		slog.Error("could not start the download", "error", err)
		return
	}

	select {
	case <-done:
	case <-ctx.Done():
	}

	// The wake word is loaded before any of this finished, so it was loaded
	// against files that were not there yet. Now that they are, try again.
	if wanted.Has(assets.StageWake) && e.WakeError() != "" {
		e.restartWakeWord()
	}
}

// installBuiltinVoices writes out the voices that ship inside MikkiLens, for
// whichever of them the configuration names.
//
// Before the download, and not after: it is half a megabyte from inside the
// executable rather than two gigabytes from the network, and doing it first
// means the settings page lists her voice while the models are still arriving.
func (e *Engine) installBuiltinVoices() {
	speech := e.Config().Speech
	tts.InstallBuiltinOmniVoices(speech.Voice, speech.ChatVoice, speech.DonationVoice)
}

// context is the life of the application, for work that must not be tied to
// the request that started it. Background until Start has been called, which
// is the case in tests and in nothing else.
func (e *Engine) context() context.Context {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.runCtx == nil {
		return context.Background()
	}
	return e.runCtx
}

// speechAssets is what the voice engine she has chosen still needs.
//
// The three stages that belong to a voice rather than to recognition: the
// local voice's models, OmniVoice's, and the graphics runtime that decides
// whether OmniVoice is fast enough to stream with. Each answers with nothing
// unless it is the engine actually selected, so this is empty for the two
// engines that have no models at all.
//
// Kept apart from installAssets rather than shared with it, because that one
// threads the music programs between these stages for reasons of its own.
// Choosing a voice is not a reason to start downloading a speech model, and
// this is the list that says so.
func speechAssets(settings config.Config) assets.Wanted {
	wanted := assets.WithVoice(assets.Wanted{}, assets.MissingVoice(settings.Speech.Engine))
	wanted = assets.WithOmni(wanted, assets.MissingOmni(settings.Speech.Engine))
	return assets.WithCUDA(wanted, assets.MissingCUDA(settings.Speech.Engine))
}

// recognitionModel is the recognition model she has chosen, when it is not
// here yet.
//
// Separate from speechAssets because it answers a different question: that
// one is about how she sounds, this about how she is heard. Choosing a model on
// the Audio page used to change the setting and download nothing, so
// recognition quietly carried on with whichever model was already here.
func recognitionModel(settings config.Config) assets.Wanted {
	if !settings.STT.AutoInstall || !wantsLocalRecognition(settings.STT) {
		return assets.Wanted{}
	}
	return assets.MissingModel(settings.STT.ModelSize)
}

// joinWanted runs one set of downloads and then another.
func joinWanted(first, second assets.Wanted) assets.Wanted {
	return assets.Wanted{
		Stages: append(append([]assets.Stage{}, first.Stages...), second.Stages...),
		Bytes:  first.Bytes + second.Bytes,
	}
}

// EnsureSpeechAssets fetches whatever the chosen voice engine is missing and
// returns what it started, for the page that asked.
//
// Unlike installAssets this does not wait. What is waiting on it is a settings
// window that has to stay answerable, so the download runs behind the reply and
// reports itself through the status snapshot -- which is what draws the bar and
// what the engine reads aloud, stage by stage.
//
// Finding nothing to do is the ordinary case, not a failure: choosing an engine
// whose models are already here returns an empty Wanted and says nothing. The
// caller tells those apart by asking whether it is empty, so a save that
// started no download can avoid promising one.
func (e *Engine) EnsureSpeechAssets() assets.Wanted {
	settings := e.Config()
	wanted := joinWanted(recognitionModel(settings), speechAssets(settings))
	if wanted.Empty() {
		return assets.Wanted{}
	}

	// Install would refuse a second download anyway. Refusing it here as well
	// keeps the page from putting a bar up for something it did not start, and
	// then watching it report a completely different stage's progress.
	if e.installer.Running() {
		return assets.Wanted{}
	}

	locale := e.Locale()
	e.bus.Say(locale.T("assets.starting", i18n.Args{
		"size": megabytes(wanted.Bytes),
	}), feedback.Result)

	err := e.installer.Install(e.context(), wanted, settings.STT.ModelSize,
		func(progress assets.Progress) { e.announceStage(progress, wanted) }, nil)
	if err != nil {
		slog.Error("could not start the download", "error", err)
		return assets.Wanted{}
	}
	return wanted
}

// announceStage turns one installer report into a sentence.
func (e *Engine) announceStage(progress assets.Progress, wanted assets.Wanted) {
	locale := e.Locale()
	switch {
	case progress.Failed != "":
		slog.Error("a download failed", "stage", progress.Stage, "error", progress.Failed)
		e.bus.Say(locale.T("assets.failed", i18n.Args{
			"what":   e.stageName(progress.Stage),
			"reason": progress.Failed,
		}), feedback.Error)

	case progress.Done:
		// Only the model is announced on the way out, and only because it is
		// the moment MikkiLens can hear. Announcing all four would be four
		// interruptions to say that a download she was told about has done
		// what she was told it would do.
		if progress.Stage == assets.StageModel {
			e.bus.SayKey("assets.can_hear", feedback.Result)
			// Until now recognition was running on whatever model was already
			// here, or none. Loaded again so the one just downloaded is the
			// one that listens, rather than from the next restart.
			e.transcriber.Unload()
			go e.loadRecognition(e.context())
		}

	default:
		size := assets.Bytes[progress.Stage]
		if progress.Stage == assets.StageModel {
			size = assets.ModelBytes(e.Config().STT.ModelSize)
		}
		e.bus.Say(locale.T("assets.stage_starting", i18n.Args{
			"what": e.stageName(progress.Stage),
			"size": megabytes(size),
		}), feedback.Result)
	}
}

// stageName is what one download stage is called out loud.
//
// A switch rather than "assets.stage_" + stage, so every key is a literal
// inside a T() call. That is what the locale test scans for, and a key it
// cannot see is a key that goes missing in one language and is discovered
// aloud, mid-download, by the one person the fallback was never meant for.
func (e *Engine) stageName(stage assets.Stage) string {
	locale := e.Locale()
	switch stage {
	case assets.StageEngine:
		return locale.T("assets.stage_engine")
	case assets.StageModel:
		return locale.T("assets.stage_model")
	case assets.StageWake:
		return locale.T("assets.stage_wake")
	case assets.StageGPU:
		return locale.T("assets.stage_gpu")
	case assets.StageVoice:
		return locale.T("assets.stage_voice")

	// These two have had their names in the locale files since music landed
	// and were never reached, so both downloads announced themselves with the
	// English name of the program -- "player", "ffmpeg" -- to somebody who is
	// working by ear and had no reason to know either word.
	case assets.StagePlayer:
		return locale.T("assets.stage_player")
	case assets.StageFFmpeg:
		return locale.T("assets.stage_ffmpeg")
	}
	return string(stage)
}

// lastOf names the final stage, which is how the wait above knows it is over.
func lastOf(wanted assets.Wanted) assets.Stage {
	if len(wanted.Stages) == 0 {
		return ""
	}
	return wanted.Stages[len(wanted.Stages)-1]
}

// usesLocalVoice reports whether an engine setting means the local voice.
// Empty means local, the same as it does everywhere else.
func usesLocalVoice(engine string) bool {
	return engine == "" || engine == tts.EngineLocal
}

// wantsLocalRecognition reports whether the configuration would use a local
// whisper.cpp build if there were one.
func wantsLocalRecognition(settings config.STT) bool {
	switch strings.ToLower(strings.TrimSpace(settings.Backend)) {
	case "openai", "remote", "http":
		return false
	case "", "auto":
		// "auto" prefers local, and only falls back to an endpoint when there
		// is no local build -- which is exactly the gap being closed here. But
		// somebody who has configured an endpoint and never had a local build
		// has a working setup already, and half a gigabyte would be a strange
		// thing to send them.
		return settings.BaseURL == ""
	default:
		return true
	}
}

// megabytes is a download size in words, rounded the way it would be said.
func megabytes(bytes int64) string {
	if bytes >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(bytes)/float64(1<<30))
	}
	return fmt.Sprintf("%d MB", bytes/(1<<20))
}

// Installing reports the download in progress, for the status page.
func (e *Engine) Installing() assets.Progress { return e.installer.Progress() }

func (e *Engine) loadRecognition(ctx context.Context) {
	if err := e.transcriber.Load(ctx); err != nil {
		slog.Error("could not load speech recognition", "error", err)
		e.bus.SayKey("error.generic", feedback.Error, i18n.Args{"reason": err.Error()})
		return
	}
	slog.Info("speech recognition ready", "backend", e.transcriber.Describe())
}

func (e *Engine) startMicrophone() {
	settings := e.Config()
	device, err := devices.Resolve(settings.Audio.InputDevice, devices.Input)
	if err != nil {
		slog.Warn("could not resolve the microphone", "error", err)
	}

	stream := capture.NewStream(device)
	if err := stream.Start(); err != nil {
		slog.Error("could not open the microphone", "error", err)
		e.bus.SayKey("error.mic_lost", feedback.Error)
		return
	}

	e.mu.Lock()
	e.microphone = stream
	e.mu.Unlock()
}

func (e *Engine) startWakeWord() {
	settings := e.Config()
	microphone := e.Microphone()
	if !settings.Wake.Enabled {
		e.setWakeError("")
		return
	}
	if microphone == nil {
		e.setWakeError("the microphone is not open, so there is nothing to listen to")
		return
	}

	detector := wake.New(wake.Options{
		Model:      settings.Wake.Model,
		Threshold:  settings.Wake.Threshold,
		CooldownS:  settings.Wake.CooldownS,
		OnDetected: e.onWakeWord,
	})
	if err := detector.Load(); err != nil {
		// Not fatal: the hotkey is the reliable trigger anyway. But it is said
		// aloud, because a wake word that silently does nothing is worse than
		// one she knows is off.
		slog.Error("could not load the wake word", "error", err)
		e.setWakeError(err.Error())
		e.bus.SayKey("error.generic", feedback.Error, i18n.Args{"reason": err.Error()})
		return
	}

	e.mu.Lock()
	e.wake = detector
	e.wakeError = ""
	e.removeWake = microphone.AddListener(detector.Feed)
	e.mu.Unlock()
}

func (e *Engine) setWakeError(reason string) {
	e.mu.Lock()
	e.wakeError = reason
	e.mu.Unlock()
}

// restartWakeWord swaps in a detector built from the current settings.
//
// Changing the wake word or its threshold from the settings page used to do
// nothing at all until the next restart, which reads as a wake word that is
// simply broken: she changes it, says it, and nothing happens.
func (e *Engine) restartWakeWord() {
	e.mu.Lock()
	removeWake, detector := e.removeWake, e.wake
	e.removeWake, e.wake = nil, nil
	e.mu.Unlock()

	if removeWake != nil {
		removeWake()
	}
	if detector != nil {
		detector.Close()
	}
	e.startWakeWord()
}

func (e *Engine) startHotkey() {
	settings := e.Config()
	if !settings.Hotkey.Enabled {
		e.mu.Lock()
		e.hotkeyError = ""
		e.mu.Unlock()
		return
	}

	mode := hotkey.Toggle
	if settings.Hotkey.PushToTalk {
		mode = hotkey.Hold
	}
	watcher, err := hotkey.New(hotkey.Options{
		Combination: settings.Hotkey.Combination,
		Mode:        mode,
		OnActivate:  e.onHotkeyPress,
		OnRelease:   e.onHotkeyRelease,
	})
	if err == nil {
		err = watcher.Start()
	}
	if err != nil {
		slog.Error("could not set up the hotkey", "error", err)
		e.mu.Lock()
		e.hotkeyError = err.Error()
		e.mu.Unlock()
		e.bus.SayKey("error.generic", feedback.Error, i18n.Args{"reason": err.Error()})
		return
	}

	e.mu.Lock()
	e.hotkey = watcher
	e.hotkeyError = ""
	e.mu.Unlock()
}

// restartHotkey rebinds the key from the current settings.
//
// The old combination has to be given back to Windows before the new one is
// asked for: RegisterHotKey refuses a combination someone already holds, and
// the someone would otherwise be us.
func (e *Engine) restartHotkey() {
	e.mu.Lock()
	watcher := e.hotkey
	e.hotkey = nil
	e.mu.Unlock()

	if watcher != nil {
		watcher.Stop()
	}
	e.startHotkey()
}

// startMuteKey watches the key that silences the chat being read aloud.
//
// A key rather than a spoken command, and not only for speed. The moment she
// wants this is the moment something else needs her voice -- a guest is
// talking, someone in the room asked her a question, she is about to speak
// over a song -- and "jeda chat" said into that is a sentence competing with
// the thing it is trying to make room for.
func (e *Engine) startMuteKey() {
	settings := e.Config()
	if !settings.Mute.Enabled {
		e.mu.Lock()
		e.muteError = ""
		e.mu.Unlock()
		return
	}

	watcher, err := hotkey.New(hotkey.Options{
		Combination: settings.Mute.Combination,
		Mode:        hotkey.Press,
		OnActivate:  e.ToggleChatMute,
	})
	if err == nil {
		err = watcher.Start()
	}
	if err != nil {
		slog.Error("could not set up the mute key", "error", err)
		e.mu.Lock()
		e.muteError = err.Error()
		e.mu.Unlock()
		e.bus.SayKey("error.generic", feedback.Error, i18n.Args{"reason": err.Error()})
		return
	}

	e.mu.Lock()
	e.muteKey = watcher
	e.muteError = ""
	e.mu.Unlock()
}

// restartMuteKey rebinds it, giving the old combination back to Windows first
// for the same reason restartHotkey does.
func (e *Engine) restartMuteKey() {
	e.mu.Lock()
	watcher := e.muteKey
	e.muteKey = nil
	e.mu.Unlock()

	if watcher != nil {
		watcher.Stop()
	}
	e.startMuteKey()
}

// ToggleChatMute silences the chat being read aloud, or gives it back.
//
// The tone lands first, on the press, which is what makes the key feel like a
// mute button rather than a request for one -- the sentence saying which way it
// went arrives about a second later, over silence, and by then she already
// knows. Both are said anyway: this is a state she cannot see, and coming back
// after ten quiet minutes to work out whether chat is muted or simply quiet is
// exactly the confusion this application exists to remove.
func (e *Engine) ToggleChatMute() {
	muted := e.bus.ToggleChatMuted()
	e.applyChatMute(muted)
}

// SetChatMute puts the mute somewhere definite, for the settings page and for
// anything that would rather say what it means than flip a switch.
func (e *Engine) SetChatMute(muted bool) {
	if muted == e.bus.ChatMuted() {
		return
	}
	e.bus.SetChatMuted(muted)
	e.applyChatMute(muted)
}

func (e *Engine) applyChatMute(muted bool) {
	e.store.Update(state.Changes{"chat_muted": muted})
	if muted {
		// Cut in over the message that was being read: it has been put back on
		// the queue, and hearing the end of it after the mute would be the one
		// thing the key is for, not happening.
		e.bus.Earcon("confirm")
		e.bus.SayKey("chat.muted", feedback.Result)
		return
	}
	e.bus.SayKey("chat.unmuted", feedback.Result)
}

// startBindings gives every bound key its own watcher.
//
// Windows registers each combination separately, so a key that another
// application already owns fails on its own and takes none of the others with
// it. Each failure is spoken, because a key that silently does nothing is
// indistinguishable from a broken key, and the config file it came from is
// not something she can glance at.
func (e *Engine) startBindings() {
	for _, binding := range e.Config().Bindings {
		e.startBinding(binding)
	}
}

func (e *Engine) startBinding(binding config.Binding) {
	command := strings.TrimSpace(binding.Command)
	combination := strings.TrimSpace(binding.Combination)
	if command == "" || combination == "" {
		return
	}
	if _, known := e.Commands().Commands[command]; !known {
		slog.Error("a bound key names a command that does not exist",
			"combination", combination, "command", command)
		e.bus.SayKey("error.not_available", feedback.Error, i18n.Args{"command": command})
		return
	}

	// A binding may waive the command's own confirmation, but never add one.
	confirm := true
	if binding.Confirm != nil {
		confirm = *binding.Confirm
	}

	watcher, err := hotkey.New(hotkey.Options{
		Combination: combination,
		Mode:        hotkey.Press,
		OnActivate:  func() { e.RunCommand(command, confirm) },
	})
	if err == nil {
		err = watcher.Start()
	}
	if err != nil {
		slog.Error("could not bind a key",
			"combination", combination, "command", command, "error", err)
		e.bus.SayKey("error.generic", feedback.Error, i18n.Args{"reason": err.Error()})
		return
	}

	slog.Info("key bound", "combination", combination, "command", command, "confirm", confirm)
	e.mu.Lock()
	e.bindings = append(e.bindings, watcher)
	e.mu.Unlock()
}

// Bindings are the keys currently bound to commands.
func (e *Engine) Bindings() []hotkey.Watcher {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return append([]hotkey.Watcher(nil), e.bindings...)
}

func (e *Engine) startOBS() {
	settings := e.Config()
	if !settings.OBS.AutoConnect {
		return
	}

	controller := obs.New(obs.Options{
		Host:           settings.OBS.Host,
		Port:           settings.OBS.Port,
		Password:       settings.OBS.Password,
		MicSource:      settings.OBS.MicSource,
		ReconnectMaxS:  settings.OBS.ReconnectMaxS,
		OnConnected:    e.onOBSConnected,
		OnDisconnected: e.onOBSDisconnected,
		OnEvent:        e.onOBSEvent,
	})

	e.mu.Lock()
	e.obs = controller
	e.mu.Unlock()

	// The reconnect loop makes the first attempt too, so a closed OBS simply
	// connects later rather than needing MikkiLens to be restarted.
	controller.Start()
}

// startYouTube signs in with the saved sign-in and starts chat on it. It reports
// whether it said anything, so a caller retrying on her behalf does not repeat
// the answer.
func (e *Engine) startYouTube(ctx context.Context) (announced bool) {
	settings := e.Config()
	if !settings.YouTube.Enabled {
		return false
	}

	controller := youtube.New(settings.YouTube)
	e.mu.Lock()
	e.youtube = controller
	e.mu.Unlock()

	// A cached consent only, for the channel she was last on. Nothing here may
	// open a browser: the consent screen appearing unasked over a live scene is
	// exactly the surprise this application exists to avoid.
	loaded, err := controller.Use(ctx, settings.YouTube.Active)
	if !loaded && settings.YouTube.Active != "" {
		// The remembered channel is gone -- signed out, or its consent expired
		// while MikkiLens was closed. Falling back to whatever sign-in is left
		// beats starting with none: one working channel is a stream she can
		// run, and the announcement below says which one she is on.
		loaded, err = controller.Use(ctx, "")
	}
	if err != nil {
		var expired *youtube.ExpiredCredentialsError
		if errors.As(err, &expired) {
			// A sign-in that worked and stopped has an action attached to it,
			// so it is worth saying aloud. Never having signed in does not.
			e.bus.SayKey("youtube.sign_in_expired", feedback.Error)
			announced = true
		} else {
			slog.Info("YouTube is not connected", "reason", err)
		}
	}
	if !loaded {
		e.store.Update(state.Changes{"youtube": state.Disconnected})
		return announced
	}

	e.store.Update(state.Changes{"youtube": state.Connected})
	e.bus.SayKey("youtube.connected", feedback.Result,
		i18n.Args{"channel": e.channelName(ctx)})
	e.rememberActiveChannel(controller.ActiveChannelID())
	e.startChat()
	return true
}

// ConnectYouTube is the Connect button: the consent screen, once.
//
// It blocks for as long as she is in the browser, which is why the API hands
// it a request-scoped context and nothing else waits on it. Pressing it while
// already signed in does nothing rather than asking her to agree again.
func (e *Engine) ConnectYouTube(ctx context.Context) error {
	if err := e.setYouTubeEnabled(true); err != nil {
		return err
	}
	if e.YouTube() == nil {
		e.startYouTube(ctx)
	}

	controller := e.YouTube()
	if controller == nil {
		return &youtube.Error{Reason: "YouTube is switched off in the settings"}
	}
	if controller.Authenticated() {
		return nil
	}
	return e.connect(ctx, controller)
}

// ConnectChannel connects another channel, whether or not one is connected
// already. This is the button for the second channel and the third.
//
// Separate from ConnectYouTube because the two answer different questions.
// "Connect YouTube" means "I have no sign-in and want one", and pressing it
// twice must not drag her back through a browser. This means "I have one and
// want another", which is a thing she deliberately asks for.
func (e *Engine) ConnectChannel(ctx context.Context) error {
	if err := e.setYouTubeEnabled(true); err != nil {
		return err
	}
	if e.YouTube() == nil {
		e.startYouTube(ctx)
	}

	controller := e.YouTube()
	if controller == nil {
		return &youtube.Error{Reason: "YouTube is switched off in the settings"}
	}
	return e.connect(ctx, controller)
}

// connect runs the consent flow and files the result as one of her channels.
func (e *Engine) connect(ctx context.Context, controller *youtube.Controller) error {
	if err := controller.Authorize(ctx, e.openBrowser); err != nil {
		return err
	}
	// Record which channel this turned out to be, and bind it to the OBS
	// profile loaded now when nothing else has claimed one. Doing it here, off
	// the back of a consent that just succeeded, is what saves her from having
	// to type a channel id into a settings page she cannot read.
	e.RegisterChannel(controller.ActiveAccount())
	e.OnYouTubeConnected(ctx)
	return nil
}

// DisconnectYouTube is the other button: forget the sign-in and stop reading.
//
// The token goes from disk as well as from memory, and youtube.enabled is
// written off, so this survives a restart. A disconnect that undid itself the
// next time she opened MikkiLens would be worse than no button at all.
func (e *Engine) DisconnectYouTube() error {
	// Every channel, not only the active one. This is the settings page's
	// disconnect, where "YouTube" means all of it -- leaving the other channel
	// signed in behind a button that says it disconnected YouTube would be a
	// button that lies about what it did.
	if controller := e.YouTube(); controller != nil {
		controller.SignOutEverywhere()
	}
	e.OnYouTubeDisconnected()

	e.mu.Lock()
	e.youtube = nil
	e.mu.Unlock()

	return e.setYouTubeEnabled(false)
}

// setYouTubeEnabled records the choice and saves it.
//
// Deliberately not routed through ApplyConfig. That notices a changed [youtube]
// section and starts a refresh of its own on another goroutine, which would
// race the connecting or disconnecting this was called in the middle of.
func (e *Engine) setYouTubeEnabled(enabled bool) error {
	e.mu.Lock()
	if e.settings.YouTube.Enabled == enabled {
		e.mu.Unlock()
		return nil
	}
	e.settings.YouTube.Enabled = enabled
	settings := e.settings
	e.mu.Unlock()

	_, err := settings.Save("")
	return err
}

// openBrowser sends a URL to her real browser, however this build was started.
func (e *Engine) openBrowser(url string) {
	e.mu.RLock()
	open := e.OpenBrowser
	e.mu.RUnlock()

	if open == nil {
		slog.Warn("no way to open a browser; the sign-in page cannot be shown", "url", url)
		return
	}
	open(url)
}

func (e *Engine) channelName(ctx context.Context) string {
	controller := e.YouTube()
	if controller == nil {
		return "YouTube"
	}
	name, err := controller.ChannelName(ctx)
	if err != nil || name == "" {
		return "YouTube"
	}
	return name
}

// OnYouTubeConnected announces a sign-in that has just become available.
func (e *Engine) OnYouTubeConnected(ctx context.Context) {
	// A sign-in can be a different account entirely, so nothing learned before
	// it still applies.
	if controller := e.YouTube(); controller != nil {
		controller.InvalidateBroadcast()
	}

	e.store.Update(state.Changes{"youtube": state.Connected})
	e.bus.SayKey("youtube.connected", feedback.Result,
		i18n.Args{"channel": e.channelName(ctx)})
	if e.ChatIngest() == nil {
		e.startChat()
	}
}

// RefreshYouTube rebuilds the controller after a settings change, without a
// restart.
//
// Telling someone to restart the application after saving a setting is a bad
// answer generally, and a worse one here: nothing says whether the restart
// worked, so the next thing she hears has to be the answer either way.
//
// A live sign-in is left alone. Rebuilding it would drop the chat connection
// to arrive back where it started.
func (e *Engine) RefreshYouTube(ctx context.Context) {
	controller := e.YouTube()
	if controller != nil && controller.Authenticated() {
		return
	}

	e.OnYouTubeDisconnected()
	e.startYouTube(ctx)
}

// OnYouTubeDisconnected tears chat down when she signs out.
func (e *Engine) OnYouTubeDisconnected() {
	e.mu.Lock()
	reader, ingest := e.reader, e.ingest
	e.reader, e.ingest = nil, nil
	e.mu.Unlock()

	if reader != nil {
		reader.Stop()
	}
	if ingest != nil {
		ingest.Stop()
	}
	e.store.Update(state.Changes{"youtube": state.Disconnected, "chat": state.Unknown})
}

func (e *Engine) startChat() {
	settings := e.Config()
	controller := e.YouTube()
	if !settings.Chat.Enabled || controller == nil {
		return
	}

	ingest := chat.NewIngest(controller, chat.IngestOptions{
		Transport:      settings.YouTube.Transport,
		OnStatus:       e.onChatStatus,
		OnQuotaWarning: e.onQuotaWarning,
		// So that closing MikkiLens and opening it again does not read the
		// last few minutes of chat out a second time.
		ReadCursor: chat.LoadReadCursor(),
	})
	reader := chat.NewReader(ingest, e.bus, e.Locale(), settings.Chat, func(count int) {
		e.store.Update(state.Changes{"chat_backlog": count})
	})
	ingest.SetOnMessage(func(chat.Message) { reader.Notify() })

	e.mu.Lock()
	e.ingest, e.reader = ingest, reader
	e.chatProblem = ""
	e.mu.Unlock()

	ingest.Start()
	reader.Start(settings.Chat.AutostartReading)

	reading := state.ChatPaused
	if settings.Chat.AutostartReading {
		reading = state.ChatPlaying
	}
	e.store.Update(state.Changes{"chat_reading": reading})
}

// startTako connects the donation overlay, so chat goes quiet while an alert
// is on screen rather than talking over the one message somebody paid for.
func (e *Engine) startTako() {
	settings := e.Config()
	source := settings.TakoOverlaySource()
	if !settings.Tako.Enabled || source == "" {
		return
	}

	key, err := tako.ParseLink(source)
	if err != nil {
		slog.Error("could not read the Tako overlay link", "error", err)
		e.onTakoStatus("rejected", err.Error())
		return
	}

	watcher := tako.New(tako.Options{
		Settings: settings.Tako,
		Key:      key,
		OnHold: func(until time.Time, donation tako.Donation) {
			// The hold goes on either way. Reading the donation out is the
			// part that is optional; not talking over the alert is not.
			e.bus.HoldChat(until)
			e.readDonationAloud(e.Config().Tako.ReadAloud, "tako", i18n.Args{
				"donor":  donation.Donor,
				"amount": tako.FormatAmount(donation.Amount, donation.Currency),
			}, donation.Message)
		},
		OnStatus: e.onTakoStatus,
	})

	e.mu.Lock()
	e.tako = watcher
	e.mu.Unlock()

	watcher.Start()
}

// readDonationAloud says a donation in her own voice, when the site's own
// voice has been turned off in favour of hers.
//
// It speaks through the hold rather than waiting for it: the hold is there so
// nothing talks over the alert, and this is the thing reading the alert out.
// Chat stays quiet around it either way.
//
// Doing it here rather than leaving it to the overlay is what gets her voice,
// her language and her output device, and what puts the donation in the same
// queue as everything else she says instead of cutting across it. The cost is
// that the site's own voice has to be switched off in its dashboard, or the
// donation is read twice at once.
func (e *Engine) readDonationAloud(enabled bool, site string, args i18n.Args, message string) {
	if !enabled {
		return
	}

	locale := e.Locale()
	key := site + ".donation_no_message"
	if trimmed := strings.TrimSpace(message); trimmed != "" {
		args["text"] = trimmed
		key = site + ".donation"
	}
	e.bus.SayDonation(locale.T(key, args), nil)
}

func (e *Engine) stopTako() {
	e.mu.Lock()
	watcher := e.tako
	e.tako, e.takoWarned = nil, false
	e.mu.Unlock()

	if watcher != nil {
		watcher.Stop()
	}
	// Whatever quiet the last donation booked dies with the watcher. Leaving
	// it would mean chat staying silent with nothing left to explain it.
	e.bus.ReleaseChat()
}

// Tako is the donation overlay watcher, or nil when it is not configured.
func (e *Engine) Tako() *tako.Watcher {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.tako
}

func (e *Engine) onTakoStatus(status, detail string) {
	slog.Debug("Tako status", "status", status, "detail", detail)
	if status != "rejected" {
		return
	}

	// Said once. An overlay key that Tako does not recognise is a condition
	// that lasts the whole stream, and the reason it is worth saying at all is
	// that its symptom -- MikkiLens reading chat straight through a donation --
	// looks exactly like this feature having never been switched on.
	e.mu.Lock()
	warned := e.takoWarned
	e.takoWarned = true
	e.mu.Unlock()

	if !warned {
		e.bus.SayKey("tako.unreachable", feedback.Error)
	}
}

// startTrakteer connects the other donation overlay. Same reason as Tako, and
// the two are independent: a hold from either silences chat, and whichever
// booked the later moment wins, because two alerts on screen at once are shown
// side by side rather than one after the other.
func (e *Engine) startTrakteer() {
	settings := e.Config()
	if !settings.Trakteer.Enabled {
		return
	}
	link := settings.TrakteerLink()
	if link == "" {
		return
	}

	parsed, err := trakteer.ParseLink(link)
	if err != nil {
		// A link that cannot be read is a setting that is wrong and will stay
		// wrong, so it is said aloud on the same reasoning as a rejected key.
		slog.Error("could not read the Trakteer overlay link", "error", err)
		e.onTrakteerStatus("rejected", err.Error())
		return
	}

	watcher := trakteer.New(trakteer.Options{
		Settings: settings.Trakteer,
		Link:     parsed,
		OnHold: func(until time.Time, donation trakteer.Donation) {
			e.bus.HoldChat(until)
			e.readDonationAloud(e.Config().Trakteer.ReadAloud, "trakteer", i18n.Args{
				"donor": donation.Donor,
				"count": int(donation.Quantity),
				"unit":  donation.Unit,
				"price": donation.Price,
			}, donation.Message)
		},
		OnStatus: e.onTrakteerStatus,
	})

	e.mu.Lock()
	e.trakteer = watcher
	e.mu.Unlock()

	watcher.Start()
}

func (e *Engine) stopTrakteer() {
	e.mu.Lock()
	watcher := e.trakteer
	e.trakteer, e.trakteerWarned = nil, false
	e.mu.Unlock()

	if watcher != nil {
		watcher.Stop()
	}
	// Only if nothing else is holding: releasing here while a Tako alert is
	// still on screen would put chat back over the top of it.
	if e.Tako() == nil {
		e.bus.ReleaseChat()
	}
}

// Trakteer is the donation overlay watcher, or nil when it is not configured.
func (e *Engine) Trakteer() *trakteer.Watcher {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.trakteer
}

func (e *Engine) onTrakteerStatus(status, detail string) {
	slog.Debug("Trakteer status", "status", status, "detail", detail)
	if status != "rejected" {
		return
	}

	e.mu.Lock()
	warned := e.trakteerWarned
	e.trakteerWarned = true
	e.mu.Unlock()

	if !warned {
		e.bus.SayKey("trakteer.unreachable", feedback.Error)
	}
}

func (e *Engine) onChatStatus(status, detail string) {
	switch status {
	case "connected":
		e.noteChatProblem("")
		if e.store.Get("chat") != state.Connected {
			e.store.Update(state.Changes{"chat": state.Connected})
			e.bus.SayKey("chat.connected", feedback.Result)
		}
	case "quota":
		e.store.Update(state.Changes{"chat": state.Errored})
	case "unavailable":
		// Said once, on the way into the state, and not again while it lasts.
		// This is a condition that can persist for a whole stream, and it is
		// checked every couple of minutes in case she switches chat on --
		// announcing each of those checks would be unbearable.
		e.store.Update(state.Changes{"chat": state.Errored})
		if e.noteChatProblem(status) {
			e.bus.SayKey("chat.unavailable", feedback.Error)
		}
	case "disconnected":
		e.store.Update(state.Changes{"chat": state.Disconnected})
		if e.noteChatProblem(status) {
			e.bus.SayKey("chat.disconnected", feedback.Error)
		}

	// There is nothing to connect to yet. These used to be said nowhere at
	// all: the reader stayed on, answered "chat is already being read" and
	// read nothing, with the reason only in a debug log. Once each, like
	// "unavailable", because the check behind them runs every few seconds.
	case "no_broadcast", "waiting":
		e.store.Update(state.Changes{"chat": state.Disconnected})
		if e.noteChatProblem(status) {
			slog.Warn("chat is not connected", "status", status, "reason", detail)
			e.sayChatProblem(status)
		}
	case "signed_out", "sign_in_expired":
		e.store.Update(state.Changes{"youtube": state.Disconnected, "chat": state.Disconnected})
		// One problem, not two: an expired sign-in is signed out on the spot,
		// and the next check finds it signed out. Hearing both would be the
		// same news twice.
		if e.noteChatProblem("signed_out") {
			slog.Warn("chat is not connected", "status", status, "reason", detail)
			e.sayChatProblem(status)
		}
	}
	slog.Debug("chat status", "status", status, "detail", detail)
}

// noteChatProblem records why chat is not connected, and reports whether that
// is news -- a different reason from the one last announced.
func (e *Engine) noteChatProblem(problem string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	changed := e.chatProblem != problem
	e.chatProblem = problem
	return changed
}

// sayChatProblem says why there is no chat, in the words that point at the fix.
func (e *Engine) sayChatProblem(status string) {
	switch status {
	case "no_broadcast":
		// Naming the channel is the point. The likeliest reason for this in
		// the middle of a stream is being signed in as a different channel
		// from the one she is live on, and the name is how she hears that.
		channel := ""
		if controller := e.YouTube(); controller != nil {
			channel = controller.ChannelTitle()
		}
		if channel == "" {
			e.bus.SayKey("chat.no_broadcast_unnamed", feedback.Error)
			return
		}
		e.bus.SayKey("chat.no_broadcast", feedback.Error, i18n.Args{"channel": channel})
	case "sign_in_expired":
		e.bus.SayKey("youtube.sign_in_expired", feedback.Error)
	case "signed_out":
		e.bus.SayKey("youtube.not_connected", feedback.Error)
	default:
		e.bus.SayKey("chat.not_connected", feedback.Error)
	}
}

// ResumeChat is "lanjutkan chat": carry on reading, and if there is nothing to
// read from, try connecting again rather than claiming it is being read.
//
// The retry is the half that matters. Before it, a chat that had never
// connected answered "chat is already being read" and went on reading
// nothing; now she hears that it is not connected, and then how the retry
// went -- "Chat YouTube tersambung", or the reason it still is not.
func (e *Engine) ResumeChat() {
	controller := e.YouTube()
	if controller == nil || !controller.Authenticated() {
		// No sign-in to read with, so no chat either. Loading the saved
		// sign-in again picks up one made in the settings app since, or a
		// network that has come back; startYouTube says how that went.
		e.OnYouTubeDisconnected()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		announced := e.startYouTube(ctx)
		cancel()

		controller = e.YouTube()
		if controller == nil || !controller.Authenticated() {
			if !announced {
				e.bus.SayKey("youtube.not_connected", feedback.Error)
			}
			return
		}
		// Freshly started: chat is connecting as this is said, and whether it
		// managed to is announced on its own. Nothing to retry yet.
		if reader := e.requireReader(); reader != nil && !reader.Playing() {
			reader.Resume()
		}
		return
	}

	reader := e.requireReader()
	if reader == nil {
		return
	}
	if e.store.Get("chat") == state.Connected {
		reader.Resume()
		return
	}

	if !reader.Playing() {
		reader.Resume()
	}
	e.bus.SayKey("chat.retrying", feedback.Result)

	// Forgotten so that whatever the retry finds is said, even when it is the
	// same reason as before: she asked, and silence would not be an answer.
	e.noteChatProblem("")
	controller.InvalidateBroadcast()
	if ingest := e.ChatIngest(); ingest != nil {
		ingest.Recheck()
	}
}

func (e *Engine) onQuotaWarning(percent int) {
	e.bus.SayKey("chat.quota_warning", feedback.Error, i18n.Args{"percent": percent})
}

// -- OBS events ---------------------------------------------------------------

func (e *Engine) onOBSConnected() {
	e.mu.Lock()
	seen := e.obsSeen
	e.obsSeen = true
	e.mu.Unlock()

	e.store.Update(state.Changes{"obs": state.Connected})
	if seen {
		e.sayOBSStatus("obs.reconnected", feedback.Result)
	} else {
		e.sayOBSStatus("obs.connected", feedback.Result)
	}

	// Syncing the initial state is best-effort: a failure here is not worth
	// announcing, because the connection itself already was.
	controller := e.OBS()
	if controller == nil {
		return
	}
	changes := state.Changes{}
	if scenes, err := controller.Scenes(); err == nil {
		changes["scenes"] = scenes
	}
	if scene, err := controller.CurrentScene(); err == nil {
		changes["current_scene"] = scene
	}
	if streaming, err := controller.IsStreaming(); err == nil {
		changes["streaming"] = streaming
	}
	if len(changes) > 0 {
		e.store.Update(changes)
	}
}

func (e *Engine) onOBSDisconnected(reason, code string) {
	slog.Warn("OBS disconnected", "reason", reason, "kind", code)
	e.store.Update(state.Changes{"obs": state.Disconnected})

	// "Trying again" is the wrong thing to say about a password OBS will not
	// accept: trying again is exactly what will not work, and she would be
	// waiting on a reconnection that is never coming. Naming the setting is
	// the difference between her asking somebody to look, and not knowing
	// there is anything to look at.
	if code == obs.ReasonAuth {
		e.sayOBSStatus("obs.password_rejected", feedback.Error)
		return
	}
	// She closed it. It will be reconnected to whenever it opens again, and
	// that is announced; the going is not news.
	if e.obsClosedOnPurpose() {
		return
	}
	e.sayOBSStatus("obs.disconnected", feedback.Error)
}

// obsStatusGroup holds whichever OBS connection line is waiting to be said.
const obsStatusGroup = "obs-status"

// sayOBSStatus says what the OBS connection is doing now, replacing anything
// it said about the connection that has not been heard yet.
//
// Only the latest state is news. When the connection flapped every two
// seconds, each change was queued above chat and the queue never drained:
// "OBS disconnected" was being heard thirty seconds after the fact, and
// chat not at all.
func (e *Engine) sayOBSStatus(key string, priority feedback.Priority) {
	e.bus.SayKeyReplacing(obsStatusGroup, key, priority)
}

// onOBSEvent keeps the state in step with changes she made in OBS directly.
func (e *Engine) onOBSEvent(event obs.Event) {
	switch event.Kind {
	case "scene_changed":
		e.store.Update(state.Changes{"current_scene": event.SceneName})
	case "stream_state":
		e.store.Update(state.Changes{"streaming": event.Active})
		// Going live mints a new YouTube broadcast, and ending the stream
		// finishes one. Either way whatever is cached is now about a different
		// broadcast than the one she is on, so it is dropped here rather than
		// waited out -- this is the moment a new broadcast gets its own live
		// chat, and the moment the old one stops having anything to read.
		if controller := e.YouTube(); controller != nil {
			controller.InvalidateBroadcast()
		}
		// And look again now. Dropping the cache alone would leave chat
		// waiting out a timer before noticing the stream she just started.
		if ingest := e.ChatIngest(); ingest != nil {
			ingest.Recheck()
		}
	case "mute_changed":
		controller := e.OBS()
		if controller == nil {
			return
		}
		if name, err := controller.MicSourceName(); err == nil && name == event.InputName {
			e.store.Update(state.Changes{"mic_muted": event.Muted})
		}
	case "profile_changed":
		// The profile is where the stream key lives, so this is OBS reporting
		// which channel she is now set up to broadcast to -- and the sign-in
		// has to follow it, or chat and titles end up on the other channel.
		// On its own goroutine because a switch reloads the sign-in and
		// restarts chat, and this runs on the event stream, which must not
		// block: everything else OBS has to say is queued behind it.
		e.store.Update(state.Changes{"obs_profile": event.ProfileName})
		go e.followProfile(event.ProfileName)
	case "collection_reloading":
		// Every scene and source is about to be destroyed and rebuilt, so what
		// is known about them is already wrong.
		e.store.Update(state.Changes{"current_scene": "", "scenes": []string{}})
	case "collection_changed":
		e.store.Update(state.Changes{"obs_scene_collection": event.CollectionName})
		go e.refreshScene()
	}
}

// Stop shuts everything down, saying goodbye first.
func (e *Engine) Stop() {
	// Nothing learned about the current broadcast should outlive this run. The
	// cache is in memory, so a normal restart starts clean regardless -- this
	// is for the paths that keep the controller and start the engine again,
	// where a broadcast from the previous run would otherwise survive.
	if controller := e.YouTube(); controller != nil {
		controller.InvalidateBroadcast()
	}
	e.stopTako()
	e.stopTrakteer()
	e.mu.Lock()
	e.stopping = true
	reader, ingest := e.reader, e.ingest
	controller, watcher := e.obs, e.hotkey
	muteKey := e.muteKey
	e.muteKey = nil
	bindings := e.bindings
	e.bindings = nil
	removeWake, detector := e.removeWake, e.wake
	microphone := e.microphone
	e.mu.Unlock()

	if reader != nil {
		reader.Stop()
	}
	if ingest != nil {
		ingest.Stop()
	}
	if controller != nil {
		controller.Stop()
	}
	if watcher != nil {
		watcher.Stop()
	}
	if muteKey != nil {
		muteKey.Stop()
	}
	for _, bound := range bindings {
		bound.Stop()
	}
	if removeWake != nil {
		removeWake()
	}
	if detector != nil {
		detector.Close()
	}
	if microphone != nil {
		microphone.Stop()
	}
	// Otherwise ffmpeg outlives the application that started it, and the song
	// keeps playing over a machine that has been told to stop.
	e.stopSong(false)

	e.bus.SayKey("app.shutdown", feedback.Result)
	e.bus.WaitUntilIdle(10 * time.Second)
	e.bus.Stop()
}

// -- listening ----------------------------------------------------------------

func (e *Engine) onWakeWord(name string, score float64) {
	slog.Info("wake word detected", "model", name, "score", score)
	e.BeginListening()
}

func (e *Engine) onHotkeyPress() {
	e.mu.Lock()
	e.release = make(chan struct{})
	e.mu.Unlock()
	e.BeginListening()
}

// onHotkeyRelease ends the utterance without waiting for a pause, which is
// what makes hold-to-talk feel immediate.
func (e *Engine) onHotkeyRelease() {
	e.mu.Lock()
	release := e.release
	e.mu.Unlock()

	if release != nil {
		select {
		case <-release:
		default:
			close(release)
		}
	}
}

// BeginListening starts one listen, transcribe and dispatch cycle, unless one
// is already running.
func (e *Engine) BeginListening() {
	if _, ok := e.beginTurn(); !ok {
		return
	}
	go e.listenOnce()
}

// beginTurn reserves the microphone for one turn.
//
// There is one microphone and one voice, so there is one turn at a time --
// whether it was started by the hotkey, by the wake word, or by a bound key
// asking her a question it now needs answered.
func (e *Engine) beginTurn() (*capture.Stream, bool) {
	e.mu.RLock()
	stopping, microphone := e.stopping, e.microphone
	e.mu.RUnlock()

	if stopping || microphone == nil {
		return nil, false
	}

	e.listening.Lock()
	defer e.listening.Unlock()
	if e.listenBusy {
		slog.Debug("already listening; ignoring the trigger")
		return nil, false
	}
	e.listenBusy = true
	return microphone, true
}

// endTurn gives the microphone back. Every turn defers it.
func (e *Engine) endTurn() {
	e.listening.Lock()
	e.listenBusy = false
	e.listening.Unlock()

	e.store.Update(state.Changes{"listening": false})
	if detector := e.Wake(); detector != nil {
		detector.Resume()
	}
	if problem := recover(); problem != nil {
		slog.Error("listening panicked", "panic", problem)
	}
}

func (e *Engine) listenOnce() {
	defer e.endTurn()

	settings := e.Config()

	// She has started talking, so a list being read stops here rather than
	// carrying on underneath it. Before the tone, so the tone lands in the
	// quiet it is announcing.
	e.stopReadingTheList()

	// The tone is the acknowledgement: it lands immediately, about a second
	// before any spoken reply could.
	e.bus.Earcon("listening")
	e.store.Update(state.Changes{"listening": true})
	if detector := e.Wake(); detector != nil {
		detector.Pause()
	}

	microphone := e.Microphone()
	if microphone == nil {
		return
	}

	// Only the hotkey path can end an utterance early. A wake word has no
	// release, so it always ends on a pause.
	var release <-chan struct{}
	if settings.Hotkey.PushToTalk {
		e.mu.RLock()
		release = e.release
		e.mu.RUnlock()
	}

	if !e.captureAndRoute(settings, microphone, release) {
		return
	}

	// A question deserves the microphone that asked it.
	//
	// "Stop the stream? Say yes or no" used to end the listening turn, so the
	// microphone went off and answering meant saying the wake word again
	// first -- which is not what anyone does when they have just been asked a
	// question. She would answer into a microphone that was not listening,
	// hear nothing back, and have no way to see why.
	e.answerConfirmation(settings, microphone)
}

// RunCommand runs a command that nobody said.
//
// A bound key, the local API and `mikkilensd do` all come through here, which
// is what lets a Stream Deck of any brand, a mouse macro or a foot pedal drive
// the same commands as her voice: from this line down there is no difference
// between a key press and a sentence, including everything that gets said back.
//
// It returns immediately. The work happens on its own goroutine because the
// caller is a key press being reported by the Windows message loop, and
// holding that up while OBS is talked to would stall every other key on the
// machine.
func (e *Engine) RunCommand(id string, confirm bool) {
	go e.runCommand(id, confirm)
}

func (e *Engine) runCommand(id string, confirm bool) {
	defer func() {
		if problem := recover(); problem != nil {
			slog.Error("a bound command panicked", "command", id, "panic", problem)
		}
	}()

	e.router.Trigger(id, confirm)
	if !e.router.AwaitingConfirmation() {
		return
	}

	// She has just been asked a question by a key press, so the microphone has
	// to open itself. There is no key being held to answer into, and telling
	// her to press something else to answer would be a worse question than the
	// one just asked.
	microphone, ok := e.beginTurn()
	if !ok {
		// The question cannot be answered, so it must not be left hanging:
		// silence after "stop the stream?" is the one ending this must never
		// have, because it reads exactly like the stream having stopped.
		e.router.CancelPending()
		return
	}
	defer e.endTurn()

	e.store.Update(state.Changes{"listening": true})
	if detector := e.Wake(); detector != nil {
		detector.Pause()
	}
	e.answerConfirmation(e.Config(), microphone)
}

// maxConfirmTurns bounds the follow-up. An answer that keeps not being
// understood must not become an unbroken loop of being asked again.
const maxConfirmTurns = 3

// answerConfirmation keeps listening while a confirmation is open.
func (e *Engine) answerConfirmation(settings config.Config, microphone *capture.Stream) {
	heard := true

	for turn := 0; e.router.AwaitingConfirmation() && turn < maxConfirmTurns; turn++ {
		// Wait for the question to finish being asked. Recording through it
		// would capture MikkiLens's own voice and try to hear "yes" in it.
		if !e.bus.WaitUntilIdle(confirmSpeechTimeout) {
			break
		}
		// The clock starts now, when the question has actually finished being
		// asked, rather than when it was queued -- otherwise a long prompt
		// eats the time she was meant to have to answer it.
		e.router.RenewPending()
		if !e.router.AwaitingConfirmation() {
			return
		}

		e.bus.Earcon("listening")

		// No release channel here: she is answering a question, not holding a
		// key down, so the answer ends on a pause like any other sentence.
		if heard = e.captureAndRoute(settings, microphone, nil); !heard {
			break
		}
	}

	// Still open means she never answered, or never answered clearly. Either
	// way the command did not run, and that has to be said rather than left
	// as silence she might read as "done".
	if e.router.AwaitingConfirmation() {
		if heard {
			e.router.CancelPending()
		} else {
			e.router.TimeOutPending()
		}
	}
}

// minSpeechSeconds is how much speech a recording needs before it is worth
// recognising. Measured on her own voice, every spoken clip had more than two
// and a half seconds of it and every silent or noisy one had none at all, so
// this sits far from both: a one-word command is still several times longer.
const minSpeechSeconds = 0.25

// confirmSpeechTimeout caps how long to wait for a question to be spoken
// before giving up on hearing the answer.
const confirmSpeechTimeout = 20 * time.Second

// captureAndRoute records one utterance, recognizes it and routes it. It
// reports whether anything was actually heard.
func (e *Engine) captureAndRoute(
	settings config.Config, microphone *capture.Stream, release <-chan struct{},
) bool {
	utterance := capture.Record(microphone, capture.RecorderOptions{
		Aggressiveness: settings.Audio.VadAggressiveness,
		SilenceMS:      settings.Audio.SilenceMS,
		MaxSeconds:     settings.Audio.MaxUtteranceS,
		IncludePreroll: true,
	}, release)

	if utterance.IsEmpty() {
		e.bus.SayKey("listen.no_speech", feedback.Result)
		return false
	}

	// Whisper writes something down for any audio at all, so audio with no
	// speech in it must not reach it: two seconds of room tone comes back as
	// "Terima kasih kerana menonton". The recorder's own detector lets plenty
	// of noise through, so this asks a model trained on exactly that. When it
	// cannot be asked -- no ONNX runtime on this machine -- recognition runs
	// as it always did rather than refusing to listen.
	if seconds, err := silero.Default.SpeechSeconds(utterance.Audio); err != nil {
		slog.Debug("could not check the recording for speech", "error", err)
	} else if seconds < minSpeechSeconds {
		slog.Info("no speech in the recording, not transcribed",
			"audio_s", utterance.Duration, "speech_s", seconds)
		e.bus.SayKey("listen.no_speech", feedback.Result)
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	transcript, err := e.transcriber.Transcribe(ctx, utterance.Audio)
	if err != nil {
		slog.Error("could not transcribe", "error", err)
		e.bus.SayKey("error.generic", feedback.Error, i18n.Args{"reason": err.Error()})
		return false
	}
	// And the lines it invents, for whatever got past the check above.
	if stt.Phantom(transcript.Text) {
		slog.Info("dropped a line recognition invents for non-speech",
			"text", transcript.Text, "audio_s", utterance.Duration)
		e.bus.SayKey("listen.no_speech", feedback.Result)
		return false
	}
	slog.Info("heard", "text", transcript.Text,
		"audio_s", utterance.Duration, "decode_s", transcript.Elapsed)
	e.store.Update(state.Changes{"last_transcript": transcript.Text})

	if command := e.router.HandleTranscript(transcript.Text); command != "" {
		e.store.Update(state.Changes{"last_command": command})
	}
	return true
}

// -- live settings ------------------------------------------------------------

// ApplyConfig applies settings changes without a restart, so nothing needs
// restarting mid-stream.
func (e *Engine) ApplyConfig(updated config.Config) error {
	e.mu.Lock()
	previous := e.settings
	e.settings = updated
	e.mu.Unlock()

	e.bus.SetConfig(updated)

	if updated.Language.Output != previous.Language.Output {
		locale := i18n.Load(updated.Language.Output)
		e.mu.Lock()
		e.locale = locale
		e.mu.Unlock()

		e.bus.SetLocale(locale)
		e.router.SetLocale(locale)
		if reader := e.ChatReader(); reader != nil {
			reader.SetLocale(locale)
		}
		e.AdoptCommands(e.loadCommands())
	}

	if updated.Speech.Engine != previous.Speech.Engine && !usesLocalVoice(updated.Speech.Engine) {
		// The local voice holds four hundred megabytes open while it is loaded.
		// Switching away from it should give that back to the game and to
		// whatever is encoding video, not wait for a restart.
		//
		// Away from it, and only away. This used to fire on any change of
		// engine, which meant switching *to* the local voice unloaded it --
		// so choosing it, or changing anything else on that page afterwards,
		// cost a second and a half of reloading to arrive back where it
		// already was. Changing which voice reads never unloads anything
		// either: the models are the same four, and the voice is a small file
		// the loaded engine picks up on the next thing she says.
		tts.ReleaseLocal()
	}

	if updated.Speech.Engine != previous.Speech.Engine &&
		previous.Speech.Engine == tts.EngineOmni {
		// OmniVoice holds a gigabyte and a half, which is the whole reason the
		// rule above exists, three times over. The test is on what she is
		// leaving rather than on what she is arriving at: unloading on any
		// change would mean switching *to* OmniVoice unloaded it, and the
		// reload is several seconds rather than the local voice's second and a
		// half.
		tts.ReleaseOmni()
	}

	if updated.Speech.Engine != previous.Speech.Engine ||
		updated.Speech.Voice != previous.Speech.Voice ||
		updated.Speech.Rate != previous.Speech.Rate {
		// Cached audio was rendered with the previous voice.
		//
		// The volume is deliberately not in here: it is applied to the samples
		// as they are played, so cached speech is already at whatever she has
		// just set, and throwing the cache away would cost her a second on
		// every confirmation for nothing.
		tts.ClearCache()
	}

	if updated.Music.Volume != previous.Music.Volume ||
		updated.Music.DuckVolume != previous.Music.DuckVolume {
		e.applyMusicVolume(updated)
	}

	if updated.Speech.OutputDevice != previous.Speech.OutputDevice {
		e.bus.SetDevice(outputDevice(updated))
	}

	if updated.Speech.LeadInMs != previous.Speech.LeadInMs {
		devices.SetLeadIn(time.Duration(updated.Speech.LeadInMs) * time.Millisecond)
	}

	if updated.Matcher != previous.Matcher || updated.Model != previous.Model {
		e.applyUnderstander(updated)
	}

	if updated.Language.STT != previous.Language.STT {
		e.transcriber.SetLanguage(updated.Language.STT)
	}
	if updated.STT != previous.STT {
		e.transcriber.SetConfig(updated.STT)
		e.transcriber.Unload()
		go e.loadRecognition(context.Background())
	}

	if updated.Audio.InputDevice != previous.Audio.InputDevice {
		e.restartMicrophone()
	}

	// Both of these are how she gets MikkiLens's attention, and both used to
	// need a restart to take effect -- which, from the settings page, looks
	// exactly like the setting not working.
	if updated.Wake != previous.Wake {
		e.restartWakeWord()
	}
	if updated.Hotkey != previous.Hotkey {
		e.restartHotkey()
	}
	if updated.Mute != previous.Mute {
		e.restartMuteKey()
	}

	if controller := e.OBS(); controller != nil {
		if updated.OBS.Host != previous.OBS.Host ||
			updated.OBS.Port != previous.OBS.Port ||
			updated.OBS.Password != previous.OBS.Password {
			controller.SetEndpoint(updated.OBS.Host, updated.OBS.Port, updated.OBS.Password)
			controller.Disconnect() // the reconnect loop picks the new endpoint up
		}
		controller.SetMicSource(updated.OBS.MicSource)
	}

	if !updated.YouTube.SameConnection(previous.YouTube) {
		go e.RefreshYouTube(context.Background())
	}

	// Changing which overlay is watched means a new connection; changing how
	// long to stay quiet for does not, and reconnecting for it would drop a
	// hold that is running.
	if updated.Tako.Enabled != previous.Tako.Enabled ||
		updated.Tako.OverlayKey != previous.Tako.OverlayKey ||
		updated.Tako.OverlayKeyEnv != previous.Tako.OverlayKeyEnv {
		e.stopTako()
		e.startTako()
	} else if watcher := e.Tako(); watcher != nil {
		watcher.SetConfig(updated.Tako)
	}

	if updated.Trakteer.Enabled != previous.Trakteer.Enabled ||
		updated.Trakteer.Link != previous.Trakteer.Link ||
		updated.Trakteer.LinkEnv != previous.Trakteer.LinkEnv {
		e.stopTrakteer()
		e.startTrakteer()
	} else if watcher := e.Trakteer(); watcher != nil {
		watcher.SetConfig(updated.Trakteer)
	}

	if reader := e.ChatReader(); reader != nil {
		reader.SetConfig(updated.Chat)
	}
	e.router.SetConfirmTimeout(
		time.Duration(updated.Speech.ConfirmTimeoutS * float64(time.Second)))
	return nil
}

func (e *Engine) restartMicrophone() {
	e.mu.Lock()
	removeWake, microphone := e.removeWake, e.microphone
	e.removeWake, e.microphone = nil, nil
	e.mu.Unlock()

	if removeWake != nil {
		removeWake()
	}
	if microphone != nil {
		microphone.Stop()
	}

	e.startMicrophone()

	detector, stream := e.Wake(), e.Microphone()
	if detector != nil && stream != nil {
		e.mu.Lock()
		e.removeWake = stream.AddListener(detector.Feed)
		e.mu.Unlock()
	}
}

// newTranscriberFor builds a transcriber from settings alone, for the self
// test, which runs before there is an engine to ask.
func newTranscriberFor(settings config.Config) *stt.Transcriber {
	return stt.New(settings.STT, settings.Language.STT)
}

// HasRunBefore reports whether a config file already exists, which is how the
// command line knows to suggest running setup.
func HasRunBefore() bool {
	_, err := os.Stat(paths.ConfigFile())
	return err == nil
}

// StartMicrophone opens the microphone on its own, without the rest of the
// engine. The listen subcommand uses it to test that one layer in isolation.
func (e *Engine) StartMicrophone() { e.startMicrophone() }
