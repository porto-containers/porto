//go:build !windows

package runtimes

import (
	"errors"
	"os/exec"
	"syscall"

	"github.com/charmbracelet/x/xpty"
)

func PTYSupported() bool                                         { return true }
func startPTYCommand(terminal xpty.Pty, command *exec.Cmd) error { return terminal.Start(command) }

// endPTYOutput drops Porto's own handle on the child side, so the reader reaches
// the end once it has consumed the output of the exited command.
func endPTYOutput(terminal xpty.Pty) bool {
	unix, ok := terminal.(*xpty.UnixPty)
	return ok && unix.Slave().Close() == nil
}

// Linux reports EIO instead of EOF when no process holds the child side.
func ptyOutputEnded(err error) bool { return errors.Is(err, syscall.EIO) }
