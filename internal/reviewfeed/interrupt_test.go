//go:build unix

package reviewfeed

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	statusfeed "github.com/piekstra/status-feed"
)

func TestAnInterruptEndsTheFeedIdleAndStillEndsCr(t *testing.T) {
	if os.Getenv("REVIEWFEED_TEST_CHILD") == "1" {
		Start(nil, nil, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
		fmt.Println("ready")
		time.Sleep(time.Minute)
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // The test runs its own binary.
	cmd.Env = append(os.Environ(), "REVIEWFEED_TEST_CHILD=1", statusfeed.EnvDir+"="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child said %q, %v", line, err)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) {
		t.Fatalf("child ended with %v", err)
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGINT {
		t.Errorf("child ended by %v, want the interrupt itself", exit)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("feeds = %v, want one", files)
	}
	read, err := statusfeed.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if read.End == nil || read.End.State != statusfeed.Idle || read.End.Exit != 130 {
		t.Errorf("end %+v", read.End)
	}
}
