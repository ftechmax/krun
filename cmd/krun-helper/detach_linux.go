package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// detachOutput points stdout and stderr at /dev/null. It replaces the file
// descriptors rather than os.Stdout and os.Stderr because the log package and
// the runtime write to the descriptors directly, and a write to a broken
// stdout or stderr kills a Go process with SIGPIPE.
func detachOutput() error {
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	defer func() { _ = devNull.Close() }()

	for _, fd := range []int{unix.Stdout, unix.Stderr} {
		if err := unix.Dup3(int(devNull.Fd()), fd, 0); err != nil {
			return fmt.Errorf("detach output: %w", err)
		}
	}
	return nil
}
