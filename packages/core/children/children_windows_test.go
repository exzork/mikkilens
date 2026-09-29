//go:build windows

package children

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Stands in for the engine: starts a long-running helper through Start,
// prints its pid, and waits to be killed.
func TestHelperEngine(t *testing.T) {
	if os.Getenv("CHILDREN_HELPER_ENGINE") != "1" {
		t.Skip("run only as a helper")
	}
	helper := exec.Command("ping", "-n", "60", "127.0.0.1")
	helper.Stdout = io.Discard
	if err := Start(helper); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("child " + strconv.Itoa(helper.Process.Pid) + "\n")
	time.Sleep(time.Minute)
}

// The settings app stops the engine with TerminateProcess, so nothing in the
// engine runs on the way out. Its helpers have to go anyway.
func TestAHelperEndsWhenTheEngineIsKilled(t *testing.T) {
	engine := exec.Command(os.Args[0], "-test.run", "^TestHelperEngine$", "-test.v")
	engine.Env = append(os.Environ(), "CHILDREN_HELPER_ENGINE=1")
	out, err := engine.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Process.Kill() })

	pid := 0
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		if rest, ok := strings.CutPrefix(lines.Text(), "child "); ok {
			pid, _ = strconv.Atoi(rest)
			break
		}
	}
	if pid == 0 {
		t.Fatal("the helper engine never started its child")
	}
	if !alive(uint32(pid)) {
		t.Fatal("the child was not running to begin with")
	}

	if err := engine.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = engine.Wait()

	deadline := time.Now().Add(3 * time.Second)
	for alive(uint32(pid)) {
		if time.Now().After(deadline) {
			_ = kill(uint32(pid))
			t.Fatal("the helper outlived the engine that started it")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Left over from an earlier run, from inside our own directory: ended.
func TestSweepEndsWhatRunsFromTheDirectory(t *testing.T) {
	directory := t.TempDir()
	system, _ := windows.GetSystemDirectory()
	original, err := os.ReadFile(filepath.Join(system, "PING.EXE"))
	if err != nil {
		t.Skip("no ping.exe to copy")
	}
	copied := filepath.Join(directory, "leftover.exe")
	if err := os.WriteFile(copied, original, 0o755); err != nil {
		t.Fatal(err)
	}
	leftover := exec.Command(copied, "-n", "60", "127.0.0.1")
	if err := leftover.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leftover.Process.Kill() })

	if ended := Sweep(directory); ended != 1 {
		t.Fatalf("swept %d, want 1", ended)
	}
	done := make(chan struct{})
	go func() { _ = leftover.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the leftover program is still running")
	}
}

func alive(pid uint32) bool {
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	event, _ := windows.WaitForSingleObject(process, 0)
	return event == uint32(windows.WAIT_TIMEOUT)
}
