// Package web holds the dashboard UI, embedded into the binary and served by its local HTTP server.
package web

import _ "embed"

// Dashboard is the whole UI; /?tray selects the tray popup's compact layout.
//
//go:embed dashboard.html
var Dashboard []byte

// Models is the offline headset and earbud geometry the dashboard renders.
//
//go:embed models.js
var Models []byte
