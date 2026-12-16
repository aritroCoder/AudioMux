//go:build !android

package main

import (
	"errors"
	"os"
	"os/exec"
)

// apt installs the .deb as root after the desktop's password prompt. --reinstall because
// prereleases of one version share the package's version number.
func applyUpdate(deb string) (func() error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if exe != "/usr/bin/"+appID {
		return nil, errors.New("only AudioMux installed from its .deb package can update itself")
	}
	if err := exec.Command("pkexec", "apt-get", "install", "-y", "--reinstall", deb).Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 126 {
			return nil, errors.New("the update was cancelled")
		}
		return nil, errors.New("couldn't install the update: " + err.Error())
	}
	return relaunch(exe), nil
}
