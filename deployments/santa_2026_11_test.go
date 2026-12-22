package deployments

// Santa 2026.10 and 2026.11 (owner approved 2026-12-22): northpolesec/protos sync/v1.proto is identical at the commits
// Santa 2026.9 (11ba779), 2026.10 (5073669) and 2026.11 (8ec6454) pin, so the docs that name the tested releases also
// say these two work and why. The Lambda builds set CGO_ENABLED=0 (as upstream airbnb/rudolph did with its
// provided.al2023 move), so a build on a Linux host never links the bootstrap against that host's C library.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSanta2026_11_DocsSayItWorks(t *testing.T) {
	for _, rel := range []string{"README.md", "docs/configuring-santa.md", "docs/sync.md"} {
		doc := readDoc(t, rel)
		var line string
		for _, l := range strings.Split(doc, "\n") {
			if strings.Contains(l, "2026.8 or newer") && strings.Contains(l, "2026.9") {
				line = l
				break
			}
		}
		if line == "" {
			t.Errorf("%s has no paragraph saying Rudolph requires Santa 2026.8 or newer", rel)
			continue
		}
		for _, want := range []string{"2026.10", "2026.11", "unchanged since 2026.9"} {
			if !strings.Contains(line, want) {
				t.Errorf("%s's Santa requirement paragraph does not mention %q:\n%s", rel, want, line)
			}
		}
	}
}

func TestBuild_LambdaBinariesAreStatic(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "scripts", "build.sh"))
	if err != nil {
		t.Fatal(err)
	}
	linux := regexp.MustCompile(`(?m)^.*GOOS=linux.*go build.*$`).FindAllString(string(b), -1)
	if len(linux) < 4 {
		t.Fatalf("scripts/build.sh has %d linux builds, want the api, authorizer, ranker and fleet Lambdas", len(linux))
	}
	for _, l := range linux {
		if !strings.Contains(l, "CGO_ENABLED=0") {
			t.Errorf("scripts/build.sh builds a Lambda without CGO_ENABLED=0:\n%s", l)
		}
	}
}
