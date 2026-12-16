//go:build !windows

package reviewfeed

import (
	"os"

	"golang.org/x/term"
)

func readsEscapes(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }
