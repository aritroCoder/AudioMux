//go:build darwin || (linux && !android)

package main

import (
	"os"
	"os/exec"
	"strconv"
)

// relaunch runs the command once this process has exited, so the new copy isn't
// turned away as a second instance.
func relaunch(name string, args ...string) func() error {
	return func() error {
		wait := "while kill -0 " + strconv.Itoa(os.Getpid()) + ` 2>/dev/null; do sleep 0.2; done; exec "$0" "$@"`
		return exec.Command("sh", append([]string{"-c", wait, name}, args...)...).Start()
	}
}
