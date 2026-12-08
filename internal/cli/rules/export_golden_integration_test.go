//go:build integration

package rules

// The rules file format moves from this package and internal/csv to pkg/rulesfile, which rudolph-web imports to offer
// the same download (owner approved). `rules export` must write byte-identical files before and after: the goldens in
// testdata/rulesfile were written by the export as it was before the move, from the rules of goldenRules, and
// rudolph-web vendors them to check that its download is the same file. `rules import` must still read them.
//
// To regenerate after an intended change of the format (tell the rudolph-web maintainers):
//
//	RULESFILE_UPDATE=1 DYNAMODB_LOCAL_DIR=$PWD/.dynamodb-local go test -tags integration -run TestRulesFileGolden ./internal/cli/rules/

import (
	"bytes"
	"encoding/csv"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/airbnb/rudolph/internal/testutil/clitest"
	"github.com/airbnb/rudolph/internal/testutil/ddblocal"
	"github.com/airbnb/rudolph/pkg/clock"
	"github.com/airbnb/rudolph/pkg/dynamodb"
	"github.com/airbnb/rudolph/pkg/model/eventcollection"
	"github.com/airbnb/rudolph/pkg/model/globalrules"
	rudolphrules "github.com/airbnb/rudolph/pkg/model/rules"
	"github.com/airbnb/rudolph/pkg/types"
)

type goldenRule struct {
	identifier  string
	ruleType    types.RuleType
	policy      types.Policy
	description string
	options     []rudolphrules.RuleOption
	collect     bool
}

// goldenRules covers every rule type, every policy a global rule can be stored with, every optional column, and values
// a CSV writer must quote (commas, quotes, newlines, a leading space) or a JSON encoder escapes (<, > and &).
func goldenRules() []goldenRule {
	return []goldenRule{
		{strings.Repeat("0", 63) + "1", types.RuleTypeBinary, types.RulePolicyBlocklist, "Blocked tool, see ticket 42", []rudolphrules.RuleOption{
			rudolphrules.WithCustomMessage(`Not allowed: ask "IT", please`),
			rudolphrules.WithCustomURL("https://help.example.com/block?sha=%file_sha%&a=1,2"),
			rudolphrules.WithEventDetailButtonLabel("Details"),
		}, false},
		{strings.Repeat("0", 63) + "2", types.RuleTypeBinary, types.RulePolicyAllowlist, "Build tool <internal> & co", nil, true},
		{strings.Repeat("0", 63) + "3", types.RuleTypeBinary, types.RulePolicyAllowlistCompiler, " leading space", nil, false},
		{strings.Repeat("0", 63) + "f", types.RuleTypeCertificate, types.RulePolicySilentBlocklist, "Line one\nline two", nil, false},
		{"ffeeddccbbaa99887766554433221100ffeeddcc", types.RuleTypeCDHash, types.RulePolicySilentTTYBlocklist, "", nil, false},
		{"EQHXZ8M8AV:com.example.tool", types.RuleTypeSigningID, types.RulePolicyCEL, "Signed after 2025", []rudolphrules.RuleOption{
			rudolphrules.WithCELExpr("target.signing_time >= timestamp('2025-01-01T00:00:00Z') &&\n  args.exists(a, a == \"--safe,mode\")"),
		}, false},
		{"platform:com.apple.Terminal", types.RuleTypeSigningID, types.RulePolicySilentGUIBlocklist, "Café terminal", nil, false},
		{"ABCDE12345", types.RuleTypeTeamID, types.RulePolicyAllowlist, "Example Corp", []rudolphrules.RuleOption{
			rudolphrules.WithNotificationAppName("Example App, \"stable\""),
		}, false},
	}
}

func goldenDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "testdata", "rulesfile")
}

func seedGoldenRules(t *testing.T) {
	t.Helper()
	ddblocal.Reset(t)
	client := ddblocal.Client(t)
	for _, r := range goldenRules() {
		if err := globalrules.AddNewGlobalRule(clock.ConcreteTimeProvider{}, client, r.identifier, r.ruleType, r.policy, r.description, r.options...); err != nil {
			t.Fatalf("add %s: %v", r.identifier, err)
		}
		if !r.collect {
			continue
		}
		w, ok := client.(eventcollection.Writer)
		if !ok {
			t.Fatal("the DynamoDB client cannot flag a rule for collection")
		}
		key := dynamodb.PrimaryKey{PartitionKey: "GlobalRules", SortKey: rudolphrules.RuleSortKeyFromTypeIdentifier(r.identifier, r.ruleType)}
		if err := eventcollection.SetCollectAllowedEvents(w, "", key, true, time.Now()); err != nil {
			t.Fatalf("collect %s: %v", r.identifier, err)
		}
	}
}

// exportWithTheCLI runs `rudolph rules export -f <dir>/<name>` and returns the file it wrote.
func exportWithTheCLI(t *testing.T, name string, extra ...string) []byte {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	env := clitest.Env{Table: ddblocal.TableName, Region: ddblocal.Region}
	out, err := clitest.Run(t, env, RulesCmd, "", append([]string{"export", "-f", file}, extra...)...)
	if err != nil {
		t.Fatalf("rules export: %v\n%s", err, out)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRulesFileGolden_ExportIsByteIdentical(t *testing.T) {
	seedGoldenRules(t)
	for _, c := range []struct {
		name  string
		extra []string
	}{
		{"global-rules.csv", nil},
		{"global-rules.json", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := exportWithTheCLI(t, c.name, c.extra...)
			golden := filepath.Join(goldenDir(), c.name)
			if os.Getenv("RULESFILE_UPDATE") != "" {
				if err := os.MkdirAll(goldenDir(), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("rules export wrote a different %s than the golden %s\n got:\n%s\nwant:\n%s", c.name, golden, got, want)
			}
		})
	}
}

// --fileformat chooses the format whatever the file is called, as before.
func TestRulesFileGolden_FileFormatFlag(t *testing.T) {
	seedGoldenRules(t)
	for name, c := range map[string]struct {
		file, format, golden string
	}{
		"json named .txt": {"export.txt", "json", "global-rules.json"},
		"csv named .json": {"export.json", "csv", "global-rules.csv"},
	} {
		t.Run(name, func(t *testing.T) {
			got := exportWithTheCLI(t, c.file, "--fileformat", c.format)
			want, err := os.ReadFile(filepath.Join(goldenDir(), c.golden))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("--fileformat %s wrote a different file than %s:\n%s", c.format, c.golden, got)
			}
		})
	}
}

// With no global rules the CSV is the header alone and the JSON is `null`, as before the move.
func TestRulesFileGolden_EmptyExport(t *testing.T) {
	ddblocal.Reset(t)
	if got := string(exportWithTheCLI(t, "empty.csv")); got != "identifier,type,policy,custom_msg,custom_url,event_detail_button_label,notification_app_name,cel_expr,description,collect_allowed_events\n" {
		t.Errorf("empty CSV export: %q", got)
	}
	if got := string(exportWithTheCLI(t, "empty.json")); got != "null" {
		t.Errorf("empty JSON export: %q", got)
	}
}

// `rules import` reads both goldens (as rudolph-web's download would be read) into the rules they were exported from.
// collect_allowed_events is for information: import does not set it.
func TestRulesFileGolden_ImportReadsTheGoldens(t *testing.T) {
	for _, name := range []string{"global-rules.csv", "global-rules.json"} {
		t.Run(name, func(t *testing.T) {
			seedGoldenRules(t)
			client := ddblocal.Client(t)
			want := map[string]globalrules.GlobalRuleRow{}
			for _, r := range goldenRules() {
				row, err := globalrules.GetGlobalRuleByIdentifier(client, r.identifier, r.ruleType)
				if err != nil || row == nil {
					t.Fatalf("read %s: %v", r.identifier, err)
				}
				want[r.identifier] = *row
			}

			ddblocal.Reset(t)
			file := filepath.Join(t.TempDir(), name)
			golden, err := os.ReadFile(filepath.Join(goldenDir(), name))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, golden, 0o600); err != nil {
				t.Fatal(err)
			}
			env := clitest.Env{Table: ddblocal.TableName, Region: ddblocal.Region}
			if out, err := clitest.Run(t, env, RulesCmd, "", "import", "-f", file, "--yes"); err != nil {
				t.Fatalf("rules import: %v\n%s", err, out)
			}
			for _, r := range goldenRules() {
				row, err := globalrules.GetGlobalRuleByIdentifier(client, r.identifier, r.ruleType)
				if err != nil || row == nil {
					t.Fatalf("%s not imported: %v", r.identifier, err)
				}
				if !reflect.DeepEqual(row.SantaRule, want[r.identifier].SantaRule) || row.Description != want[r.identifier].Description {
					t.Errorf("%s imported as %+v %q, want %+v %q", r.identifier, row.SantaRule, row.Description, want[r.identifier].SantaRule, want[r.identifier].Description)
				}
				if row.CollectAllowedEvents {
					t.Errorf("%s: import set collect_allowed_events", r.identifier)
				}
			}

			// And exporting what was imported gives the golden back, but for the column import does not read.
			again := exportWithTheCLI(t, "again.csv")
			wantCSV, err := os.ReadFile(filepath.Join(goldenDir(), "global-rules.csv"))
			if err != nil {
				t.Fatal(err)
			}
			if a, b := withoutLastColumn(t, again), withoutLastColumn(t, wantCSV); !reflect.DeepEqual(a, b) {
				t.Errorf("export after import differs from the golden:\n got %q\nwant %q", a, b)
			}
		})
	}
}

func withoutLastColumn(t *testing.T, b []byte) [][]string {
	t.Helper()
	records, err := csv.NewReader(bytes.NewReader(b)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range records {
		records[i] = r[:len(r)-1]
	}
	return records
}
