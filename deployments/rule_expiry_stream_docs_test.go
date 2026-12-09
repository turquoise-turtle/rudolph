package deployments

// Rule expiries recorded from the store table's stream (owner approved, 2026-12-09): the docs that describe rule.expire
// say the expiry stream function records it within moments of DynamoDB's TTL deleting the row, with the daily fleet
// job as the backup for a stream outage (a stream keeps records for 24 hours), and upgrade step 40 tells the operator
// what the deploy changes: a stream on the store table (an in-place update, no table replacement) and one Lambda.

import (
	"regexp"
	"strings"
	"testing"
)

const (
	streamRecords = `(?i)\bstream\b`
	// Within moments of TTL's delete, not at the job's next run.
	streamPromptly = `(?i)(within|in) (moments|seconds|a minute|minutes)|moments after|as soon as|shortly after|(when|once) (DynamoDB('s)? )?(TTL )?deletes`
	jobIsBackup    = `(?i)fleet job[^.]*(backup|back-up|fallback|catches|stream (is )?(down|outage|fails))|(backup|back-up|fallback)[^.]*fleet job`
)

// subsection returns the "### " section whose heading matches re, up to the next heading of level 2 or 3.
func subsection(doc string, re *regexp.Regexp) (string, bool) {
	loc := regexp.MustCompile(`(?m)^### ` + re.String() + `[^\n]*\n`).FindStringIndex(doc)
	if loc == nil {
		return "", false
	}
	body := doc[loc[1]:]
	if end := regexp.MustCompile(`(?m)^#{2,3} `).FindStringIndex(body); end != nil {
		body = body[:end[0]]
	}
	return body, true
}

func TestStreamDocs_CLIAuditTrail(t *testing.T) {
	doc := readDoc(t, "docs/cli.md")
	_, body, ok := docSection(doc, regexp.MustCompile(`^The audit trail\s*$`))
	if !ok {
		t.Fatal("docs/cli.md has no \"## The audit trail\" section")
	}
	if !lineWith(body, `^\|`, "`rule\\.expire`", "`machine:<machine id>`", `stream`) {
		t.Error("docs/cli.md's audit table row for `rule.expire` does not say the expiry stream function records it")
	}
	para := paragraphsWith(body, regexp.MustCompile("`rule\\.expire`|`system:fleet-job`"))
	requireMentions(t, "docs/cli.md's audit trail section, on rule.expire", para, []struct{ what, re string }{
		{"that the stream function records the expiry", streamRecords},
		{"that it does so within moments of DynamoDB deleting the row", streamPromptly},
		{"that the fleet job is the backup", jobIsBackup},
		{"that the entry is still dated at the expiry", `(?i)dated at (the|its) (rule's )?expiry|at the time (the rule|it) expired|when the rule expired`},
	})
	if regexp.MustCompile(`(?i)appears up to a day after the expiry`).MatchString(para) {
		t.Error("docs/cli.md still says a rule.expire entry appears up to a day after the expiry")
	}
}

func TestStreamDocs_Rules(t *testing.T) {
	doc := readDoc(t, "docs/rules.md")
	para := paragraphsWith(doc, regexp.MustCompile("`rule\\.expire`"))
	if para == "" {
		t.Fatal("docs/rules.md does not mention `rule.expire`")
	}
	requireMentions(t, "docs/rules.md, on rule.expire", para, []struct{ what, re string }{
		{"that the stream function records the expiry", streamRecords},
		{"that it does so within moments of DynamoDB deleting the row", streamPromptly},
		{"that the fleet job is the backup", jobIsBackup},
	})
	if regexp.MustCompile(`(?i)neither is a row that TTL deletes before a run`).MatchString(para) {
		t.Error("docs/rules.md still says a row TTL deletes before a run is not recorded; the stream function records it")
	}
}

func TestStreamDocs_Architecture(t *testing.T) {
	doc := readDoc(t, "docs/architecture.md")
	para := paragraphsWith(doc, regexp.MustCompile("`?Audit#<YYYY-MM-DD>`?"))
	if para == "" {
		t.Fatal("docs/architecture.md has no paragraph on the audit trail's Audit#<YYYY-MM-DD> partitions")
	}
	requireMentions(t, "docs/architecture.md's audit trail paragraph", para, []struct{ what, re string }{
		{"that the expiry stream function writes rule.expire entries too", `(?i)stream[^.]*rule\.expire|rule\.expire[^.]*stream`},
		{"that both writers put the same entry under the same key", `(?i)same (entry|item|key|request)`},
	})
	if !strings.Contains(doc, "OLD_IMAGE") {
		t.Error("docs/architecture.md does not say the store table has a stream of old images (OLD_IMAGE)")
	}
	if !strings.Contains(doc, "internal/ruleexpiry") {
		t.Error("docs/architecture.md does not name internal/ruleexpiry, the code both writers share")
	}
}

func TestStreamDocs_FleetHealth(t *testing.T) {
	doc := readDoc(t, "docs/fleet-health.md")
	body, ok := subsection(doc, regexp.MustCompile(`Rule expiries in the audit trail`))
	if !ok {
		t.Fatal("docs/fleet-health.md has no \"### Rule expiries in the audit trail\" section")
	}
	requireMentions(t, "docs/fleet-health.md, Rule expiries in the audit trail", body, []struct{ what, re string }{
		{"that the stream function records expiries first", streamRecords},
		{"that the job is the backup", `(?i)backup|back-up|fallback`},
		{"that a stream keeps records for 24 hours", `(?i)24 hours`},
	})
	if regexp.MustCompile(`(?i)deletes the row some days later, so nothing else records`).MatchString(body) {
		t.Error("docs/fleet-health.md still says nothing but the job records expiries")
	}
}

func TestStreamDocs_Costs(t *testing.T) {
	doc := readDoc(t, "docs/costs.md")
	if !lineWith(doc, `stream`, `expir`) {
		t.Error("docs/costs.md does not count the rule expiry stream function (stream reads and its invocations)")
	}
}

func TestStreamDocs_SmokeTestInventory(t *testing.T) {
	doc := readDoc(t, "docs/smoke-test.md")
	if !lineWith(doc, `^\|`, "aws_lambda_event_source_mapping", `expiry`) {
		t.Error("docs/smoke-test.md's resource table does not list the expiry stream function and its aws_lambda_event_source_mapping")
	}
}

func TestStreamDocs_UpgradeStep40(t *testing.T) {
	doc := readDoc(t, "docs/deploy.md")
	heading := regexp.MustCompile(`\n### 40\. [^\n]*\n`).FindStringIndex(doc)
	if heading == nil {
		t.Fatal("docs/deploy.md has no upgrade step \"### 40. ...\"")
	}
	step := doc[heading[0]+1:]
	if end := regexp.MustCompile(`\n#{1,3} `).FindStringIndex(step[1:]); end != nil {
		step = step[:end[0]+1]
	}
	for _, want := range []string{"`rule.expire`", "OLD_IMAGE", "_rudolph_expiry_stream", "aws_lambda_event_source_mapping", "make deploy", "RUDOLPH_FLEET_MODE"} {
		if !strings.Contains(step, want) {
			t.Errorf("upgrade step 40 does not mention %s", want)
		}
	}
	requireMentions(t, "upgrade step 40", step, []struct{ what, re string }{
		{"that the store table gains a stream", `(?i)stream[^.]*store table|store table[^.]*stream`},
		{"that enabling the stream is an in-place update", `(?i)in[- ]place`},
		{"that the table is not replaced", `(?i)not (be )?replaced|no (table )?replacement|without replacing|never replaced|does not replace`},
		{"that one Lambda is added", `(?i)(one|a) (new )?(Lambda|function)`},
		{"that the function reuses the fleet job's zip", `(?i)fleet[^.]*zip|zip[^.]*fleet`},
		{"that the new role may use the store key", `(?i)(store|KMS) key`},
		{"that the fleet job stays as the backup", jobIsBackup},
		{"that a stream keeps records for 24 hours", `(?i)24 hours`},
		{"what terraform plan shows", `(?i)terraform plan`},
		{"how to roll back", `(?i)roll(ing)? back`},
		{"the cost", `(?i)\bcost`},
	})
}
