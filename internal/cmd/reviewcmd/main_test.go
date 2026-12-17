package reviewcmd

import (
	"os"
	"testing"

	report "github.com/open-cli-collective/cli-common/progress"
)

// The tests run review commands, which would report to an app running the
// tests; those about the feed name a directory of their own.
func TestMain(m *testing.M) {
	_ = os.Unsetenv(report.EnvDir)
	_ = os.Unsetenv(report.EnvParent)
	os.Exit(m.Run())
}
