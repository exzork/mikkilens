// Package children makes sure the programs MikkiLens starts end when it does.
//
// Speech recognition, the song decoder and the song resolver are separate
// programs. On Windows a child process outlives its parent: when the engine is
// ended from outside -- the settings app stops it with TerminateProcess, an
// update replaces it, it crashes -- nothing runs to close them. Each run left a
// whisper-server behind holding its model, about a gigabyte of memory and half
// a gigabyte of the graphics card, and they piled up until the machine was
// restarted. On the PC that is also encoding her stream, that is the stream
// stuttering for no visible reason, cured only by closing everything.
//
// So every child is put in a job object that kills whatever is in it when the
// engine's handle on it closes -- which Windows does however the engine ends.
package children

import (
	"log/slog"
	"os/exec"
)

// Start starts a command and ties its life to this process.
func Start(command *exec.Cmd) error {
	if err := command.Start(); err != nil {
		return err
	}
	Adopt(command)
	return nil
}

// Run is exec.Cmd.Run for a command that must not outlive this process.
func Run(command *exec.Cmd) error {
	if err := Start(command); err != nil {
		return err
	}
	return command.Wait()
}

// Adopt ties a started command's life to this process. A failure is logged and
// otherwise ignored: the child still runs, it is only not cleaned up for us.
func Adopt(command *exec.Cmd) {
	if command == nil || command.Process == nil {
		return
	}
	if err := adopt(command.Process.Pid); err != nil {
		slog.Warn("could not tie a helper program to MikkiLens",
			"program", command.Path, "error", err)
	}
}
