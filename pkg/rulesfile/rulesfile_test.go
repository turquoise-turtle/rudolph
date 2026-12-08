package rulesfile_test

// pkg/rulesfile is the format of `rudolph rules export` and `rules import` (owner approved): CSV and JSON with the
// columns or keys identifier, type, policy, custom_msg, custom_url, event_detail_button_label, notification_app_name,
// cel_expr and description, plus collect_allowed_events on export (for information; import does not set it). It moved
// here from internal/cli/rules and internal/csv so that rudolph-web can offer the same download. The goldens in
// testdata/rulesfile were written by the CLI's export before the move (internal/cli/rules/export_golden_integration_test.go);
// the writers here must reproduce them byte for byte, and the readers must read them.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/airbnb/rudolph/pkg/rulesfile"
	"github.com/airbnb/rudolph/pkg/types"
)

func goldenFile(t *testing.T, name string) []byte {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "rulesfile", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// goldenRules are the rules testdata/rulesfile holds, in the order the export wrote them (the GlobalRules partition's
// sort key order).
func goldenRules() []rulesfile.Rule {
	return []rulesfile.Rule{
		{RuleType: types.RuleTypeBinary, Policy: types.RulePolicyBlocklist, Identifier: strings.Repeat("0", 63) + "1",
			CustomMessage: `Not allowed: ask "IT", please`, CustomURL: "https://help.example.com/block?sha=%file_sha%&a=1,2",
			EventDetailButtonLabel: "Details", Description: "Blocked tool, see ticket 42"},
		{RuleType: types.RuleTypeBinary, Policy: types.RulePolicyAllowlist, Identifier: strings.Repeat("0", 63) + "2",
			Description: "Build tool <internal> & co", CollectAllowedEvents: true},
		{RuleType: types.RuleTypeBinary, Policy: types.RulePolicyAllowlistCompiler, Identifier: strings.Repeat("0", 63) + "3",
			Description: " leading space"},
		{RuleType: types.RuleTypeCDHash, Policy: types.RulePolicySilentTTYBlocklist, Identifier: "ffeeddccbbaa99887766554433221100ffeeddcc"},
		{RuleType: types.RuleTypeCertificate, Policy: types.RulePolicySilentBlocklist, Identifier: strings.Repeat("0", 63) + "f",
			Description: "Line one\nline two"},
		{RuleType: types.RuleTypeSigningID, Policy: types.RulePolicyCEL, Identifier: "EQHXZ8M8AV:com.example.tool",
			CELExpr:     "target.signing_time >= timestamp('2025-01-01T00:00:00Z') &&\n  args.exists(a, a == \"--safe,mode\")",
			Description: "Signed after 2025"},
		{RuleType: types.RuleTypeSigningID, Policy: types.RulePolicySilentGUIBlocklist, Identifier: "platform:com.apple.Terminal",
			Description: "Café terminal"},
		{RuleType: types.RuleTypeTeamID, Policy: types.RulePolicyAllowlist, Identifier: "ABCDE12345",
			NotificationAppName: "Example App, \"stable\"", Description: "Example Corp"},
	}
}

func withoutCollect(rules []rulesfile.Rule) []rulesfile.Rule {
	out := make([]rulesfile.Rule, len(rules))
	for i, r := range rules {
		r.CollectAllowedEvents = false
		out[i] = r
	}
	return out
}

func TestColumns(t *testing.T) {
	want := []string{"identifier", "type", "policy", "custom_msg", "custom_url", "event_detail_button_label",
		"notification_app_name", "cel_expr", "description", "collect_allowed_events"}
	if !reflect.DeepEqual(rulesfile.Columns, want) {
		t.Errorf("Columns = %q, want %q", rulesfile.Columns, want)
	}
}

func TestWriteCSV_IsTheCLIExport(t *testing.T) {
	var buf bytes.Buffer
	if err := rulesfile.WriteCSV(&buf, goldenRules()); err != nil {
		t.Fatal(err)
	}
	if want := goldenFile(t, "global-rules.csv"); !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("WriteCSV differs from the CLI's export\n got:\n%s\nwant:\n%s", buf.Bytes(), want)
	}
}

func TestWriteJSON_IsTheCLIExport(t *testing.T) {
	var buf bytes.Buffer
	if err := rulesfile.WriteJSON(&buf, goldenRules()); err != nil {
		t.Fatal(err)
	}
	if want := goldenFile(t, "global-rules.json"); !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("WriteJSON differs from the CLI's export\n got:\n%s\nwant:\n%s", buf.Bytes(), want)
	}
}

// No rules: the header alone, and `null` (what the CLI has always written for an empty table; import reads it as no
// rules).
func TestWrite_NoRules(t *testing.T) {
	var c, j bytes.Buffer
	if err := rulesfile.WriteCSV(&c, nil); err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(rulesfile.Columns, ",") + "\n"; c.String() != want {
		t.Errorf("WriteCSV(nil) = %q, want %q", c.String(), want)
	}
	if err := rulesfile.WriteJSON(&j, nil); err != nil {
		t.Fatal(err)
	}
	if j.String() != "null" {
		t.Errorf("WriteJSON(nil) = %q, want null", j.String())
	}
	got, err := rulesfile.ReadJSON(strings.NewReader("null"))
	if err != nil || len(got) != 0 {
		t.Errorf("ReadJSON(null) = %v, %v; want no rules", got, err)
	}
}

// A rule whose type or policy has no name cannot be written: the CLI's export failed on it, and so must the writers,
// rather than write a file import refuses.
func TestWrite_UnknownTypeOrPolicyIsAnError(t *testing.T) {
	for name, r := range map[string]rulesfile.Rule{
		"type":   {RuleType: types.RuleType(99), Policy: types.RulePolicyAllowlist, Identifier: "x"},
		"policy": {RuleType: types.RuleTypeTeamID, Policy: types.Policy(99), Identifier: "ABCDE12345"},
	} {
		if err := rulesfile.WriteCSV(&bytes.Buffer{}, []rulesfile.Rule{r}); err == nil {
			t.Errorf("WriteCSV with an unknown %s: no error", name)
		}
		if err := rulesfile.WriteJSON(&bytes.Buffer{}, []rulesfile.Rule{r}); err == nil {
			t.Errorf("WriteJSON with an unknown %s: no error", name)
		}
	}
}

// ReadCSV reads every rule of the golden; collect_allowed_events is not read, as import never set it.
func TestReadCSV_ReadsTheGolden(t *testing.T) {
	got, recordErrs, err := rulesfile.ReadCSV(bytes.NewReader(goldenFile(t, "global-rules.csv")))
	if err != nil || len(recordErrs) != 0 {
		t.Fatalf("ReadCSV: %v %v", err, recordErrs)
	}
	if want := withoutCollect(goldenRules()); !reflect.DeepEqual(got, want) {
		t.Errorf("ReadCSV:\n got %+v\nwant %+v", got, want)
	}
}

func TestReadJSON_ReadsTheGolden(t *testing.T) {
	got, err := rulesfile.ReadJSON(bytes.NewReader(goldenFile(t, "global-rules.json")))
	if err != nil {
		t.Fatal(err)
	}
	if want := withoutCollect(goldenRules()); !reflect.DeepEqual(withoutCollect(got), want) {
		t.Errorf("ReadJSON:\n got %+v\nwant %+v", got, want)
	}
}

// What import has always accepted: columns in any order, optional columns left out (empty), and a record that is not a
// rule reported on its own while the others are still read.
func TestReadCSV_AsImportAlwaysRead(t *testing.T) {
	in := "policy,identifier,type\n" +
		"BLOCKLIST," + strings.Repeat("0", 63) + "1,BINARY\n" +
		"BLOCKLIST,x,NOT_A_TYPE\n" +
		"NOT_A_POLICY,ABCDE12345,TEAMID\n" +
		"ALLOWLIST,ABCDE12345,TEAMID\n"
	got, recordErrs, err := rulesfile.ReadCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []rulesfile.Rule{
		{RuleType: types.RuleTypeBinary, Policy: types.RulePolicyBlocklist, Identifier: strings.Repeat("0", 63) + "1"},
		{RuleType: types.RuleTypeTeamID, Policy: types.RulePolicyAllowlist, Identifier: "ABCDE12345"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rules:\n got %+v\nwant %+v", got, want)
	}
	if len(recordErrs) != 2 {
		t.Fatalf("record errors %v, want 2 (records 2 and 3)", recordErrs)
	}
	for i, wantText := range []string{"record 2", "record 3"} {
		if !strings.Contains(recordErrs[i].Error(), wantText) {
			t.Errorf("record error %d = %q, want it to name %s", i, recordErrs[i], wantText)
		}
	}
}

// A file without a required column is an error, not a file of rules each failing alone.
func TestReadCSV_MissingRequiredColumn(t *testing.T) {
	for _, header := range []string{"type,policy", "identifier,policy", "identifier,type"} {
		_, recordErrs, err := rulesfile.ReadCSV(strings.NewReader(header + "\na,b\n"))
		if err == nil && len(recordErrs) == 0 {
			t.Errorf("header %q: no error", header)
		}
	}
}

// Malformed CSV is an error returned to the caller. internal/csv panicked on it in a goroutine, which took the whole CLI
// down; a library rudolph-web imports must not.
func TestReadCSV_MalformedIsAnErrorNotAPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("ReadCSV panicked: %v", r)
		}
	}()
	in := "identifier,type,policy\n\"unterminated,BINARY,BLOCKLIST\n"
	_, recordErrs, err := rulesfile.ReadCSV(strings.NewReader(in))
	if err == nil && len(recordErrs) == 0 {
		t.Error("malformed CSV: no error")
	}
	if _, _, err := rulesfile.ReadCSV(strings.NewReader("")); err == nil {
		t.Error("an empty file (no header): no error")
	}
}

func TestReadJSON_Malformed(t *testing.T) {
	if _, err := rulesfile.ReadJSON(strings.NewReader(`[{"type":"BINARY",`)); err == nil {
		t.Error("malformed JSON: no error")
	}
	if _, err := rulesfile.ReadJSON(strings.NewReader(`[{"type":"NOT_A_TYPE","policy":"BLOCKLIST","identifier":"x"}]`)); err == nil {
		t.Error("unknown type: no error")
	}
}

// The writers stop at the first write error.
func TestWrite_PropagatesWriterErrors(t *testing.T) {
	if err := rulesfile.WriteCSV(failingWriter{}, goldenRules()); err == nil {
		t.Error("WriteCSV to a failing writer: no error")
	}
	if err := rulesfile.WriteJSON(failingWriter{}, goldenRules()); err == nil {
		t.Error("WriteJSON to a failing writer: no error")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// docs/rules.md names the package, for other programs that read or write the files.
func TestDocsNameThePackage(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "docs", "rules.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "pkg/rulesfile") {
		t.Error("docs/rules.md does not name pkg/rulesfile as the package with the export and import format")
	}
}
