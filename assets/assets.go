// Package assets embeds the app icon. icon.svg is the master; the other icon files are renders of it.
package assets

import _ "embed"

//go:embed icon.svg
var Icon []byte
