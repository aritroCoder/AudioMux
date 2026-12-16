package main

import "os/exec"

// The installer closes this copy, replaces it silently and opens the new one (its /relaunch option).
func applyUpdate(installer string) (func() error, error) {
	return exec.Command(installer, "/S", "/relaunch").Start, nil
}
