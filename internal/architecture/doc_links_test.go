package architecture_test

import (
	"io/fs"
	"net/url"
	"os"
	"path"
	"regexp"
	"testing"
)

func TestLocalDocumentationLinks(t *testing.T) {
	root, err := os.OpenRoot(repoRootFromTest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	link := regexp.MustCompile(`\]\(([^()[:space:]]+)\)`)
	for _, pattern := range []string{"*.md", "docs/*.md", "scripts/*.md", "starter-agents/*.md"} {
		files, err := fs.Glob(root.FS(), pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			data, err := fs.ReadFile(root.FS(), file)
			if err != nil {
				t.Fatal(err)
			}
			for _, match := range link.FindAllSubmatch(data, -1) {
				target, err := url.Parse(string(match[1]))
				if err != nil {
					t.Errorf("%s: %v", file, err)
					continue
				}
				if target.IsAbs() || target.Host != "" || target.Path == "" {
					continue
				}
				dest := path.Join(path.Dir(file), target.Path)
				if _, err := fs.Stat(root.FS(), dest); err != nil {
					t.Errorf("%s links to %s: %v", file, target, err)
				}
			}
		}
	}
}
