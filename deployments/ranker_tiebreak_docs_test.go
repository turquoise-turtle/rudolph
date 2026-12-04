package deployments

// Blocked and Allowed tie-break (owner approved, 2026-12-04): the first 100 rows of the Blocked and Allowed top lists
// are ordered by Count, then Machines, then FileSHA256. The change is in the ranker's code only, so an existing
// deployment needs no Terraform or IAM change: `make deploy` updates the ranker, and the lists take the new order at
// its next run. Upgrade step 38 says so.

import (
	"regexp"
	"strings"
	"testing"
)

func TestDocs_BlockedAndAllowedOrderedByCountThenMachines(t *testing.T) {
	doc := readDoc(t, "docs/events-table.md")
	start := strings.Index(doc, "\n## Top binaries\n")
	if start < 0 {
		t.Fatal("docs/events-table.md has no \"## Top binaries\" section")
	}
	section := doc[start+1:]
	if end := strings.Index(section[1:], "\n## "); end >= 0 {
		section = section[:end+1]
	}

	if regexp.MustCompile("ordered by `Count`, highest first, then by `FileSHA256`").MatchString(section) {
		t.Error("docs/events-table.md still says the Blocked and Allowed lists are ordered by Count, then FileSHA256")
	}
	order := regexp.MustCompile("`Count`.*`Machines`.*`FileSHA256`")
	found := false
	for _, line := range strings.Split(section, "\n") {
		if !strings.Contains(line, "`Blocked`") || !strings.Contains(line, "`Allowed`") || !strings.Contains(line, "100") {
			continue
		}
		if order.MatchString(line) {
			found = true
		}
	}
	if !found {
		t.Error("docs/events-table.md's Top binaries section does not say the first 100 rows of the `Blocked` and `Allowed` lists are ordered by `Count`, then `Machines`, then `FileSHA256`")
	}
}

func TestDocs_BlockedAndAllowedTieBreakUpgradeStep(t *testing.T) {
	doc := readDoc(t, "docs/deploy.md")
	heading := regexp.MustCompile(`\n### 38\. [^\n]*\n`).FindStringIndex(doc)
	if heading == nil {
		t.Fatal("docs/deploy.md has no upgrade step \"### 38. ...\"")
	}
	step := doc[heading[0]+1:]
	if end := regexp.MustCompile(`\n#{1,3} `).FindStringIndex(step[1:]); end != nil {
		step = step[:end[0]+1]
	}
	for _, want := range []string{"ranker", "Blocked", "Allowed", "Count", "Machines", "FileSHA256", "make deploy"} {
		if !strings.Contains(step, want) {
			t.Errorf("upgrade step 38 does not mention %s", want)
		}
	}
	for _, c := range []struct {
		what string
		re   string
	}{
		{"that the new order applies from the ranker's next run", `(?i)next (scheduled )?(ranker )?run|next run of the ranker`},
		{"that no Terraform change is needed", `(?i)no (\w+ )?terraform\b[^.]*change|terraform[^.]*unchanged|no change to (\w+ )?terraform`},
		{"that no IAM change is needed", `(?i)no (\w+ )?(terraform or )?IAM\b[^.]*change|IAM[^.]*unchanged|no change to (\w+ )?(terraform or )?IAM`},
	} {
		if !regexp.MustCompile(c.re).MatchString(step) {
			t.Errorf("upgrade step 38 does not say %s", c.what)
		}
	}
}
