package reviewfeed

import (
	"os"

	"golang.org/x/sys/windows"
)

// readsEscapes reports whether f is a console that interprets escape
// sequences. One without the mode prints them.
func readsEscapes(f *os.File) bool {
	var mode uint32
	if err := windows.GetConsoleMode(windows.Handle(f.Fd()), &mode); err != nil {
		return false
	}
	return mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0
}
