package reviewcmd

import (
	"os"
	"testing"

	statusfeed "github.com/piekstra/status-feed"
)

// The tests run review commands, which would report to an app running the
// tests; those about the feed name a directory of their own.
func TestMain(m *testing.M) {
	_ = os.Unsetenv(statusfeed.EnvDir)
	_ = os.Unsetenv(statusfeed.EnvParent)
	os.Exit(m.Run())
}
