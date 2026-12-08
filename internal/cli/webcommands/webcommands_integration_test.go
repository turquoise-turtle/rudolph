//go:build integration

// Package webcommands holds the contract test for the commands rudolph-web shows for copying (plan section F1).
package webcommands

// Every line of testdata/webcontract/cli-examples.txt is a command rudolph-web renders, on its pages and on its "Useful
// CLI commands" page (/admin/cli). Each must parse with the real command tree, succeed without a prompt, and write
// nothing to the table:
//
//   - a command that only reads (`audit`, `lookup`, `rules` listing and `rules export`, `config get`, `repair` without
//     --delete, `group members <group>`, `machine show`) runs as it is;
//   - a command that writes runs with --dry-run added (unless the line has it already);
//   - `info` and a rule from a file (`rule ... -f <path>`) run santactl on the Mac, which a test machine need not have,
//     so they are parsed only: the command is found and its flags, arguments and required flags check out;
//   - `rules import -f <file>` is given testdata/rulesfile/global-rules.csv (or .json) under the name it reads.
//
// Every command runs in a fresh working directory, so `rules export -f <file>` writes there.

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/airbnb/rudolph/internal/cli/audit"
	"github.com/airbnb/rudolph/internal/cli/config"
	"github.com/airbnb/rudolph/internal/cli/group"
	"github.com/airbnb/rudolph/internal/cli/info"
	"github.com/airbnb/rudolph/internal/cli/lookup"
	climachine "github.com/airbnb/rudolph/internal/cli/machine"
	"github.com/airbnb/rudolph/internal/cli/repair"
	"github.com/airbnb/rudolph/internal/cli/rule"
	"github.com/airbnb/rudolph/internal/cli/rules"
	"github.com/airbnb/rudolph/internal/testutil/clitest"
	"github.com/airbnb/rudolph/internal/testutil/ddblocal"
	"github.com/airbnb/rudolph/pkg/clock"
	"github.com/airbnb/rudolph/pkg/model/globalrules"
	"github.com/airbnb/rudolph/pkg/model/groups"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	modelrules "github.com/airbnb/rudolph/pkg/model/rules"
	"github.com/airbnb/rudolph/pkg/types"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsdynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	awstypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func TestMain(m *testing.M) { os.Exit(ddblocal.Main(m)) }

const machine = "AAAAAAAA-1111-4111-8111-AAAAAAAAAAAA"

func examplesFile() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "testdata", "webcontract", "cli-examples.txt")
}

// shellWords splits a command line the way a POSIX shell does for the forms rudolph-web emits: words separated by
// spaces, single-quoted words taken literally.
func shellWords(t *testing.T, line string) []string {
	t.Helper()
	var words []string
	var cur strings.Builder
	inQuote, inWord := false, false
	for _, r := range line {
		switch {
		case inQuote && r == '\'':
			inQuote = false
		case inQuote:
			cur.WriteRune(r)
		case r == '\'':
			inQuote, inWord = true, true
		case r == ' ':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if inQuote {
		t.Fatalf("unterminated quote in %q", line)
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

func itemCount(t *testing.T) int {
	t.Helper()
	n := 0
	var start map[string]awstypes.AttributeValue
	for {
		out, err := ddblocal.Raw(t).Scan(context.Background(), &awsdynamodb.ScanInput{TableName: aws.String(ddblocal.TableName), ExclusiveStartKey: start, ConsistentRead: aws.Bool(true)})
		if err != nil {
			t.Fatal(err)
		}
		n += int(out.Count)
		if len(out.LastEvaluatedKey) == 0 {
			return n
		}
		start = out.LastEvaluatedKey
	}
}

// seed writes the rows the example commands refer to.
func seed(t *testing.T) {
	t.Helper()
	ddblocal.Reset(t)
	tp := clock.ConcreteTimeProvider{}
	client := ddblocal.Client(t)
	for _, r := range []struct {
		id string
		rt types.RuleType
		p  types.Policy
	}{
		{strings.Repeat("0", 63) + "1", types.RuleTypeBinary, types.RulePolicyBlocklist},
		{"EQHXZ8M8AV", types.RuleTypeTeamID, types.RulePolicyAllowlist},
	} {
		if err := globalrules.AddNewGlobalRule(tp, client, r.id, r.rt, r.p, "web commands"); err != nil {
			t.Fatal(err)
		}
	}
	if err := machinerules.AddNewMachineRule(client, machine, strings.Repeat("0", 63)+"b", types.RuleTypeBinary, types.RulePolicyAllowlist, "web commands", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	gw, ok := client.(groups.RegistryWriter)
	if !ok {
		t.Fatal("the DynamoDB client cannot write groups")
	}
	if err := groups.CreateGroup(tp, gw, "eng", "Engineering", true); err != nil {
		t.Fatal(err)
	}
	// The group rules whose collection the examples switch on and off.
	if err := groups.CreateGroup(tp, gw, groups.Ungrouped, "Macs in no group", false); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"eng", groups.Ungrouped} {
		if err := groups.PutRule(gw, g, modelrules.SantaRule{RuleType: types.RuleTypeTeamID, Policy: types.RulePolicyAllowlist, Identifier: "ABCDE12345"}, "web commands"); err != nil {
			t.Fatal(err)
		}
	}
}

// mode is how the test runs one example.
type mode string

const (
	modeRead  mode = "read as it is"
	modeWrite mode = "write with --dry-run"
	modeParse mode = "parsed only (needs santactl)"
)

func hasWord(words []string, ws ...string) bool {
	for _, w := range words {
		for _, x := range ws {
			if w == x {
				return true
			}
		}
	}
	return false
}

// modeOf decides how to run a command, from its words after `rudolph`.
func modeOf(words []string) mode {
	sub := ""
	if len(words) > 1 {
		sub = words[1]
	}
	switch words[0] {
	case "info":
		return modeParse
	case "rule":
		if hasWord(words, "-f", "--filepath") {
			return modeParse
		}
		if sub == "get" {
			return modeRead
		}
	case "audit", "lookup":
		return modeRead
	case "repair":
		if !hasWord(words, "--delete") {
			return modeRead
		}
	case "rules":
		if sub == "" || strings.HasPrefix(sub, "-") || sub == "export" {
			return modeRead
		}
	case "config":
		if sub == "get" {
			return modeRead
		}
	case "group":
		if sub == "list" || sub == "get" || sub == "show" || (sub == "members" && !hasWord(words, "--rebuild")) {
			return modeRead
		}
	case "machine":
		if sub == "show" {
			return modeRead
		}
	}
	return modeWrite
}

func commandTree() map[string]*cobra.Command {
	return map[string]*cobra.Command{
		"rule": rule.RuleCmd, "rules": rules.RulesCmd, "config": config.ConfigCmd, "group": group.GroupCmd,
		"machine": climachine.MachineCmd, "repair": repair.RepairCmd, "audit": audit.AuditCmd, "lookup": lookup.LookupCmd,
		"info": info.InfoCmd,
	}
}

// resetFlags marks every flag of the tree as not given, so a parse sees only its own flags.
func resetFlags(cmd *cobra.Command) {
	reset := func(f *pflag.Flag) {
		if _, ok := f.Value.(pflag.SliceValue); !ok {
			_ = f.Value.Set(f.DefValue)
		}
		f.Changed = false
	}
	cmd.Flags().VisitAll(reset)
	cmd.PersistentFlags().VisitAll(reset)
	for _, sub := range cmd.Commands() {
		resetFlags(sub)
	}
}

// parseOnly finds the command args name and checks its flags, arguments, required flags and flag groups as cobra
// would before running it, without running it.
func parseOnly(t *testing.T, root *cobra.Command, args []string) {
	t.Helper()
	resetFlags(root)
	cmd, rest, err := root.Find(args)
	if err != nil {
		t.Fatalf("no such command: %v", err)
	}
	if cmd.RunE == nil && cmd.Run == nil {
		t.Fatalf("%q is not a runnable command", cmd.CommandPath())
	}
	if err := cmd.ParseFlags(rest); err != nil {
		t.Fatalf("flags of %q: %v", cmd.CommandPath(), err)
	}
	if err := cmd.ValidateArgs(cmd.Flags().Args()); err != nil {
		t.Fatalf("arguments of %q: %v", cmd.CommandPath(), err)
	}
	if err := cmd.ValidateRequiredFlags(); err != nil {
		t.Fatalf("%q: %v", cmd.CommandPath(), err)
	}
	if err := cmd.ValidateFlagGroups(); err != nil {
		t.Fatalf("%q: %v", cmd.CommandPath(), err)
	}
}

// fileArg returns the value of -f or --filepath, or "".
func fileArg(words []string) string {
	for i, w := range words {
		if (w == "-f" || w == "--filepath") && i+1 < len(words) {
			return words[i+1]
		}
		if v, ok := strings.CutPrefix(w, "--filepath="); ok {
			return v
		}
	}
	return ""
}

func rulesFileFixture(t *testing.T, name string) []byte {
	t.Helper()
	golden := "global-rules.csv"
	if strings.EqualFold(filepath.Ext(name), ".json") {
		golden = "global-rules.json"
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(examplesFile()), "..", "rulesfile", golden))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func readExamples(t *testing.T) []string {
	t.Helper()
	f, err := os.Open(examplesFile())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

func TestWebCommands_EveryExampleRunsAsADryRun(t *testing.T) {
	commands := commandTree()
	env := clitest.Env{Table: ddblocal.TableName, Region: ddblocal.Region}

	lines := readExamples(t)
	exercised := map[string]mode{}
	for _, line := range lines {
		t.Run(line, func(t *testing.T) {
			words := shellWords(t, line)
			if len(words) < 3 || words[0] != "ENV=prod" || words[1] != "rudolph" {
				t.Fatalf("not of the form `ENV=<env> rudolph <command> …`: %q", line)
			}
			cmd, ok := commands[words[2]]
			if !ok {
				t.Fatalf("unknown command %q", words[2])
			}
			args := words[3:]
			m := modeOf(words[2:])
			t.Chdir(t.TempDir())
			if m == modeParse {
				parseOnly(t, cmd, args)
				exercised[line] = m
				return
			}

			seed(t)
			file := fileArg(args)
			if words[2] == "rules" && len(args) > 0 && args[0] == "import" {
				if file == "" {
					t.Fatal("rules import without -f")
				}
				if err := os.WriteFile(file, rulesFileFixture(t, file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if m == modeWrite && !hasWord(args, "--dry-run") {
				args = append(args, "--dry-run")
			}
			before := itemCount(t)
			out, err := clitest.Run(t, env, cmd, "", args...)
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", m, err, out)
			}
			if after := itemCount(t); after != before {
				t.Errorf("the command changed the table: %d items before, %d after\n%s", before, after, out)
			}
			if words[2] == "rules" && len(args) > 0 && args[0] == "export" {
				b, err := os.ReadFile(file)
				if err != nil {
					t.Fatalf("rules export wrote no %s: %v", file, err)
				}
				if !strings.HasPrefix(string(b), "identifier,type,policy,") && !strings.HasPrefix(string(b), "[") {
					t.Errorf("rules export wrote something else than a rules file:\n%s", b)
				}
			}
			exercised[line] = m
		})
	}

	// Every line ran (none was skipped or left before it was checked), and every way of running one is used.
	if len(exercised) != len(lines) {
		for _, line := range lines {
			if _, ok := exercised[line]; !ok {
				t.Errorf("example not exercised: %s", line)
			}
		}
	}
	used := map[mode]bool{}
	for _, m := range exercised {
		used[m] = true
	}
	for _, m := range []mode{modeRead, modeWrite, modeParse} {
		if !used[m] {
			t.Errorf("no example is %s", m)
		}
	}
	if len(lines) < 10 {
		t.Errorf("only %d example commands", len(lines))
	}
}

// The commands of rudolph-web's /admin/cli page are in the contract (owner approved): building and checking the CLI,
// a rule from a file, bulk rules, retiring a Mac, the steps after an upgrade, and maintenance.
func TestWebCommands_TheCLIPageCommandsAreInTheContract(t *testing.T) {
	lines := readExamples(t)
	for _, want := range []string{
		"ENV=prod rudolph info",
		"ENV=prod rudolph rule allow -t signingid -f '/Applications/Example.app' --global --yes",
		"ENV=prod rudolph rules export -f global-rules.csv",
		"ENV=prod rudolph rules import -f global-rules.csv --dry-run",
		"ENV=prod rudolph rules import -f global-rules.csv --yes",
		"ENV=prod rudolph machine forget --machine '" + machine + "' --dry-run",
		"ENV=prod rudolph machine forget --machine '" + machine + "' --yes",
		"ENV=prod rudolph rules backfill-policy-index",
		"ENV=prod rudolph group members --rebuild --yes",
		"ENV=prod rudolph repair",
		"ENV=prod rudolph audit --since 400d",
	} {
		found := false
		for _, l := range lines {
			found = found || l == want
		}
		if !found {
			t.Errorf("cli-examples.txt lacks %s", want)
		}
	}
	// The page leaves out the USB settings (deprecated in Santa 2026.8) and `config set` (the configuration forms
	// cover it), so the contract has no line for them either.
	for _, l := range lines {
		if strings.Contains(l, "--block-usb-mount") || strings.Contains(l, "--remount-usb-mode") || strings.Contains(l, "rudolph config set") {
			t.Errorf("cli-examples.txt has a command the page leaves out: %s", l)
		}
	}
	commands := commandTree()
	for _, name := range []string{"machine", "repair", "audit", "lookup", "info", "rule", "rules", "config", "group"} {
		if commands[name] == nil {
			t.Errorf("the contract test does not wire %q", name)
		}
	}
}

// Each kind of command is run the way the contract says.
func TestWebCommands_Modes(t *testing.T) {
	for line, want := range map[string]mode{
		"info": modeParse,
		"rule allow -t signingid -f '/x' --global --yes":       modeParse,
		"rule deny -t binary -i x --global --yes":              modeWrite,
		"rules --machine x":                                    modeRead,
		"rules export -f a.csv":                                modeRead,
		"rules import -f a.csv --yes":                          modeWrite,
		"rules backfill-policy-index":                          modeWrite,
		"config get --machine x":                               modeRead,
		"config update --machine x --end-temporary-mode --yes": modeWrite,
		"group members --rebuild --yes":                        modeWrite,
		"group members eng":                                    modeRead,
		"machine forget --machine x --yes":                     modeWrite,
		"repair":                                               modeRead,
		"repair --delete --yes":                                modeWrite,
		"audit --since 400d":                                   modeRead,
		"lookup serial-number C02X":                            modeRead,
	} {
		if got := modeOf(strings.Fields(strings.ReplaceAll(line, "'", ""))); got != want {
			t.Errorf("%s: %s, want %s", line, got, want)
		}
	}
}

// A dry run of a write says what it would do, so the owner can check a pasted command first.
func TestWebCommands_DryRunSaysWhatItWouldWrite(t *testing.T) {
	seed(t)
	env := clitest.Env{Table: ddblocal.TableName, Region: ddblocal.Region}
	id := strings.Repeat("0", 63) + "e"
	out, err := clitest.Run(t, env, rule.RuleCmd, "", "deny", "-t", "binary", "-i", id, "--global", "--dry-run")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, id) || !strings.Contains(strings.ToLower(out), "dry run") {
		t.Errorf("dry run output does not name the rule and say it is a dry run:\n%s", out)
	}
}
