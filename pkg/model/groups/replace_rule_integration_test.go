//go:build integration

package groups_test

// Replacing an existing group rule in one transaction (owner approved 2026-12-09), for rudolph-web's rule edits:
//
//	type ReplaceResult struct {
//		// CollectionEnded is true when the rule was collecting its allowed executions and the new policy cannot
//		// (groups.IsAllow is false): the flag and the index entry were removed in the same transaction.
//		CollectionEnded bool
//	}
//
//	var ErrRuleGone = errors.New(...) // the rule does not exist (any more): nothing was written
//
//	func ReplaceRule(client RegistryWriter, group, sortKey string, rule rules.SantaRule, description string) (ReplaceResult, error)
//
// ReplaceRule writes the rule at sortKey of a registered group again with rule's fields and description, in ONE
// TransactWriteItems call holding the row, the group's RulesVersion bump (as PutRule: the next version from the
// registry-wide counter, retried when another writer issued a version meanwhile) and, when the rule is collecting,
// what the collection index needs:
//   - The put is conditional on the row existing. A missing rule, or one removed between any read and the write,
//     returns ErrRuleGone and writes nothing: no row, no version bump, no index entry. (A group that is not
//     registered may answer ErrGroupNotFound instead.)
//   - A collecting rule whose new policy still allows (ALLOWLIST, ALLOWLIST_COMPILER) keeps CollectAllowedEvents and
//     its entry in the index's Group#<group> set. One whose new policy cannot collect (a block, CEL) ends collection:
//     the flag is cleared, the entry removed, and the result's CollectionEnded is true.
//   - The rule is validated as PutRule validates it (ValidateRule), and its type and identifier must give sortKey:
//     the identity of a rule cannot change. Either refusal writes nothing.
//
// PutRule keeps its behaviour (create or replace, collection off); ReplaceRule never creates a rule.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airbnb/rudolph/internal/testutil/ddblocal"
	"github.com/airbnb/rudolph/pkg/clock"
	"github.com/airbnb/rudolph/pkg/model/groups"
	"github.com/airbnb/rudolph/pkg/model/rules"
	"github.com/airbnb/rudolph/pkg/types"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsdynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	awstypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const replaceCEL = "args.exists(a, a == '--force') ? BLOCKLIST : ALLOWLIST"

func teamRule(policy types.Policy, message string) rules.SantaRule {
	return rules.SantaRule{RuleType: types.RuleTypeTeamID, Policy: policy, Identifier: otherTeam, CustomMessage: message}
}

func rulesVersion(t *testing.T, w groups.RegistryWriter, group string) int {
	t.Helper()
	registry, err := groups.GetRegistry(w, true)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := registry.Groups[group]
	if !ok {
		t.Fatalf("%s is not registered", group)
	}
	return entry.RulesVersion
}

// collectingRule sets up eng's team ID rule with policy, flagged for collection when the policy allows.
func collectingRule(t *testing.T, policy types.Policy) groups.RegistryWriter {
	t.Helper()
	ddblocal.Reset(t)
	w := setupGroupRule(t, "eng", policy)
	if groups.IsAllow(policy) {
		if err := groups.SetCollectAllowedEvents(w, "eng", teamKey, true); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// replaceOnce replaces eng's team ID rule and fails unless it took exactly one TransactWriteItems call, no other
// write and one RulesVersion bump.
func replaceOnce(t *testing.T, w groups.RegistryWriter, rule rules.SantaRule, description string) groups.ReplaceResult {
	t.Helper()
	before := rulesVersion(t, w, "eng")
	ddblocal.ResetCounts()
	result, err := groups.ReplaceRule(w, "eng", teamKey, rule, description)
	if err != nil {
		t.Fatalf("replacing eng's rule with %+v: %v", rule, err)
	}
	c := ddblocal.Counts()
	if c["TransactWriteItems"] != 1 || c["PutItem"] != 0 || c["UpdateItem"] != 0 || c["DeleteItem"] != 0 || c["BatchWriteItem"] != 0 {
		t.Errorf("the replace made %v; want exactly one TransactWriteItems call and no other write", c)
	}
	after := rulesVersion(t, w, "eng")
	if after <= before {
		t.Errorf("eng's RulesVersion is %d after the replace, was %d: member Macs would not download the change", after, before)
	}
	return result
}

func storedRule(t *testing.T, w groups.RegistryWriter, group string) *groups.RuleRow {
	t.Helper()
	row, err := groups.GetRule(w, group, teamKey)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestReplaceRule_ChangesFieldsAndDescriptionInOneTransaction(t *testing.T) {
	w := collectingRule(t, types.RulePolicyBlocklist)
	before := rulesVersion(t, w, "eng")

	updated := rules.SantaRule{RuleType: types.RuleTypeTeamID, Policy: types.RulePolicySilentBlocklist, Identifier: otherTeam,
		CustomMessage: "Not here", CustomURL: "https://help.example.com/blocked", EventDetailButtonLabel: "Ask IT", NotificationAppName: "Lab Tool"}
	result := replaceOnce(t, w, updated, "blocked for the lab")
	if result.CollectionEnded {
		t.Error("CollectionEnded is true for a rule that was not collecting")
	}
	if got := rulesVersion(t, w, "eng"); got != before+1 {
		t.Errorf("eng's RulesVersion is %d after one replace, want %d (one bump)", got, before+1)
	}
	row := storedRule(t, w, "eng")
	if row == nil {
		t.Fatal("the replaced rule is gone")
	}
	if row.Policy != types.RulePolicySilentBlocklist || row.CustomMessage != "Not here" || row.CustomURL != "https://help.example.com/blocked" ||
		row.EventDetailButtonLabel != "Ask IT" || row.NotificationAppName != "Lab Tool" || row.Description != "blocked for the lab" {
		t.Errorf("the replaced rule is %+v; want the new policy, messages and description", row)
	}
	if row.SortKey != teamKey || row.Group != "eng" || row.RuleType != types.RuleTypeTeamID || row.Identifier != otherTeam {
		t.Errorf("the replaced rule's identity moved: %+v", row)
	}
	if row.CollectAllowedEvents || len(indexSet(t, "eng")) != 0 {
		t.Errorf("a rule that was not collecting is collecting after the replace (flag %v, index %v)", row.CollectAllowedEvents, indexSet(t, "eng"))
	}
	rows, err := groups.GetRules(w, "eng")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Errorf("eng has %d rules after a replace, want 1: %+v", len(rows), rows)
	}

	// A message cleared: the replace writes the row whole, so an empty field is stored empty.
	replaceOnce(t, w, teamRule(types.RulePolicySilentBlocklist, ""), "")
	if row := storedRule(t, w, "eng"); row == nil || row.CustomMessage != "" || row.CustomURL != "" || row.Description != "" {
		t.Errorf("after a replace with empty fields the rule is %+v; want them empty", row)
	}
}

func TestReplaceRule_StampsRulesChangedAt(t *testing.T) {
	w := collectingRule(t, types.RulePolicyBlocklist)
	stampedDuring(t, "eng", "ReplaceRule", func() error {
		_, err := groups.ReplaceRule(w, "eng", teamKey, teamRule(types.RulePolicyBlocklist, "later"), "test")
		return err
	})
}

func TestReplaceRule_KeepsCollectionWhileTheRuleAllows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		from   types.Policy
		to     rules.SantaRule
		reason string
	}{
		{"ALLOWLIST to ALLOWLIST_COMPILER", types.RulePolicyAllowlist, teamRule(types.RulePolicyAllowlistCompiler, ""), "compilers"},
		{"ALLOWLIST_COMPILER to ALLOWLIST", types.RulePolicyAllowlistCompiler, teamRule(types.RulePolicyAllowlist, ""), "plain"},
		{"a message only", types.RulePolicyAllowlist, teamRule(types.RulePolicyAllowlist, "Approved"), "test"},
		{"a description only", types.RulePolicyAllowlist, teamRule(types.RulePolicyAllowlist, ""), "approved tools"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := collectingRule(t, tc.from)
			result := replaceOnce(t, w, tc.to, tc.reason)
			if result.CollectionEnded {
				t.Error("CollectionEnded is true for a rule that still allows")
			}
			row := storedRule(t, w, "eng")
			if row == nil || row.Policy != tc.to.Policy || row.CustomMessage != tc.to.CustomMessage || row.Description != tc.reason {
				t.Errorf("the replaced rule is %+v; want %+v with description %q", row, tc.to, tc.reason)
			}
			if !flagOf(t, "eng", teamKey) {
				t.Error("the replace dropped CollectAllowedEvents from a rule that still allows")
			}
			if got := indexSet(t, "eng"); !slices.Equal(got, []string{teamKey}) {
				t.Errorf("index Group#eng = %v after the replace, want [%s]", got, teamKey)
			}
		})
	}
}

func TestReplaceRule_EndsCollectionWhenThePolicyCannotCollect(t *testing.T) {
	for _, tc := range []struct {
		name string
		to   rules.SantaRule
	}{
		{"BLOCKLIST", teamRule(types.RulePolicyBlocklist, "Not any more")},
		{"SILENT_BLOCKLIST", teamRule(types.RulePolicySilentBlocklist, "")},
		{"CEL", rules.SantaRule{RuleType: types.RuleTypeTeamID, Policy: types.RulePolicyCEL, Identifier: otherTeam, CELExpr: replaceCEL}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := collectingRule(t, types.RulePolicyAllowlist)
			// Another collecting rule of the group stays in the set.
			other := "SigningID#" + otherTeam + ":com.example.tool"
			if err := groups.PutRule(w, "eng", rules.SantaRule{RuleType: types.RuleTypeSigningID, Policy: types.RulePolicyAllowlist, Identifier: otherTeam + ":com.example.tool"}, "test"); err != nil {
				t.Fatal(err)
			}
			if err := groups.SetCollectAllowedEvents(w, "eng", other, true); err != nil {
				t.Fatal(err)
			}

			result := replaceOnce(t, w, tc.to, "moved")
			if !result.CollectionEnded {
				t.Error("CollectionEnded is false: the caller cannot record that collection ended")
			}
			row := storedRule(t, w, "eng")
			if row == nil || row.Policy != tc.to.Policy || row.CELExpr != tc.to.CELExpr {
				t.Errorf("the replaced rule is %+v; want %+v", row, tc.to)
			}
			if flagOf(t, "eng", teamKey) {
				t.Errorf("a %s rule is still flagged CollectAllowedEvents", tc.name)
			}
			if got := indexSet(t, "eng"); !slices.Equal(got, []string{other}) {
				t.Errorf("index Group#eng = %v after the replace, want only the other collecting rule [%s]", got, other)
			}
		})
	}

	// A rule that was not collecting ends nothing.
	w := collectingRule(t, types.RulePolicyAllowlist)
	if err := groups.SetCollectAllowedEvents(w, "eng", teamKey, false); err != nil {
		t.Fatal(err)
	}
	if result := replaceOnce(t, w, teamRule(types.RulePolicyBlocklist, ""), "test"); result.CollectionEnded {
		t.Error("CollectionEnded is true for a rule that was not collecting")
	}
}

// nothingWritten fails unless eng has no rule at teamKey, its RulesVersion is version, and the index has no entry for
// teamKey.
func nothingWritten(t *testing.T, w groups.RegistryWriter, what string, version int) {
	t.Helper()
	if got := rawItem(t, "GroupRules#eng", teamKey); len(got) != 0 {
		t.Errorf("%s created a rule row: %v", what, got)
	}
	if got := rulesVersion(t, w, "eng"); got != version {
		t.Errorf("%s moved eng's RulesVersion from %d to %d", what, version, got)
	}
	if slices.Contains(indexSet(t, "eng"), teamKey) {
		t.Errorf("%s added %s to the index: %v", what, teamKey, indexSet(t, "eng"))
	}
}

func TestReplaceRule_MissingRuleIsGone(t *testing.T) {
	ddblocal.Reset(t)
	w := writer(t)
	if err := groups.CreateGroup(clock.ConcreteTimeProvider{}, w, "eng", "test", true); err != nil {
		t.Fatal(err)
	}
	version := rulesVersion(t, w, "eng")

	// Never there.
	_, err := groups.ReplaceRule(w, "eng", teamKey, teamRule(types.RulePolicyAllowlist, ""), "test")
	if !errors.Is(err, groups.ErrRuleGone) {
		t.Errorf("replacing a rule the group never had: %v, want ErrRuleGone", err)
	}
	nothingWritten(t, w, "replacing a rule the group never had", version)

	// Removed since: a collecting rule taken away is not brought back, nor put back in the index.
	setupGroupRule(t, "eng", types.RulePolicyAllowlist)
	if err := groups.SetCollectAllowedEvents(w, "eng", teamKey, true); err != nil {
		t.Fatal(err)
	}
	if err := groups.RemoveRule(w, "eng", teamKey); err != nil {
		t.Fatal(err)
	}
	version = rulesVersion(t, w, "eng")
	_, err = groups.ReplaceRule(w, "eng", teamKey, teamRule(types.RulePolicyAllowlist, "back"), "test")
	if !errors.Is(err, groups.ErrRuleGone) {
		t.Errorf("replacing a removed rule: %v, want ErrRuleGone", err)
	}
	nothingWritten(t, w, "replacing a removed rule", version)

	// A group that is not registered.
	_, err = groups.ReplaceRule(w, "nope", teamKey, teamRule(types.RulePolicyAllowlist, ""), "test")
	if !errors.Is(err, groups.ErrRuleGone) && !errors.Is(err, groups.ErrGroupNotFound) {
		t.Errorf("replacing a rule of a group that is not registered: %v, want ErrRuleGone or ErrGroupNotFound", err)
	}
	if got := rawItem(t, "GroupRules#nope", teamKey); len(got) != 0 {
		t.Errorf("replacing a rule of a group that is not registered created a row: %v", got)
	}
}

// The rule is removed after ReplaceRule has read whatever it reads and before its transaction runs: the put's own
// condition must refuse it, as no read can.
func TestReplaceRule_RuleRemovedJustBeforeTheWriteIsNotRecreated(t *testing.T) {
	w := collectingRule(t, types.RulePolicyAllowlist)
	version := rulesVersion(t, w, "eng")
	pause := ddblocal.PauseFirst(t, func(c *ddblocal.Call) bool {
		return c.Op == "TransactWriteItems" && strings.Contains(c.InputJSON(), "GroupRules#eng")
	})
	done := make(chan error, 1)
	go func() {
		_, err := groups.ReplaceRule(w, "eng", teamKey, teamRule(types.RulePolicyAllowlistCompiler, "meanwhile"), "test")
		done <- err
	}()
	select {
	case <-pause.Reached:
	case err := <-done:
		t.Fatalf("ReplaceRule returned %v before writing anything", err)
	case <-time.After(30 * time.Second):
		t.Fatal("ReplaceRule made no transaction")
	}
	// Taken away directly, as another writer's delete would be; the registry and the index are left as they were, so
	// only the row's own condition can notice.
	if _, err := ddblocal.Raw(t).DeleteItem(context.Background(), &awsdynamodb.DeleteItemInput{
		TableName: aws.String(ddblocal.TableName),
		Key: map[string]awstypes.AttributeValue{
			"PK": &awstypes.AttributeValueMemberS{Value: "GroupRules#eng"}, "SK": &awstypes.AttributeValueMemberS{Value: teamKey},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pause.Release()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("ReplaceRule did not return")
	}
	if !errors.Is(err, groups.ErrRuleGone) {
		t.Errorf("replacing a rule removed just before the write: %v, want ErrRuleGone", err)
	}
	if got := rawItem(t, "GroupRules#eng", teamKey); len(got) != 0 {
		t.Errorf("the replace recreated the removed rule: %v", got)
	}
	if got := rulesVersion(t, w, "eng"); got != version {
		t.Errorf("a refused replace moved eng's RulesVersion from %d to %d", version, got)
	}
}

func TestReplaceRule_Refusals(t *testing.T) {
	w := collectingRule(t, types.RulePolicyAllowlist)
	version := rulesVersion(t, w, "eng")
	original := storedRule(t, w, "eng")
	unchanged := func(what string) {
		t.Helper()
		if got := rulesVersion(t, w, "eng"); got != version {
			t.Errorf("%s moved eng's RulesVersion from %d to %d", what, version, got)
		}
		row := storedRule(t, w, "eng")
		if row == nil || row.Policy != original.Policy || row.CustomMessage != original.CustomMessage || !row.CollectAllowedEvents {
			t.Errorf("%s changed the stored rule: %+v, was %+v", what, row, original)
		}
		if got := indexSet(t, "eng"); !slices.Equal(got, []string{teamKey}) {
			t.Errorf("%s changed index Group#eng to %v", what, got)
		}
	}

	// The identity cannot change: a rule whose type and identifier give another sort key.
	otherKey := "TeamID#ZZZZZ99999"
	for _, tc := range []struct {
		name string
		rule rules.SantaRule
	}{
		{"another identifier", rules.SantaRule{RuleType: types.RuleTypeTeamID, Policy: types.RulePolicyAllowlist, Identifier: "ZZZZZ99999"}},
		{"another rule type", rules.SantaRule{RuleType: types.RuleTypeSigningID, Policy: types.RulePolicyAllowlist, Identifier: otherTeam + ":com.example.tool"}},
	} {
		_, err := groups.ReplaceRule(w, "eng", teamKey, tc.rule, "test")
		if err == nil {
			t.Errorf("replacing eng's %s rule with %s was accepted", teamKey, tc.name)
		} else if errors.Is(err, groups.ErrRuleGone) {
			t.Errorf("replacing with %s: %v; the rule exists, so the refusal should say the identity cannot change, not ErrRuleGone", tc.name, err)
		}
		unchanged("replacing with " + tc.name)
		for _, sk := range []string{otherKey, "SigningID#" + otherTeam + ":com.example.tool"} {
			if got := rawItem(t, "GroupRules#eng", sk); len(got) != 0 {
				t.Errorf("replacing with %s wrote a row at %s: %v", tc.name, sk, got)
			}
		}
	}

	// Rules PutRule refuses, ValidateRule's checks.
	for _, tc := range []struct {
		name string
		rule rules.SantaRule
	}{
		{"REMOVE", teamRule(types.RulePolicyRemove, "")},
		{"CEL without an expression", teamRule(types.RulePolicyCEL, "")},
		{"an expression without CEL", rules.SantaRule{RuleType: types.RuleTypeTeamID, Policy: types.RulePolicyAllowlist, Identifier: otherTeam, CELExpr: replaceCEL}},
		{"an oversized message", teamRule(types.RulePolicyAllowlist, strings.Repeat("m", rules.MaxCustomMessageBytes+1))},
	} {
		if err := groups.ValidateRule(tc.rule); err == nil {
			t.Fatalf("the test's %s rule passes ValidateRule", tc.name)
		}
		if _, err := groups.ReplaceRule(w, "eng", teamKey, tc.rule, "test"); err == nil {
			t.Errorf("a rule with %s was accepted", tc.name)
		}
		unchanged("a rule with " + tc.name)
	}
}

// The group rules served to ruledownload come from groups.Cache, which reads them again only when the registry gives
// a new RulesVersion: a replace must bump it for a cached server to see the new rule.
func TestReplaceRule_CacheSeesTheNewRule(t *testing.T) {
	w := collectingRule(t, types.RulePolicyAllowlist)
	cache := groups.NewCache(clock.ConcreteTimeProvider{})
	registry, err := groups.GetRegistry(w, true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := cache.Rules(w, registry, "eng")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Policy != types.RulePolicyAllowlist {
		t.Fatalf("the cache gives %+v before the replace", rows)
	}

	if _, err := groups.ReplaceRule(w, "eng", teamKey, teamRule(types.RulePolicyBlocklist, "Blocked now"), "test"); err != nil {
		t.Fatal(err)
	}
	registry, err = groups.GetRegistry(w, true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = cache.Rules(w, registry, "eng")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Policy != types.RulePolicyBlocklist || rows[0].CustomMessage != "Blocked now" {
		t.Errorf("the cache gives %+v after the replace; want the BLOCKLIST rule with its new message", rows)
	}
}

// Another writer issues a rules version between ReplaceRule's read of the registry and its transaction: the replace
// is retried with a fresh version, as PutRule's is, so no two changes share a version and the replace still lands.
func TestReplaceRule_RetriesWhenAnotherWriterTookTheVersion(t *testing.T) {
	w := collectingRule(t, types.RulePolicyAllowlist)
	setupGroupRule(t, "lab", types.RulePolicyBlocklist)
	pause := ddblocal.PauseFirst(t, func(c *ddblocal.Call) bool {
		return c.Op == "TransactWriteItems" && strings.Contains(c.InputJSON(), "GroupRules#eng")
	})
	done := make(chan error, 1)
	go func() {
		_, err := groups.ReplaceRule(w, "eng", teamKey, teamRule(types.RulePolicyAllowlistCompiler, "raced"), "test")
		done <- err
	}()
	select {
	case <-pause.Reached:
	case err := <-done:
		t.Fatalf("ReplaceRule returned %v before writing anything", err)
	case <-time.After(30 * time.Second):
		t.Fatal("ReplaceRule made no transaction")
	}
	if err := groups.PutRule(w, "lab", teamRule(types.RulePolicyBlocklist, "lab moved first"), "test"); err != nil {
		t.Fatal(err)
	}
	labVersion := rulesVersion(t, w, "lab")
	pause.Release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a replace raced by another group's change: %v, want it retried and written", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ReplaceRule did not return")
	}
	if row := storedRule(t, w, "eng"); row == nil || row.Policy != types.RulePolicyAllowlistCompiler || row.CustomMessage != "raced" || !row.CollectAllowedEvents {
		t.Errorf("after the retried replace eng's rule is %+v; want ALLOWLIST_COMPILER, raced, collecting", row)
	}
	if eng := rulesVersion(t, w, "eng"); eng == labVersion || eng <= labVersion {
		t.Errorf("eng's RulesVersion %d after the retried replace, lab's %d: a version was reused or went back", eng, labVersion)
	}
}
