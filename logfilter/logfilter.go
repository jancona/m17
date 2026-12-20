// Package logfilter filters the log by level, for m17-gateway and
// m17-bridge. docs/logging.md says what each level is for.
package logfilter

import (
	"io"
	"slices"

	"github.com/hashicorp/logutils"
)

// Levels are the log levels, lowest first.
var Levels = []string{"DEBUG", "INFO", "WARN", "ERROR"}

// Valid reports whether level is one of Levels.
func Valid(level string) bool {
	return slices.Contains(Levels, level)
}

// New returns a writer that passes to w the log lines at min or above.
// A line without a level in brackets passes too: log every message with
// one.
func New(min string, w io.Writer) io.Writer {
	ls := make([]logutils.LogLevel, len(Levels))
	for i, l := range Levels {
		ls[i] = logutils.LogLevel(l)
	}
	return &logutils.LevelFilter{Levels: ls, MinLevel: logutils.LogLevel(min), Writer: w}
}
