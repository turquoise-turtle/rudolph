package deployments

// Rule expiries in the audit trail (owner approved, 2026-12-08). The daily fleet job reads each Mac's machine rules
// (`MachineRules#<id>`, one Query a Mac, paged to the end of the partition because a page cut short would lose
// expiries for good, and the partitions are small because only admins write them) and records one `rule.expire`
// entry, actor `system:fleet-job`, target `machine:<machine id>`, per machine rule that expired at most 7 days before
// the run. Entries are dated at the expiry, so they are up to a day late to appear but sit where the expiry happened.
// Not recorded: a row TTL deleted, or overwritten by a new rule for the same target, before a run sees it. The fleet
// role gains Query on `MachineRules#*` and PutItem on `Audit#*` in the store table (fleet_test.go), so an existing
// deployment needs the IAM change: upgrade step 39, `make deploy`, which applies the Terraform and updates the code.

import (
	"regexp"
	"strings"
	"testing"
)

// paragraphsWith returns the paragraphs of body (blocks between blank lines) that match re.
func paragraphsWith(body string, re *regexp.Regexp) string {
	var out []string
	for _, p := range regexp.MustCompile(`\n\s*\n`).Split(body, -1) {
		if re.MatchString(p) {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n\n")
}

func requireMentions(t *testing.T, where, text string, checks []struct{ what, re string }) {
	t.Helper()
	for _, c := range checks {
		if !regexp.MustCompile(c.re).MatchString(text) {
			t.Errorf("%s does not say %s", where, c.what)
		}
	}
}

func TestDocs_RuleExpireInTheCLIAuditTable(t *testing.T) {
	doc := readDoc(t, "docs/cli.md")
	_, body, ok := docSection(doc, regexp.MustCompile(`^The audit trail\s*$`))
	if !ok {
		t.Fatal("docs/cli.md has no \"## The audit trail\" section")
	}
	if !lineWith(body, `^\|`, "`rule\\.expire`", "`machine:<machine id>`", `fleet job`) {
		t.Error("docs/cli.md's audit table has no row for `rule.expire` on `machine:<machine id>`, recorded by the fleet job")
	}
	if !lineWith(body, "`system:fleet-job`", `fleet job`) {
		t.Error("docs/cli.md's audit trail section does not explain the actor `system:fleet-job` (the daily fleet job)")
	}
	requireMentions(t, "docs/cli.md's audit trail section", paragraphsWith(body, regexp.MustCompile("`rule\\.expire`|`system:fleet-job`")), []struct{ what, re string }{
		{"that an expiry entry is dated at the expiry, not at the run", `(?i)dated at (the|its) (rule's )?expiry|at the time (the rule|it) expired|when the rule expired`},
		{"that it is recorded up to a day late", `(?i)up to a day`},
	})
}

func TestDocs_RuleExpireInTheArchitecture(t *testing.T) {
	doc := readDoc(t, "docs/architecture.md")
	para := paragraphsWith(doc, regexp.MustCompile("`?Audit#<YYYY-MM-DD>`?"))
	if para == "" {
		t.Fatal("docs/architecture.md has no paragraph on the audit trail's Audit#<YYYY-MM-DD> partitions")
	}
	for _, want := range []string{"`system:fleet-job`", "`rule.expire`"} {
		if !strings.Contains(para, want) {
			t.Errorf("docs/architecture.md's audit trail paragraph does not mention %s", want)
		}
	}
	if strings.Contains(para, "The Lambdas neither write nor read them") {
		t.Error("docs/architecture.md still says the Lambdas neither write nor read audit entries; the fleet job writes rule.expire entries")
	}
	requireMentions(t, "docs/architecture.md's audit trail paragraph", para, []struct{ what, re string }{
		{"that the fleet job's entries have a sort key derived from the rule, so a rerun does not write a second one", `(?i)(derived|made|built|computed) from[^.]*(machine|rule)|deterministic`},
	})
}

func TestDocs_RuleExpiryRecordedInRulesDoc(t *testing.T) {
	doc := readDoc(t, "docs/rules.md")
	para := paragraphsWith(doc, regexp.MustCompile("`rule\\.expire`"))
	if para == "" {
		t.Fatal("docs/rules.md does not mention `rule.expire` (where machine rule expiry is described)")
	}
	requireMentions(t, "docs/rules.md, on rule.expire", para, []struct{ what, re string }{
		{"that the daily fleet job records expiries", `(?i)fleet job`},
		{"that an expiry is recorded up to a day late", `(?i)up to a day`},
		{"that the entry is dated at the expiry", `(?i)dated at (the|its) (rule's )?expiry|at the time (the rule|it) expired|when the rule expired`},
		{"the 7-day look-back", `(?i)\b7 days\b|\bseven days\b`},
		{"that a row deleted by TTL before a run sees it is not recorded", `(?i)TTL[^.]*(before|not recorded|is not|never)|(deleted|deletes)[^.]*before[^.]*run`},
		{"that a rule overwritten by a new rule for the same target before a run is not recorded", `(?i)(overwritten|replaced)[^.]*(new|another) rule`},
		{"that permanent rules and rules marked for removal are not recorded", `(?i)permanent`},
	})
	if regexp.MustCompile("(?i)(global|group) rules?[^.]*`rule\\.expire`").MatchString(para) && !regexp.MustCompile(`(?i)never expire`).MatchString(para) {
		t.Error("docs/rules.md suggests global or group rules get rule.expire entries; they never expire")
	}
}

func TestDocs_FleetHealthReadsMachineRulesAndRecordsExpiries(t *testing.T) {
	doc := readDoc(t, "docs/fleet-health.md")
	_, how, ok := docSection(doc, regexp.MustCompile(`^How a run works\s*$`))
	if !ok {
		t.Fatal("docs/fleet-health.md has no \"## How a run works\" section")
	}
	if !lineWith(how, "`MachineRules#", "`rule\\.expire`") {
		t.Error("docs/fleet-health.md's \"How a run works\" does not say the job reads each Mac's `MachineRules#` partition and records `rule.expire` entries")
	}
	if !lineWith(how, "`MachineRules#", `every page|to (its|the) end|whole partition|all (of )?(its )?pages|in full|reads? (it|them) whole`) {
		t.Error("docs/fleet-health.md does not say the machine rules partition is read to its end (paged), and why")
	}
	if !lineWith(how, `audit`, `(return|returns|fails?)[^.]*error|error[^.]*(alarm|Errors)`) {
		t.Error("docs/fleet-health.md does not say a failed audit write still lets the snapshot be written but fails the run")
	}

	// "### Permissions" is a subsection of "## How a run works".
	perms := how
	if !lineWith(perms, `^\| store table \|`, "`Query`", "`MachineRules#\\*`") {
		t.Error("docs/fleet-health.md's Permissions table does not list `MachineRules#*` for the store table's Query")
	}
	if !lineWith(perms, `^\| store table \|`, "`PutItem`", "`Audit#\\*`") {
		t.Error("docs/fleet-health.md's Permissions table has no store table `PutItem` row on `Audit#*`")
	}
	if lineWith(perms, `^\| store table \|`, "`(UpdateItem|DeleteItem|GetItem|Query)`", "`Audit#") {
		t.Error("docs/fleet-health.md's Permissions table gives the job more than PutItem on the audit trail")
	}

	_, cost, ok := docSection(doc, regexp.MustCompile(`^Cost\s*$`))
	if !ok {
		t.Fatal("docs/fleet-health.md has no \"## Cost\" section")
	}
	if !regexp.MustCompile(`(?i)machine rules`).MatchString(cost) {
		t.Error("docs/fleet-health.md's Cost section does not count the Query of each Mac's machine rules")
	}
}

func TestDocs_RuleExpiryUpgradeStep39(t *testing.T) {
	doc := readDoc(t, "docs/deploy.md")
	heading := regexp.MustCompile(`\n### 39\. [^\n]*\n`).FindStringIndex(doc)
	if heading == nil {
		t.Fatal("docs/deploy.md has no upgrade step \"### 39. ...\"")
	}
	step := doc[heading[0]+1:]
	if end := regexp.MustCompile(`\n#{1,3} `).FindStringIndex(step[1:]); end != nil {
		step = step[:end[0]+1]
	}
	for _, want := range []string{"`rule.expire`", "`system:fleet-job`", "`MachineRules#*`", "`Audit#*`", "make deploy"} {
		if !strings.Contains(step, want) {
			t.Errorf("upgrade step 39 does not mention %s", want)
		}
	}
	requireMentions(t, "upgrade step 39", step, []struct{ what, re string }{
		{"that it changes the fleet job's IAM role", `(?i)IAM[^.]*fleet|fleet[^.]*\brole\b`},
		{"that no other role changes", `(?i)no other role|other roles? (is|are) unchanged`},
		{"what terraform plan shows", `(?i)terraform plan`},
		{"that the first run records expiries of up to 7 days before it", `(?i)first run[^.]*7 days|7 days[^.]*first run`},
		{"how to roll back", `(?i)roll(ing)? back`},
		{"the cost", `(?i)\bcost`},
	})
}
