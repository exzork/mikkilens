package omnivoice

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// How much of the graphics card OmniVoice holds, and whether it keeps growing
// as lines of different lengths are said. It shares the card with OBS's
// encoder and VTube Studio, so what matters is the level it settles at after a
// stream's worth of mixed lines, not after one.
//
//	MIKKILENS_LIVE=1 go test ./packages/audio/tts/omnivoice -run VRAM -v
func TestVRAMAcrossMixedLinesLive(t *testing.T) {
	liveOrSkip(t)
	before := cardUsed(t)

	engine, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer engine.Close()
	if !engine.Accelerated() {
		t.Skip("OmniVoice is not on the graphics card here")
	}
	loaded := cardUsed(t)
	t.Logf("loaded: +%d MiB", loaded-before)

	lines := []string{
		"andi, halo kak",
		"budi, kak mikkiru semangat ya streamnya, aku nonton dari tadi pagi sampai sekarang belum tidur lho kak",
		"Ada lima lagu. Satu, Monokrom dari Tulus. Dua, Sewindu dari Tulus. Tiga, Hati-Hati di Jalan dari Tulus. Empat, Interaksi dari Tulus. Lima, Pamit dari Tulus.",
		"citra, wkwk",
		"Sekarang ada seratus dua puluh tiga penonton.",
		"dewi, kak itu tadi bosnya susah banget ya, aku juga kalah terus di situ, ada tips nggak kak buat lewatin fase keduanya",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	peak := loaded
	for round := 1; round <= 3; round++ {
		for _, line := range lines {
			started := time.Now()
			if _, err := engine.Speak(ctx, line, Options{Voice: "mikkiru"}); err != nil {
				t.Fatalf("Speak: %v", err)
			}
			used := cardUsed(t)
			peak = max(peak, used)
			t.Logf("round %d, %3d chars, %5v: +%d MiB", round, len(line),
				time.Since(started).Round(time.Millisecond), used-before)
		}
	}
	t.Logf("settled at +%d MiB, peak +%d MiB", cardUsed(t)-before, peak-before)
}

func cardUsed(t *testing.T) int {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	out, err := exec.Command("nvidia-smi", "--query-gpu=memory.used",
		"--format=csv,noheader,nounits").Output()
	if err != nil {
		t.Skipf("nvidia-smi: %v", err)
	}
	used, err := strconv.Atoi(strings.TrimSpace(strings.Split(string(out), "\n")[0]))
	if err != nil {
		t.Fatalf("nvidia-smi said %q", out)
	}
	return used
}
