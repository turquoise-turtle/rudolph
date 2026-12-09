package deployments

// A rule expiry the stream function failed to record, after every retry, is lost for good: TTL has already deleted
// the row, so the fleet job cannot record it either. Every failed record therefore pages (owner decision, 2026-12-09):
// the handler logs expirystream.NotRecordedPhrase (internal/expirystream) on one line per failed record, and santa_api
// has, like its other log-based alarms (request_too_large, event_sink_failures):
//
//   - aws_cloudwatch_log_metric_filter.rule_expiry_not_recorded on aws_cloudwatch_log_group.expiry_stream, pattern the
//     phrase as one quoted term, metric in local.alarm_metric_namespace, value 1, default 0;
//   - aws_cloudwatch_metric_alarm.rule_expiry_not_recorded, `${var.prefix}_rudolph_rule_expiry_not_recorded`: Sum over
//     300 s, at least 1 in 1 period, missing data not breaching, notifying local.alarm_actions on alarm and recovery as
//     lambda_errors does, and created whether or not a topic is set, as lambda_errors is.
//
// The docs name the alarm and say what to do: check with `rudolph audit` whether a later retry recorded the expiry,
// and otherwise note it by hand from the logged details, since no command adds an audit entry.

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

func TestExpiryStream_FailedRecordsAreAlarmed(t *testing.T) {
	module := santaAPIModule(t)
	phrase := notRecordedPhrase(t)

	filter := oneBlock(t, module, "resource", "aws_cloudwatch_log_metric_filter", "rule_expiry_not_recorded")
	for _, attr := range []string{"count", "for_each"} {
		if _, ok := filter.Body.Attributes[attr]; ok {
			t.Errorf("the rule_expiry_not_recorded filter has %s; it always exists, as the function does", attr)
		}
	}
	if got := attrSource(t, module, filter, "log_group_name"); got != "aws_cloudwatch_log_group.expiry_stream.name" {
		t.Errorf("filter log_group_name = %s, want aws_cloudwatch_log_group.expiry_stream.name", got)
	}
	if got, _ := literal(filter.Body.Attributes["pattern"]); got != `"`+phrase+`"` {
		t.Errorf("filter pattern %q, want the handler's phrase as one quoted term, %q", got, `"`+phrase+`"`)
	}
	mt := nested(filter, "metric_transformation")
	if len(mt) != 1 {
		t.Fatal("the filter has no metric_transformation")
	}
	metric, ok := literal(mt[0].Body.Attributes["name"])
	if !ok || metric == "" {
		t.Fatal("the filter's metric name is not a literal")
	}
	if strings.Contains(metric, "Fleet") {
		t.Errorf("metric %s: the fleet job's one-alarm rule (fleet_test.go) refuses other metrics named Fleet", metric)
	}
	for attr, want := range map[string]string{"namespace": "local.alarm_metric_namespace", "value": `"1"`, "default_value": `"0"`} {
		if got := attrSource(t, module, mt[0], attr); got != want {
			t.Errorf("filter metric_transformation %s = %s, want %s", attr, got, want)
		}
	}

	alarm := oneBlock(t, module, "resource", "aws_cloudwatch_metric_alarm", "rule_expiry_not_recorded")
	if _, ok := alarm.Body.Attributes["count"]; ok {
		t.Error("the rule_expiry_not_recorded alarm has a count; like lambda_errors it exists with or without a topic")
	}
	if got := inlineLocals(t, module, attrSource(t, module, alarm, "alarm_name")); !strings.Contains(got, "var.prefix") || !strings.Contains(got, "_rudolph_rule_expiry_not_recorded") {
		t.Errorf("alarm_name %s, want ${var.prefix}_rudolph_rule_expiry_not_recorded", got)
	}
	for attr, want := range map[string]string{
		"namespace":           "local.alarm_metric_namespace",
		"metric_name":         strconv.Quote(metric),
		"statistic":           `"Sum"`,
		"period":              "300",
		"evaluation_periods":  "1",
		"threshold":           "1",
		"comparison_operator": `"GreaterThanOrEqualToThreshold"`,
		"treat_missing_data":  `"notBreaching"`,
	} {
		if got := attrSource(t, module, alarm, attr); got != want {
			t.Errorf("alarm %s = %s, want %s", attr, got, want)
		}
	}
	errorsAlarm := oneBlock(t, module, "resource", "aws_cloudwatch_metric_alarm", "lambda_errors")
	for _, attr := range []string{"alarm_actions", "ok_actions"} {
		got, want := attrSource(t, module, alarm, attr), attrSource(t, module, errorsAlarm, attr)
		if got == "" || got != want {
			t.Errorf("alarm %s = %q, want %q, as lambda_errors", attr, got, want)
		}
	}
	if !strings.Contains(attrSource(t, module, alarm, "depends_on"), "aws_cloudwatch_log_metric_filter.rule_expiry_not_recorded") {
		t.Error("the alarm does not depend on its metric filter")
	}
	desc := attrSource(t, module, alarm, "alarm_description")
	if !regexp.MustCompile(`(?i)audit`).MatchString(desc) || !regexp.MustCompile(`(?i)expir`).MatchString(desc) {
		t.Errorf("alarm_description %s does not say a rule expiry is missing from the audit trail", desc)
	}
	if strings.Contains(blockText(t, module, alarm), "Fleet") {
		t.Error("the alarm's text says Fleet: the fleet job's one-alarm rule (fleet_test.go) refuses other alarms that do")
	}
}

// alarmFixChecks: how the operator recovers an expiry the stream lost.
var alarmFixChecks = []struct{ what, re string }{
	{"the alarm's name", `rule_expiry_not_recorded`},
	{"the logged phrase to search for", ``}, // filled in with the phrase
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

func TestStreamDocs_AlarmListed(t *testing.T) {
	if !lineWith(readDoc(t, "docs/deploy.md"), "^\\| `rule_expiry_not_recorded` \\|") {
		t.Error("docs/deploy.md's alarm table has no row for `rule_expiry_not_recorded`")
	}
	if !strings.Contains(readDoc(t, "docs/costs.md"), "rule_expiry_not_recorded") {
		t.Error("docs/costs.md does not count the rule_expiry_not_recorded alarm and its metric")
	}
}
