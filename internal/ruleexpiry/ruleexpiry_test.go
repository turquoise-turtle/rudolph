package ruleexpiry_test

// Rule expiries in the audit trail, recorded by the DynamoDB stream (owner approved, 2026-12-09). DynamoDB's TTL
// deleted an expired machine rule's row less than two hours after its expiry in production, so the daily fleet job,
// which records expiries from the rows it still finds, never saw it. A Lambda on the store table's stream now records
// the expiry when TTL deletes the row, and the fleet job stays as the backup for a stream outage.
//
// Both writers must put the very same item, so that whichever comes second is refused by the conditional put and the
// trail holds one entry. internal/ruleexpiry is the one place that decides what has expired and what the entry is:
//
//	ruleexpiry.Actor  = "system:fleet-job"  (kept for both writers: the web view and the docs already know it)
//	ruleexpiry.Action = "rule.expire"
//	ruleexpiry.Expired(row machinerules.MachineRuleRow, now time.Time) bool
//	ruleexpiry.PutItemInput(table, machineID string, row machinerules.MachineRuleRow) (*dynamodb.PutItemInput, error)
//
// Expired is the fleet job's old predicate without its 7-day look-back: ExpiresAfter set (> 0) and at or before now,
// not DeleteOnNextSync, and Policy not REMOVE (an admin's removal was recorded when it was made). PutItemInput is the
// entry the fleet job wrote before this change, unchanged: actor, action, target `machine:<machine id>`, rule.add style
// summary, dated at the expiry, sort key `<expiry in ns>#<12 hex>` with the hex derived from the machine ID, the rule's
// sort key and ExpiresAfter (the same derivation as before, so entries already recorded keep de-duplicating).

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/airbnb/rudolph/internal/ruleexpiry"
	rudolphdynamodb "github.com/airbnb/rudolph/pkg/dynamodb"
	"github.com/airbnb/rudolph/pkg/model/audit"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	"github.com/airbnb/rudolph/pkg/model/rules"
	rudolphtypes "github.com/airbnb/rudolph/pkg/types"
)

const (
	table     = "test_rudolph_store"
	machineID = "0A11CE00-1111-4111-8111-00000000BEEF"
	signingID = "ABCDE12345:com.example.tool"
)

var expiry = time.Date(2026, 11, 21, 4, 11, 11, 0, time.UTC)

func row(mutate ...func(*machinerules.MachineRuleRow)) machinerules.MachineRuleRow {
	r := machinerules.MachineRuleRow{
		PrimaryKey: rudolphdynamodb.PrimaryKey{
			PartitionKey: machinerules.MachineRulesPK(machineID),
			SortKey:      rules.RuleSortKeyFromTypeIdentifier(signingID, rudolphtypes.RuleTypeSigningID),
		},
		SantaRule:    rules.SantaRule{RuleType: rudolphtypes.RuleTypeSigningID, Policy: rudolphtypes.RulePolicyAllowlist, Identifier: signingID},
		Description:  "temporary allow",
		ExpiresAfter: expiry.Unix(),
	}
	for _, m := range mutate {
		m(&r)
	}
	return r
}

func s(item map[string]types.AttributeValue, name string) string {
	if v, ok := item[name].(*types.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}

func TestConstants(t *testing.T) {
	if ruleexpiry.Actor != "system:fleet-job" {
		t.Errorf("Actor %q, want system:fleet-job: the stream writes the entry the fleet job always wrote", ruleexpiry.Actor)
	}
	if ruleexpiry.Action != "rule.expire" {
		t.Errorf("Action %q, want rule.expire", ruleexpiry.Action)
	}
}

func TestExpired(t *testing.T) {
	now := expiry.Add(time.Hour)
	for _, c := range []struct {
		name string
		row  machinerules.MachineRuleRow
		now  time.Time
		want bool
	}{
		{"expired an hour ago", row(), now, true},
		{"expiring at this very second", row(), expiry, true},
		{"expired a year ago (no look-back here: that is the fleet job's)", row(), expiry.AddDate(1, 0, 0), true},
		{"not yet expired", row(), expiry.Add(-time.Second), false},
		{"permanent", row(func(r *machinerules.MachineRuleRow) { r.ExpiresAfter = 0 }), now, false},
		{"a negative expiry", row(func(r *machinerules.MachineRuleRow) { r.ExpiresAfter = -1 }), now, false},
		{"marked DeleteOnNextSync", row(func(r *machinerules.MachineRuleRow) { r.DeleteOnNextSync = true }), now, false},
		{"Policy REMOVE", row(func(r *machinerules.MachineRuleRow) { r.Policy = rudolphtypes.RulePolicyRemove }), now, false},
		{"a blocklist rule", row(func(r *machinerules.MachineRuleRow) { r.Policy = rudolphtypes.RulePolicyBlocklist }), now, true},
	} {
		if got := ruleexpiry.Expired(c.row, c.now); got != c.want {
			t.Errorf("%s: Expired = %v, want %v", c.name, got, c.want)
		}
	}
}

// The entry, field by field, and the whole request compared with the one the audit package builds for the key the
// fleet job has always derived: entries recorded before this change keep refusing a second put.
func TestPutItemInput_TheFleetJobsEntry(t *testing.T) {
	in, err := ruleexpiry.PutItemInput(table, machineID, row())
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(in.TableName) != table {
		t.Errorf("table %q, want %q", aws.ToString(in.TableName), table)
	}
	if got := aws.ToString(in.ConditionExpression); !strings.Contains(got, "attribute_not_exists") {
		t.Errorf("condition %q: the put must refuse an entry that exists", got)
	}
	item := in.Item
	// 1795234271 is the expiry; 0e7c9e5dd76b is the first 6 bytes of SHA-256 over
	// "<len id>:<id><len sk>:<sk><expiry>", the derivation internal/fleet used before the move.
	wantSK := fmt.Sprintf("%019d#0e7c9e5dd76b", expiry.UnixNano())
	for name, want := range map[string]string{
		"PK":         "Audit#2026-11-21",
		"SK":         wantSK,
		"Actor":      "system:fleet-job",
		"Action":     "rule.expire",
		"Target":     "machine:" + machineID,
		"Summary":    "SIGNINGID rule " + signingID + " ALLOWLIST, expired 2026-11-21T04:11:11Z",
		"RecordedAt": expiry.Format(time.RFC3339Nano),
		"DataType":   "Audit",
	} {
		if got := s(item, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if _, ok := item["ExpiresAfter"]; ok {
		t.Error("the audit item carries ExpiresAfter, the store table's TTL attribute: DynamoDB would delete it")
	}

	want, err := audit.PutItemInputAt(table, audit.Entry{
		Actor:   "system:fleet-job",
		Action:  "rule.expire",
		Target:  "machine:" + machineID,
		Summary: rules.AuditSummary(rudolphtypes.RuleTypeSigningID, signingID, rudolphtypes.RulePolicyAllowlist, "expired "+rules.AuditExpiryText(expiry)),
	}, expiry, "0e7c9e5dd76b")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, want) {
		t.Errorf("PutItemInput differs from the fleet job's entry:\n got %#v\nwant %#v", in.Item, want.Item)
	}
}

// The same row always gives the same request; another Mac, rule or expiry gives another key.
func TestPutItemInput_KeyDerivedFromWhatExpired(t *testing.T) {
	key := func(id string, r machinerules.MachineRuleRow) string {
		t.Helper()
		in, err := ruleexpiry.PutItemInput(table, id, r)
		if err != nil {
			t.Fatal(err)
		}
		return s(in.Item, "PK") + " " + s(in.Item, "SK")
	}
	base := key(machineID, row())
	if again := key(machineID, row(func(r *machinerules.MachineRuleRow) { r.Description = "edited" })); again != base {
		t.Errorf("the key depends on the description: %s, then %s", base, again)
	}
	for name, other := range map[string]string{
		"another Mac":       key("0A11CE00-1111-4111-8111-00000000CAFE", row()),
		"another rule":      key(machineID, row(func(r *machinerules.MachineRuleRow) { r.SortKey = "SigningID#ABCDE12345:com.example.other" })),
		"a second later":    key(machineID, row(func(r *machinerules.MachineRuleRow) { r.ExpiresAfter++ })),
		"the same day, 1 h": key(machineID, row(func(r *machinerules.MachineRuleRow) { r.ExpiresAfter += 3600 })),
	} {
		if other == base {
			t.Errorf("%s gives the same key %s", name, base)
		}
	}
}

// There is no expiry to date the entry at, so there is no entry.
func TestPutItemInput_RefusesARowWithoutExpiry(t *testing.T) {
	if _, err := ruleexpiry.PutItemInput(table, machineID, row(func(r *machinerules.MachineRuleRow) { r.ExpiresAfter = 0 })); err == nil {
		t.Error("PutItemInput built an entry for a permanent rule")
	}
}
