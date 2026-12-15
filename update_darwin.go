package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// The new app replaces this bundle in place, so Dock and Login Items entries keep pointing at it.
func applyUpdate(zip string) (func() error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	bundle := filepath.Dir(filepath.Dir(filepath.Dir(exe))) // AudioMux.app/Contents/MacOS/audiomux
	if filepath.Ext(bundle) != ".app" {
		return nil, errors.New("only the installed AudioMux app can update itself")
	}
	staging, old := bundle+".update", bundle+".old" // beside the bundle, so renames stay on one volume
	os.RemoveAll(staging)
	os.RemoveAll(old)
	defer os.RemoveAll(staging)
	if out, err := exec.Command("ditto", "-x", "-k", zip, staging).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("couldn't unpack the update: %s", bytes.TrimSpace(out))
	}
	if err := os.Rename(bundle, old); err != nil {
		return nil, fmt.Errorf("couldn't replace the app: %w", err)
	}
	if err := os.Rename(filepath.Join(staging, "AudioMux.app"), bundle); err != nil {
		os.Rename(old, bundle)
		return nil, fmt.Errorf("couldn't replace the app: %w", err)
	}
	os.RemoveAll(old)
	return relaunch("open", bundle), nil
}
