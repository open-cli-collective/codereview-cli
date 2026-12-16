//go:build unix

package reviewcmd

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	statusfeed "github.com/piekstra/status-feed"
	"github.com/piekstra/status-feed/osc7501"

	"github.com/open-cli-collective/codereview-cli/internal/reviewfeed"
)

func TestASignalEndsTheReportsIdleAndStillEndsCr(t *testing.T) {
	if dir := os.Getenv("REVIEWCMD_TEST_FEED"); dir != "" {
		getenv := func(key string) string { return map[string]string{statusfeed.EnvDir: dir}[key] }
		feed := reviewfeed.Start(getenv, os.Stderr, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
		defer onInterrupt(feed.Interrupt)()
		fmt.Println("ready")
		time.Sleep(2 * time.Second)
		return
	}
	tests := []struct {
		name    string
		signal  syscall.Signal
		ignored bool
		exit    int
	}{
		{"interrupt", syscall.SIGINT, false, 130},
		{"terminate", syscall.SIGTERM, false, 143},
		{"an interrupt cr was started ignoring", syscall.SIGINT, true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			script := `exec "$0" "$@"`
			if tt.ignored {
				script = `trap "" INT; ` + script
			}
			cmd := exec.Command("sh", "-c", script, os.Args[0], "-test.run=^TestASignalEndsTheReportsIdleAndStillEndsCr$") //nolint:gosec // The test runs its own binary.
			cmd.Env = append(os.Environ(), "REVIEWCMD_TEST_FEED="+dir)
			var terminal bytes.Buffer
			cmd.Stderr = &terminal
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			stdout := bufio.NewReader(out)
			if line, err := stdout.ReadString('\n'); err != nil || line != "ready\n" {
				t.Fatalf("child said %q, %v", line, err)
			}
			if err := cmd.Process.Signal(tt.signal); err != nil {
				t.Fatal(err)
			}
			_, _ = stdout.WriteTo(new(bytes.Buffer))
			err = cmd.Wait()

			files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
			if len(files) != 1 {
				t.Fatalf("feeds = %v, want one", files)
			}
			read, rerr := statusfeed.ReadFile(files[0])
			if rerr != nil {
				t.Fatal(rerr)
			}
			if tt.ignored {
				if err != nil || read.End != nil {
					t.Errorf("child ended with %v, feed end %+v: want it to run on", err, read.End)
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("child ended with %v", err)
			}
			if status, ok := exit.Sys().(syscall.WaitStatus); !ok || status.Signal() != tt.signal {
				t.Errorf("child ended by %v, want the signal itself", exit)
			}
			if read.End == nil || read.End.State != statusfeed.Idle || read.End.Exit != tt.exit {
				t.Errorf("feed end %+v", read.End)
			}
			want, err := osc7501.Encode(osc7501.Report{App: "cr", State: osc7501.Idle, Msg: "Interrupted"})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(terminal.String(), string(want)) {
				t.Errorf("terminal got %q, want it to end with %q", terminal.String(), want)
			}
		})
	}
}
