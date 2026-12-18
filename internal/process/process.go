package process

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"
)

func NewCommand(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	configure(cmd)
	cmd.Cancel = func() error {
		return Kill(cmd)
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

type Running struct {
	Cmd *exec.Cmd
}

func ShellCommand(ctx context.Context, dir, command string, port int) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
	shell, flag := systemShell()
	cmd, stdout, stderr, err := Command(ctx, dir, shell, flag, command)
	if err != nil {
		return nil, nil, nil, err
	}
	cmd.Env = portEnvironment(port)
	return cmd, stdout, stderr, nil
}

// NewShellCommand is ShellCommand for callers that collect the output themselves.
func NewShellCommand(ctx context.Context, dir, command string, port int) *exec.Cmd {
	shell, flag := systemShell()
	cmd := NewCommand(ctx, dir, shell, flag, command)
	cmd.Env = portEnvironment(port)
	return cmd
}

func systemShell() (string, string) {
	if runtime.GOOS == "windows" {
		return "cmd", "/C"
	}
	return "/bin/sh", "-c"
}

func portEnvironment(port int) []string {
	return append(os.Environ(), "PORT="+itoa(port), "PORTO_PORT="+itoa(port))
}

func Command(ctx context.Context, dir, name string, args ...string) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
	cmd := NewCommand(ctx, dir, name, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		return nil, nil, nil, err
	}
	return cmd, stdout, stderr, nil
}

const maxStreamLine = 1024 * 1024

// Stream calls fn for each output line. Like a terminal, a carriage return
// restarts the line, so a progress display yields only its final state. A line
// over maxStreamLine is cut rather than stopping the reader, because an unread
// pipe would block the process that writes to it.
func Stream(r io.Reader, fn func(string) error) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	var line []byte
	dropped := 0
	returned := false
	emit := func() error {
		text := string(line)
		if dropped > 0 {
			text += fmt.Sprintf(" [truncated %d bytes]", dropped)
		}
		line, dropped, returned = line[:0], 0, false
		return fn(text)
	}
	for {
		b, err := reader.ReadByte()
		if err != nil {
			if len(line) > 0 {
				if emitErr := emit(); emitErr != nil {
					return emitErr
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch {
		case b == '\n':
			if err := emit(); err != nil {
				return err
			}
		case b == '\r':
			returned = true
		default:
			if returned {
				line, dropped, returned = line[:0], 0, false
			}
			if len(line) < maxStreamLine {
				line = append(line, b)
			} else {
				dropped++
			}
		}
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	b := [20]byte{}
	i := len(b)
	n := v
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
