// Package feedtest decodes the subset of status feed 1.0 emitted by cr.
// Keep the wire fields independent of the writer's JSON tags.
package feedtest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Line contains the wire fields asserted by review tests.
type Line struct {
	Type, T, Feed, Run, App, Title, Parent, Rel, ID, State, Msg string
	Progress                                                    *int
	Exit                                                        int
	Outcome                                                     map[string]string
}

// Feed holds the latest status for each record and the run metadata.
type Feed struct {
	Run     Line
	Links   []Line
	Records map[string]Line
	End     *Line
}

// ReadFile reads a complete or in-progress test feed.
func ReadFile(path string) (*Feed, error) {
	file, err := os.Open(path) // #nosec G304 -- tests pass a file in a temporary directory.
	if err != nil {
		return nil, err
	}
	defer file.Close()
	f := &Feed{Records: make(map[string]Line)}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var l Line
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			return nil, err
		}
		if _, err := time.Parse(time.RFC3339, l.T); err != nil {
			return nil, err
		}
		if len(scanner.Bytes()) >= 8192 || f.End != nil || (f.Run.Run == "" && l.Type != "run") {
			return nil, fmt.Errorf("invalid feed line %q", scanner.Text())
		}
		switch l.Type {
		case "run":
			if f.Run.Run != "" || l.Feed != "1.0" || l.Run+".jsonl" != filepath.Base(path) {
				return nil, fmt.Errorf("invalid header %q", scanner.Text())
			}
			f.Run = l
		case "status":
			f.Records[l.ID] = l
		case "link":
			f.Links = append(f.Links, l)
		case "end":
			f.End = &l
		default:
			return nil, fmt.Errorf("unexpected record %q", l.Type)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if f.Run.Run == "" {
		return nil, fmt.Errorf("missing run")
	}
	return f, nil
}
