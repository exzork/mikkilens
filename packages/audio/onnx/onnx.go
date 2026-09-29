// Package onnx loads the ONNX Runtime shared library, once, for everything in
// the process that needs it.
//
// Two subsystems now run models: the wake word listens through three small
// ones, and the local voice speaks through four large ones. The runtime itself
// is a single global -- initializing it twice is not a thing the C API allows
// -- so finding the library and starting it lives here rather than in either
// of them, and whichever asks first pays for it.
//
// It is a separate download rather than something linked in, because the build
// that suits her machine (CPU, CUDA, DirectML) is her choice, and shipping one
// would be shipping the wrong one.
package onnx

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/exzork/mikkilens/packages/core/paths"
)

// RuntimeVersion is the ONNX Runtime this build needs.
//
// It must match the ORT C API version onnxruntime_go was built against --
// ORT_API_VERSION 29 in v1.35.0, which is runtime 1.29. An older library loads
// and then refuses at startup with "Error setting ORT API base", which reads
// as a broken feature rather than as a version that needs bumping alongside
// the Go dependency.
//
// It is declared here, next to the code that loads the library, rather than
// next to the code that downloads it: the version is a property of what we
// link against, and the downloader is only one of the things that needs to
// know it.
const RuntimeVersion = "1.29.0"

// Error is a runtime failure worth reporting aloud.
type Error struct{ Reason string }

func (e *Error) Error() string { return e.Reason }

var (
	startOnce sync.Once
	startErr  error
)

// Start loads the library and initializes the runtime. It is idempotent and
// safe from any goroutine; every caller after the first gets the same answer.
func Start() error {
	startOnce.Do(func() {
		if ort.IsInitialized() {
			return
		}
		library, err := findLibrary()
		if err != nil {
			startErr = err
			return
		}
		reachable(library)
		ort.SetSharedLibraryPath(library)
		if err := ort.InitializeEnvironment(); err != nil {
			startErr = &Error{Reason: startupReason(library, err)}
		}
	})
	return startErr
}

// Available reports whether models can run at all, for the callers that would
// rather choose something else than fail.
func Available() bool { return Start() == nil }

// startupReason turns the runtime's own refusal into something worth hearing.
//
// Said as-is, a version mismatch names neither the file at fault nor anything
// to do about it, which when the message only ever arrives by ear is the
// difference between a fixable problem and a feature that has simply stopped
// working.
//
// The file is named rather than deleted here. Removing something of hers on
// her behalf, at startup, because a library disagreed about a version number,
// is not a decision this code should be making on its own.
func startupReason(library string, err error) string {
	reason := "the ONNX runtime could not start: " + err.Error()
	if !strings.Contains(err.Error(), "ORT API base") {
		return reason
	}
	return fmt.Sprintf("%s in %s is not the version MikkiLens needs (%s). "+
		"Delete it and start again to fetch the right one.",
		filepath.Base(library), filepath.Dir(library), RuntimeVersion)
}

// Found reports whether the shared library is where it needs to be, without
// loading it.
//
// The settings page asks before it offers the wake-word list, so an empty list
// is explained as "the runtime is missing" rather than shown as a dropdown
// with nothing in it.
func Found() error {
	_, err := findLibrary()
	return err
}

// CUDADir holds a runtime built with the CUDA provider in it.
//
// A directory of its own, searched first, so both builds can sit on the
// machine at once -- the same arrangement the whisper GPU build uses, for the
// same reason. The CUDA build is a superset: everything that ran on the
// processor still runs on the processor unless it asks for the card, and only
// OmniVoice asks. So preferring it when it is there costs the wake word and
// Supertonic nothing.
func CUDADir() string { return filepath.Join(paths.ModelsDir(), "cuda") }

// cudnnLibraries are the parts of cuDNN a graph of convolutions loads. cuDNN
// opens most of them only when the first convolution runs, so a download that
// stopped halfway does not fail when a session is created -- it fails in the
// middle of a sentence. Checking every one of them first is what keeps that
// from happening.
var cudnnLibraries = []string{
	"cudnn64_9.dll",
	"cudnn_cnn64_9.dll",
	"cudnn_engines_precompiled64_9.dll",
	"cudnn_engines_runtime_compiled64_9.dll",
	"cudnn_graph64_9.dll",
	"cudnn_heuristic64_9.dll",
	"cudnn_ops64_9.dll",
}

// CuDNNInstalled reports whether cuDNN is beside the graphics runtime, which is
// what decides whether a model with convolutions can be given to the card.
func CuDNNInstalled() bool {
	for _, name := range cudnnLibraries {
		info, err := os.Stat(filepath.Join(CUDADir(), name))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

func findLibrary() (string, error) {
	names := []string{"onnxruntime.dll", "libonnxruntime.so", "libonnxruntime.dylib"}
	directories := []string{
		CUDADir(),
		paths.ModelsDir(),
		filepath.Join(paths.ModelsDir(), "onnxruntime"),
		filepath.Join(paths.Root(), "vendor", "onnxruntime"),
		paths.Root(),
	}
	for _, directory := range directories {
		for _, name := range names {
			candidate := filepath.Join(directory, name)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate, nil
			}
		}
	}
	return "", &Error{Reason: "onnxruntime.dll was not found; put it in data/models"}
}

// Options keep the runtime from taking the whole machine.
//
// By default ONNX Runtime sizes a thread pool to the core count for every
// session, and those threads spin rather than sleep while waiting for work.
// Several sessions of that pegged every core on this machine and made typing
// lag in other applications -- on a box that is also encoding video, which is
// the one thing MikkiLens must never disturb.
//
// threads is how many the model in hand is worth. One is right for the wake
// word, whose models are tiny and score a chunk in about six milliseconds
// against the eighty milliseconds of audio it represents; there is nothing for
// a pool to do but burn power. The voice is the other case, where the work is
// real and a second core roughly halves the wait.
func Options(threads int) (*ort.SessionOptions, error) {
	if threads < 1 {
		threads = 1
	}
	options, err := ort.NewSessionOptions()
	if err != nil {
		return nil, &Error{Reason: "could not configure the ONNX runtime: " + err.Error()}
	}

	failed := func(err error) (*ort.SessionOptions, error) {
		options.Destroy()
		return nil, &Error{Reason: "could not configure the ONNX runtime: " + err.Error()}
	}

	if err := options.SetIntraOpNumThreads(threads); err != nil {
		return failed(err)
	}
	if err := options.SetInterOpNumThreads(1); err != nil {
		return failed(err)
	}
	if err := options.SetExecutionMode(ort.ExecutionModeSequential); err != nil {
		return failed(err)
	}

	// Spinning is what actually burns the cores. It is a performance knob for
	// servers running back-to-back batches, and the opposite of what a
	// background listener wants.
	for key, value := range map[string]string{
		"session.intra_op.allow_spinning": "0",
		"session.inter_op.allow_spinning": "0",
	} {
		if err := options.AddSessionConfigEntry(key, value); err != nil {
			// An older runtime may not know the key. Not worth failing over:
			// the thread limits above already do most of the work.
			slog.Debug("the ONNX runtime did not accept a setting", "key", key, "error", err)
		}
	}
	return options, nil
}

// Accelerated builds options that would rather run on the graphics card.
//
// Only one model in MikkiLens is big enough for this question to arise.
// Supertonic and the wake word are small enough that moving them to a graphics
// card would cost more in copying than it saved in arithmetic; OmniVoice is a
// 0.6B-parameter language model run thirty-two times per sentence, and on a
// processor that is about twenty-five seconds of work for every second of
// speech. On a card it is faster than real time. That is not a tuning
// difference, it is the difference between a usable voice and an unusable one.
//
// The second return value is whether the card was actually taken, because that
// is worth saying out loud rather than leaving to be inferred from how long
// the first sentence took. A refusal is not an error: the CUDA provider is
// absent from the processor-only runtime, which is the one most people have,
// and falling back to it is the correct outcome rather than a failure.
func Accelerated(threads int, device int) (*ort.SessionOptions, bool, error) {
	options, err := Options(threads)
	if err != nil {
		return nil, false, err
	}
	if err := options.AppendExecutionProviderCUDA(cudaOptions(device)); err != nil {
		slog.Info("the graphics card is not available to the ONNX runtime; "+
			"using the processor", "reason", err)
		return options, false, nil
	}
	return options, true, nil
}

// cudaOptions are how the card is asked for.
//
// The arena is capped rather than left to grow. ONNX Runtime's default is to
// take memory as it needs it and never give it back, which on a machine whose
// graphics card is also holding a game and whatever OBS is encoding is exactly
// the wrong default -- the failure it produces is not a slow voice but a
// dropped frame in somebody else's capture. Two gigabytes is enough for this
// model with room over, and leaves the card to its real job.
func cudaOptions(device int) *ort.CUDAProviderOptions {
	options, err := ort.NewCUDAProviderOptions()
	if err != nil {
		return nil
	}
	if err := options.Update(map[string]string{
		"device_id":                 strconv.Itoa(device),
		"gpu_mem_limit":             strconv.Itoa(2 * 1024 * 1024 * 1024),
		"arena_extend_strategy":     "kSameAsRequested",
		"cudnn_conv_algo_search":    "HEURISTIC",
		"do_copy_in_default_stream": "1",
		// cuDNN otherwise reserves the largest workspace any convolution
		// could use, for a few percent of speed on the decoder -- a run
		// that takes milliseconds either way.
		"cudnn_conv_use_max_workspace": "0",
	}); err != nil {
		slog.Debug("the CUDA provider did not accept a setting", "error", err)
	}
	return options
}

// Shrinking returns run options that hand the card back whatever a run no
// longer needs, or nil when the runtime will not do it.
//
// The arena keeps every buffer it has ever allocated, sized for the longest
// line said so far. Measured on OmniVoice, that grew by close to a gigabyte
// over a few dozen lines of mixed lengths and never came down, on a card that
// OBS's encoder and VTube Studio are sharing. Asked once at the end of each
// line, the arena lets go of it again; what remains is the model itself.
func Shrinking() *ort.RunOptions {
	options, err := ort.NewRunOptions()
	if err != nil {
		return nil
	}
	if err := options.AddRunConfigEntry(
		"memory.enable_memory_arena_shrinkage", "gpu:0"); err != nil {
		slog.Debug("the ONNX runtime cannot shrink its arena", "error", err)
		_ = options.Destroy()
		return nil
	}
	return options
}

// reachable puts the runtime's own directory where Windows will look for the
// libraries it depends on.
//
// The processor-only runtime is one self-contained file and needs none of
// this. The CUDA build is not: onnxruntime.dll loads a provider DLL, and that
// provider loads cuBLAS, and cuBLAS is found by the ordinary search path --
// which does not include the directory of the DLL that asked for it. Without
// this, a complete and correct installation fails with "LoadLibrary failed for
// cublasLt64_12.dll", falls back to the processor, and the only visible
// symptom is that every sentence takes half a minute.
//
// Prepended rather than appended, so a matching pair of libraries is preferred
// over whatever else on the machine happens to share a name with one of them.
func reachable(library string) {
	directory := filepath.Dir(library)
	current := os.Getenv("PATH")
	if strings.HasPrefix(current, directory+string(os.PathListSeparator)) {
		return
	}
	if err := os.Setenv("PATH", directory+string(os.PathListSeparator)+current); err != nil {
		slog.Debug("could not put the runtime on the search path", "error", err)
	}
}
