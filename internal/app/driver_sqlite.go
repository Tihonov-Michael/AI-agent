//go:build !nodriver

package app

import _ "modernc.org/sqlite" // pure-Go SQLite driver (no cgo), registers the name "sqlite"

const sqlDriver = "sqlite"
