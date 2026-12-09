package deployments

// A rule expiry the stream function failed to record, after every retry, is lost for good: TTL has already deleted
// the row, so the fleet job cannot record it either. Every failed record therefore pages. Owner decision on cost
// (2026-12-09): through the existing lambda_errors alarm, not one of its own (a log metric filter's custom metric and
// one more alarm were US$0.40 a month). The handler returns an error when a record failed, so Lambda counts the
// invocation in Errors, and expiry_stream is among lambda_errors' functions (expiry_stream_test.go). It also logs
// expirystream.NotRecordedPhrase (internal/expirystream) on one line per failed record, with the machine ID, the
// rule's sort key and the error, for the operator to search for.
//
// There is no aws_cloudwatch_log_metric_filter or aws_cloudwatch_metric_alarm rule_expiry_not_recorded. The docs say
// a failed expiry write shows as lambda_errors for the expiry stream function, that the error makes Lambda retry the
// whole batch, and what to do: search the function's log group for the phrase, check with `rudolph audit` whether a
// later retry recorded the expiry, and otherwise note it by hand from the logged details, since no command adds an
// audit entry.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// notRecordedPhrase reads expirystream.NotRecordedPhrase from the package's source, so this package does not depend
// on the handler compiling.
func notRecordedPhrase(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "internal", "expirystream", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range parsed.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, spec := range g.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if name.Name != "NotRecordedPhrase" || i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						v, err := strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatal(err)
						}
						return v
					}
					t.Fatal("expirystream.NotRecordedPhrase is not a string literal")
				}
			}
		}
	}
	t.Fatal("internal/expirystream has no constant NotRecordedPhrase")
	return ""
}

func TestExpiryStream_FailedRecordsAlarmThroughLambdaErrors(t *testing.T) {
	module := santaAPIModule(t)
	notRecordedPhrase(t)
	for _, typ := range []string{"aws_cloudwatch_log_metric_filter", "aws_cloudwatch_metric_alarm"} {
		if n := len(blocks(module, "resource", typ, "rule_expiry_not_recorded")); n != 0 {
			t.Errorf("santa_api has %s.rule_expiry_not_recorded; failed records page through lambda_errors (no custom metric or alarm of their own)", typ)
		}
	}
	all := allText(t, santaAPI)
	for _, gone := range []string{"rule_expiry_not_recorded", "RuleExpiryNotRecorded", notRecordedPhrase(t)} {
		if strings.Contains(all, gone) {
			t.Errorf("santa_api still mentions %q outside comments; the dedicated filter and alarm are dropped", gone)
		}
	}
	for _, f := range blocks(module, "resource", "aws_cloudwatch_log_metric_filter") {
		if strings.Contains(blockText(t, module, f), "aws_cloudwatch_log_group.expiry_stream") && f.Labels[1] != "lambda_timeouts" {
			t.Errorf("metric filter %s reads the expiry stream function's log group; only lambda_timeouts should", f.Labels[1])
		}
	}
	errorsAlarm := oneBlock(t, module, "resource", "aws_cloudwatch_metric_alarm", "lambda_errors")
	if fe := nested(errorsAlarm, "dynamic"); len(fe) == 0 || !strings.Contains(attrSource(t, module, fe[0], "for_each"), "local.error_alarm_function_names") {
		t.Error("lambda_errors no longer sums local.error_alarm_function_names, which carries the expiry stream function")
	}
}

// alarmFixChecks: how the operator recovers an expiry the stream lost.
var alarmFixChecks = []struct{ what, re string }{
	{"that a failed expiry write shows as the lambda_errors alarm", "`?lambda_errors`?"},
	{"that the function's error makes Lambda retry the whole batch", `(?i)(whole|entire) batch`},
	{"the logged phrase to search for", ``}, // filled in with the phrase
	{"to search the function's log group for it", `(?i)log group|Logs Insights`},
	{"to check with `rudolph audit` whether a later retry recorded it", "`rudolph audit`"},
	{"that no command adds an audit entry, so the expiry is noted by hand from the logged details", `(?i)(note|record|keep)[^.]*(by hand|manually|yourself|outside)|(by hand|manually)[^.]*(note|record)`},
	{"that the logged line carries the machine ID, rule and error", `(?i)machine ID[^.]*(rule|sort key)|(rule|sort key)[^.]*machine ID`},
}

func requireAlarmFix(t *testing.T, where, text, phrase string) {
	t.Helper()
	for _, c := range alarmFixChecks {
		re := c.re
		if re == "" {
			re = regexp.QuoteMeta(phrase)
		}
		if !regexp.MustCompile(re).MatchString(text) {
			t.Errorf("%s does not say %s", where, c.what)
		}
	}
	if strings.Contains(text, "rule_expiry_not_recorded") {
		t.Errorf("%s still names the dropped rule_expiry_not_recorded alarm", where)
	}
	if regexp.MustCompile("(?i)`rudolph audit (add|record|write)").MatchString(text) {
		t.Errorf("%s names a `rudolph audit` subcommand that adds entries; the command only lists them", where)
	}
}

func TestStreamDocs_AlarmInUpgradeStep40(t *testing.T) {
	doc := readDoc(t, "docs/deploy.md")
	heading := regexp.MustCompile(`\n### 40\. [^\n]*\n`).FindStringIndex(doc)
	if heading == nil {
		t.Fatal("docs/deploy.md has no upgrade step \"### 40. ...\"")
	}
	step := doc[heading[0]+1:]
	if end := regexp.MustCompile(`\n#{1,3} `).FindStringIndex(step[1:]); end != nil {
		step = step[:end[0]+1]
	}
	requireAlarmFix(t, "upgrade step 40", step, notRecordedPhrase(t))
}

func TestStreamDocs_AlarmInFleetHealth(t *testing.T) {
	doc := readDoc(t, "docs/fleet-health.md")
	body, ok := subsection(doc, regexp.MustCompile(`Rule expiries in the audit trail`))
	if !ok {
		t.Fatal("docs/fleet-health.md has no \"### Rule expiries in the audit trail\" section")
	}
	requireAlarmFix(t, "docs/fleet-health.md, Rule expiries in the audit trail", body, notRecordedPhrase(t))
}

func TestStreamDocs_NoDedicatedAlarm(t *testing.T) {
	for _, doc := range []string{"docs/deploy.md", "docs/costs.md", "docs/fleet-health.md", "docs/smoke-test.md", "docs/cli.md", "docs/rules.md", "docs/architecture.md"} {
		if strings.Contains(readDoc(t, doc), "rule_expiry_not_recorded") {
			t.Errorf("%s still mentions the rule_expiry_not_recorded alarm, dropped for cost", doc)
		}
	}
}
