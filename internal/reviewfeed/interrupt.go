package reviewfeed

import (
	"os"
	"os/signal"
	"syscall"

	statusfeed "github.com/piekstra/status-feed"
)

// onInterrupt ends run as interrupted when a signal is about to end cr, then
// lets the signal end it as it would have. The returned function stops that.
func onInterrupt(run *statusfeed.Run) (stop func()) {
	ch := make(chan os.Signal, 1)
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		// Notify would undo an ignore cr inherited, as under nohup.
		if !signal.Ignored(sig) {
			signal.Notify(ch, sig)
		}
	}
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-ch:
			exit := 130
			if sig == syscall.SIGTERM {
				exit = 143
			}
			_ = run.End(statusfeed.End{Exit: exit, State: statusfeed.Idle, Msg: "Interrupted"})
			signal.Stop(ch)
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
