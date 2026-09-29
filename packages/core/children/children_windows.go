//go:build windows

package children

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	jobOnce sync.Once
	job     windows.Handle
	jobErr  error
)

// theJob is created once and never closed on purpose: the handle closing when
// this process ends is what kills everything in it.
func theJob() (windows.Handle, error) {
	jobOnce.Do(func() {
		handle, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			jobErr = err
			return
		}
		var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(handle,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
			_ = windows.CloseHandle(handle)
			jobErr = err
			return
		}
		job = handle
	})
	return job, jobErr
}

func adopt(pid int) error {
	job, err := theJob()
	if err != nil {
		return err
	}
	process, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	return windows.AssignProcessToJobObject(job, process)
}

// Sweep ends programs running from inside one directory that no MikkiLens is
// looking after any more, and reports how many.
//
// Only one engine runs at a time, so anything running from its own models
// directory when it starts was left behind by an earlier one -- most often a
// whisper-server from before the job object existed. The directory is the
// whole test: nothing of hers lives in there, and nothing of ours lives
// anywhere else.
func Sweep(directory string) int {
	root, err := filepath.Abs(directory)
	if err != nil {
		return 0
	}
	root = strings.ToLower(filepath.Clean(root)) + string(filepath.Separator)

	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(snapshot)

	self := uint32(os.Getpid())
	ended := 0
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ProcessID == self || entry.ProcessID == 0 {
			continue
		}
		path := imagePath(entry.ProcessID)
		if path == "" || !strings.HasPrefix(strings.ToLower(path), root) {
			continue
		}
		if kill(entry.ProcessID) {
			slog.Info("ended a helper program an earlier MikkiLens left running",
				"program", filepath.Base(path), "pid", entry.ProcessID)
			ended++
		}
	}
	return ended
}

func imagePath(pid uint32) string {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(process)
	buffer := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buffer))
	if err := windows.QueryFullProcessImageName(process, 0, &buffer[0], &size); err != nil {
		return ""
	}
	return windows.UTF16ToString(buffer[:size])
}

func kill(pid uint32) bool {
	process, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	return windows.TerminateProcess(process, 1) == nil
}
