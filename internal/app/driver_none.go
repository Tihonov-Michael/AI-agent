//go:build nodriver

package app

// Build with -tags nodriver to compile without the SQLite dependency
// (memory is then disabled at run time).
const sqlDriver = "none"
