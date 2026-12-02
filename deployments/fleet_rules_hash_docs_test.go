package deployments

// The fleet job's rules hash Outlier reason is gone (owner decision): Santa's maintainers confirmed that the rules hash
// a Mac reports is only meant for comparing that Mac with itself across its own syncs, never for comparing Macs, so
// the check listed healthy Macs and could not be fixed. The docs must stop describing the check, say why it went and
// what to compare instead (`santactl status` rule counts by type), and the upgrade notes gain a step for it. These
// checks look for key phrases only, so the wording stays the writer's.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The step after 35 ("Withdrawing automatic clean syncs").
const outlierRemovedStep = "36"

func TestDocs_FleetHealthNoLongerDescribesTheOutlierCheck(t *testing.T) {
	health := readDoc(t, "docs/fleet-health.md")
	if markdownSection(health, "Rules hash outliers") != "" {
		t.Error("docs/fleet-health.md still has the section \"### Rules hash outliers\" describing the removed check")
	}
	for _, gone := range []string{"ExpectedHash", "majority hash", "settles the rules hash"} {
		if strings.Contains(health, gone) {
			t.Errorf("docs/fleet-health.md still mentions %q, which only the removed outlier check had", gone)
		}
	}

	var rulesRow, queryRow string
	for _, line := range strings.Split(health, "\n") {
		if strings.HasPrefix(line, "| `Rules` |") {
			rulesRow = line
		}
		if strings.HasPrefix(line, "| store table | `Query` |") {
			queryRow = line
		}
	}
	if rulesRow == "" {
		t.Fatal("docs/fleet-health.md has no `Rules` row in its Health categories table")
	}
	if !strings.Contains(rulesRow, "NotApplied") {
		t.Errorf("docs/fleet-health.md's Rules row no longer describes NotApplied, which stays:\n%s", rulesRow)
	}
	if regexp.MustCompile(`(?i)most Macs|majority`).MatchString(rulesRow) {
		t.Errorf("docs/fleet-health.md's Rules row still lists Macs whose hash differs from other Macs':\n%s", rulesRow)
	}
	if queryRow == "" {
		t.Fatal("docs/fleet-health.md's Permissions table has no store table Query row")
	}
	if strings.Contains(queryRow, "RulesFeed") {
		t.Errorf("docs/fleet-health.md's Permissions row for store table Query still lists RulesFeed:\n%s", queryRow)
	}
	for _, want := range []string{"`Machine#*`", "`GlobalRules`"} {
		if !strings.Contains(queryRow, want) {
			t.Errorf("docs/fleet-health.md's Permissions row for store table Query no longer lists %s, which the job still reads:\n%s", want, queryRow)
		}
	}

	start := strings.Index(health, "\n## How a run works\n")
	if start < 0 {
		t.Fatal("docs/fleet-health.md has no \"## How a run works\" section")
	}
	run := health[start+1:]
	if end := regexp.MustCompile(`\n#{1,3} `).FindStringIndex(run[1:]); end != nil {
		run = run[:end[0]+1]
	}
	if strings.Contains(run, "RulesFeed") || strings.Contains(run, "RulesChangedAt") {
		t.Error("docs/fleet-health.md's \"How a run works\" still reads the rules feed or groups' RulesChangedAt after the walk")
	}
}

// The reader must learn why the Outlier reason went, not just that it did, and what to compare instead.
func TestDocs_FleetHealthExplainsWhyRulesHashesAreNotCompared(t *testing.T) {
	health := readDoc(t, "docs/fleet-health.md")
	if !strings.Contains(health, "Outlier") || !regexp.MustCompile(`(?i)remov|no longer|withdr`).MatchString(health) {
		t.Error("docs/fleet-health.md does not say that the Outlier reason was removed")
	}
	if !regexp.MustCompile(`(?i)\bown\b[^.\n]*\bsyncs?\b|\bsyncs?\b[^.\n]*\bown\b|itself[^.\n]*\bsyncs?\b`).MatchString(health) {
		t.Error("docs/fleet-health.md does not say that Santa's rules hash is for comparing one Mac with its own earlier syncs")
	}
	if !regexp.MustCompile(`(?i)(not|never)[^.\n]*(compar\w*|across)[^.\n]*Macs`).MatchString(health) {
		t.Error("docs/fleet-health.md does not say that the rules hash is not for comparing Macs with each other")
	}
	if !strings.Contains(health, "santactl status") {
		t.Error("docs/fleet-health.md does not point to `santactl status` for comparing Macs' rules")
	}
	if !regexp.MustCompile(`(?i)rule counts?[^.\n]*(by|per|each|of every) (rule )?type|counts? of (each|every) rule type|per-type`).MatchString(health) {
		t.Error("docs/fleet-health.md does not say to compare rule counts by type instead")
	}
}

func TestDocs_UpgradeStepForTheRemovedOutlierReason(t *testing.T) {
	doc := readDoc(t, "docs/deploy.md")
	heading := regexp.MustCompile(`\n### (` + outlierRemovedStep + `\. [^\n]+)\n`).FindStringSubmatch(doc)
	if heading == nil {
		t.Fatalf("docs/deploy.md has no upgrade step \"### %s. ...\" (after step 35) for the removed Outlier reason", outlierRemovedStep)
	}
	step := markdownSection(doc, heading[1])
	if !strings.Contains(step, "Outlier") {
		t.Errorf("upgrade step %s does not say that the Outlier reason is gone", outlierRemovedStep)
	}
	if !strings.Contains(step, "make deploy") {
		t.Errorf("upgrade step %s does not say to run make deploy (the fleet role changes)", outlierRemovedStep)
	}
	if !strings.Contains(step, "RulesFeed") || !regexp.MustCompile(`(?i)fleet[^\n]*role|aws_iam_role_policy\.fleet`).MatchString(step) {
		t.Errorf("upgrade step %s does not say that the fleet job's role loses RulesFeed", outlierRemovedStep)
	}
	if !strings.Contains(step, "santactl status") {
		t.Errorf("upgrade step %s does not say what to compare instead (`santactl status` rule counts)", outlierRemovedStep)
	}
	// Later releases add steps of their own, so 36 need only follow 35 directly.
	steps := regexp.MustCompile(`\n### (\d+)\. `).FindAllStringSubmatch(doc, -1)
	for i, s := range steps {
		if s[1] == "35" && (i+1 >= len(steps) || steps[i+1][1] != outlierRemovedStep) {
			t.Errorf("the upgrade step after 35 in docs/deploy.md is not %s (the removed Outlier reason)", outlierRemovedStep)
		}
	}
}

// Other docs must not say the fleet job lists outliers or reads RulesChangedAt, nor link to the section that is gone.
func TestDocs_NoOtherDocDescribesTheOutlierCheck(t *testing.T) {
	events := readDoc(t, "docs/events-table.md")
	for _, line := range strings.Split(events, "\n") {
		if strings.HasPrefix(line, "| `Rules` |") && (strings.Contains(line, "Outlier") || strings.Contains(line, "ExpectedHash")) {
			t.Errorf("docs/events-table.md's Rules row still lists the Outlier reason or ExpectedHash:\n%s", line)
		}
	}
	groups := readDoc(t, "docs/groups-design.md")
	if regexp.MustCompile(`RulesChangedAt[^|]*read by the fleet job`).MatchString(groups) {
		t.Error("docs/groups-design.md still says the fleet job reads RulesChangedAt")
	}

	files, err := filepath.Glob(filepath.Join("..", "docs", "*.md"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no docs found: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "#rules-hash-outliers") {
			t.Errorf("%s links to #rules-hash-outliers, a section that is gone", filepath.Base(f))
		}
	}
	sync := readDoc(t, "docs/sync.md")
	if regexp.MustCompile(`(?i)fleet[^.\n]*(outlier|majority)|(outlier|majority)[^.\n]*fleet`).MatchString(sync) {
		t.Error("docs/sync.md still says the fleet job compares rules hashes across Macs")
	}
}
