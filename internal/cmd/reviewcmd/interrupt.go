package reviewcmd

import (
	"os"
	"os/signal"
	"syscall"
)

// onInterrupt calls report with the exit code cr ends with when SIGINT or
// SIGTERM is about to end it, then lets the signal end it as it would have. It
// owns both signals until the returned function is called.
func onInterrupt(report func(exit int)) (stop func()) {
	ch := make(chan os.Signal, 1)
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		// Notify would undo an ignored interrupt cr inherited, as a background
		// job of a script does.
		if !signal.Ignored(sig) {
			signal.Notify(ch, sig)
		}
	}
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-ch:
			// First, so a second signal ends cr even if the report stalls.
			signal.Stop(ch)
			exit := 130
			if sig == syscall.SIGTERM {
				exit = 143
			}
			report(exit)
			self, err := os.FindProcess(os.Getpid())
			if err != nil || self.Signal(sig) != nil {
				// Windows cannot send the signal on.
				os.Exit(exit)
			}
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
