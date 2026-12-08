//go:build integration

package fleet_test

// Rule expiries in the audit trail (owner approved, 2026-12-08). Until now the trail showed an expiring machine rule
// only when it was created (`rule.add`, summary ending `, expires <time>`); expiry itself is no write, so nothing
// recorded it. The daily fleet job now does:
//
//   - For every Mac it walks (all of them, Locked or not), it reads the Mac's machine rules partition
//     (`MachineRules#<stored machine id>`) with one Query, paging to the end of the partition: machine rules are
//     written only by admins, so a partition is small, and a page cut short would lose expiries for good.
//   - It records one entry per machine rule whose ExpiresAfter is set, at or before the run's time and no more than
//     7 days before it (TTL deletion lags by days, and a run can fail). Permanent rules, rules not yet expired, rows
//     marked for removal (DeleteOnNextSync or Policy REMOVE: the removal was already recorded) and older expiries are
//     not recorded. Global and group rules never expire.
//   - The entry: actor `system:fleet-job`, action `rule.expire`, target `machine:<stored machine id>`, summary in the
//     style of `rule.add` (internal/cli/rule: ruleSummary with "expired " and auditExpiryText), e.g.
//     `SIGNINGID rule EQHXZ8M8AV:com.example.tool ALLOWLIST, expired 2026-11-21T04:11:11Z`.
//   - It is dated at the expiry, not at the run: day partition `Audit#<UTC day of the expiry>`, sort key
//     `<ExpiresAfter in ns, 19 digits>#<12 hex>`, RecordedAt the expiry. The 12 hex digits are derived from the machine
//     ID, the rule's sort key and ExpiresAfter, so a rerun puts the same key, the conditional put refuses it, and that
//     refusal is not an error. The key keeps the audit package's format, so List and ListPage (and their cursors) work
//     on these entries as on any other.
//   - A failed audit write does not stop the walk or the snapshot, but Run still returns an error at the end, since the
//     job's only alarm counts Lambda Errors.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/airbnb/rudolph/internal/fleet"
	"github.com/airbnb/rudolph/internal/testutil/ddblocal"
	rudolphdynamodb "github.com/airbnb/rudolph/pkg/dynamodb"
	"github.com/airbnb/rudolph/pkg/model/audit"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	"github.com/airbnb/rudolph/pkg/model/rules"
	rudolphtypes "github.com/airbnb/rudolph/pkg/types"
)

const (
	expireActor  = "system:fleet-job"
	expireAction = "rule.expire"
	signingID    = "EQHXZ8M8AV:com.example.tool"
	teamID       = "EQHXZ8M8AV"
)

// machineRule is a machine rule row as the CLI stores it (machinerules.MachineRuleRow).
type machineRule struct {
	machine          string
	ruleType         rudolphtypes.RuleType
	identifier       string
	policy           rudolphtypes.Policy
	expires          time.Time // zero: permanent
	deleteOnNextSync bool
	description      string
}

func (r machineRule) sk() string {
	return rules.RuleSortKeyFromTypeIdentifier(r.identifier, r.ruleType)
}

func (r machineRule) item(t *testing.T) map[string]types.AttributeValue {
	t.Helper()
	row := machinerules.MachineRuleRow{
		PrimaryKey:       rudolphdynamodb.PrimaryKey{PartitionKey: machinerules.MachineRulesPK(r.machine), SortKey: r.sk()},
		SantaRule:        rules.SantaRule{RuleType: r.ruleType, Policy: r.policy, Identifier: r.identifier},
		Description:      r.description,
		DeleteOnNextSync: r.deleteOnNextSync,
	}
	if !r.expires.IsZero() {
		row.ExpiresAfter = r.expires.Unix()
	}
	av, err := attributevalue.MarshalMap(row)
	if err != nil {
		t.Fatal(err)
	}
	return av
}

func machineRules(t *testing.T, rs ...machineRule) {
	t.Helper()
	var requests []types.WriteRequest
	for _, r := range rs {
		requests = append(requests, types.WriteRequest{PutRequest: &types.PutRequest{Item: r.item(t)}})
	}
	for len(requests) > 0 {
		n := min(25, len(requests))
		pending := map[string][]types.WriteRequest{ddblocal.TableName: requests[:n]}
		for len(pending) > 0 {
			out, err := ddblocal.Raw(t).BatchWriteItem(ctx, &dynamodb.BatchWriteItemInput{RequestItems: pending})
			if err != nil {
				t.Fatal(err)
			}
			pending = out.UnprocessedItems
		}
		requests = requests[n:]
	}
}

// expiredSummary is the summary the job writes, in the style of rule.add's (internal/cli/rule, ruleSummary).
func expiredSummary(r machineRule) string {
	typ, err := r.ruleType.MarshalText()
	if err != nil {
		panic(err)
	}
	policy, err := r.policy.MarshalText()
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%s rule %s %s, expired %s", typ, r.identifier, policy, r.expires.UTC().Format(time.RFC3339))
}

// expireEntries lists the trail's rule.expire entries since since, newest first.
func expireEntries(t *testing.T, since time.Time) []audit.Entry {
	t.Helper()
	all, err := audit.List(ddblocal.Client(t), since, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []audit.Entry
	for _, e := range all {
		if e.Action == expireAction {
			out = append(out, e)
		}
	}
	return out
}

func describeEntries(es []audit.Entry) string {
	var b strings.Builder
	for _, e := range es {
		fmt.Fprintf(&b, "\n  %s %s %s %s %q", e.Time.UTC().Format(time.RFC3339Nano), e.Actor, e.Action, e.Target, e.Summary)
	}
	return b.String()
}

// auditItems reads one day partition of the audit trail as stored.
func auditItems(t *testing.T, day time.Time) []map[string]types.AttributeValue {
	t.Helper()
	out, err := ddblocal.Raw(t).Query(ctx, &dynamodb.QueryInput{
		TableName:                 aws.String(ddblocal.TableName),
		KeyConditionExpression:    aws.String("PK = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: "Audit#" + day.UTC().Format("2006-01-02")}},
		ConsistentRead:            aws.Bool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.Items
}

type auditClock struct{ t time.Time }

func (c auditClock) Now() time.Time { return c.t }

// The audit package's own sort key format (pkg/model/audit, sortKeyFormat).
var auditSK = regexp.MustCompile(`^[0-9]{19}#[0-9a-f]{12}$`)

// An expired machine rule gives exactly one rule.expire entry: the fleet job's actor, the Mac's target, a rule.add style
// summary, dated at the expiry. Listed with the CLI's own entries it sits where the expiry happened, not where the run
// did, and it is stored as any audit entry is (no ExpiresAfter, so TTL never deletes it). The rule row is left alone.
func TestRuleExpire_RecordsOneEntryDatedAtTheExpiry(t *testing.T) {
	reset(t)
	seed(t, mac{id: machineID(1), hostname: "a"})
	expiry := time.Date(2026, 11, 21, 4, 11, 11, 0, time.UTC) // the day before the run
	rule := machineRule{machine: machineID(1), ruleType: rudolphtypes.RuleTypeSigningID, identifier: signingID,
		policy: rudolphtypes.RulePolicyAllowlist, expires: expiry, description: "temporary allow"}
	machineRules(t, rule)
	client := ddblocal.Client(t)
	for _, e := range []struct {
		at     time.Time
		action string
	}{{expiry.Add(-time.Hour), "rule.add"}, {now.Add(-time.Hour), "config.update"}} {
		if err := audit.Record(auditClock{e.at}, client, audit.Entry{Actor: "cli:admin@admin-mac", Action: e.action, Target: "machine:" + machineID(1), Summary: "x"}); err != nil {
			t.Fatal(err)
		}
	}

	run(t)

	all, err := audit.List(client, now.AddDate(0, 0, -7), 100)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, e := range all {
		actions = append(actions, e.Action)
	}
	if strings.Join(actions, ",") != "config.update,rule.expire,rule.add" {
		t.Fatalf("audit trail newest first: %v, want [config.update rule.expire rule.add] (the expiry dated when it happened):%s", actions, describeEntries(all))
	}
	got := all[1]
	if got.Actor != expireActor {
		t.Errorf("actor %q, want %q", got.Actor, expireActor)
	}
	if want := "machine:" + machineID(1); got.Target != want {
		t.Errorf("target %q, want %q", got.Target, want)
	}
	if want := "SIGNINGID rule " + signingID + " ALLOWLIST, expired 2026-11-21T04:11:11Z"; got.Summary != want {
		t.Errorf("summary %q, want %q", got.Summary, want)
	}
	if !got.Time.Equal(expiry) {
		t.Errorf("entry dated %s, want the expiry %s (not the run's time %s)", got.Time, expiry, now)
	}

	var stored map[string]types.AttributeValue
	for _, item := range auditItems(t, expiry) {
		if s(item, "Action") == expireAction {
			if stored != nil {
				t.Fatal("two rule.expire items in the expiry's day partition")
			}
			stored = item
		}
	}
	if stored == nil {
		t.Fatalf("no rule.expire item in Audit#%s, the partition of the expiry's UTC day", expiry.Format("2006-01-02"))
	}
	sk := s(stored, "SK")
	if !auditSK.MatchString(sk) {
		t.Errorf("SK %q is not <19-digit ns>#<12 hex>: List and ListPage's cursor need that format", sk)
	} else if want := fmt.Sprintf("%019d", expiry.UnixNano()); sk[:19] != want {
		t.Errorf("SK %q does not start with the expiry in nanoseconds, %s", sk, want)
	}
	if got := s(stored, "RecordedAt"); got != expiry.Format(time.RFC3339Nano) {
		t.Errorf("RecordedAt %q, want %q", got, expiry.Format(time.RFC3339Nano))
	}
	if got := s(stored, "DataType"); got != "Audit" {
		t.Errorf("DataType %q, want Audit", got)
	}
	if _, ok := stored["ExpiresAfter"]; ok {
		t.Error("the audit item carries ExpiresAfter, the store table's TTL attribute: DynamoDB would delete it")
	}

	out, err := ddblocal.Raw(t).GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(ddblocal.TableName),
		Key: map[string]types.AttributeValue{
			"PK": &types.AttributeValueMemberS{Value: machinerules.MachineRulesPK(machineID(1))},
			"SK": &types.AttributeValueMemberS{Value: rule.sk()},
		},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Item) == 0 || s(out.Item, "Description") != "temporary allow" {
		t.Errorf("the expired rule's row was changed or deleted by the job: %v", out.Item)
	}
}

// auditPuts is a fleet.Client that records the audit PutItem requests the job sends to the store table.
type auditPuts struct {
	*recorder
	mu   sync.Mutex
	puts []*dynamodb.PutItemInput
	// fail, when set, fails the audit puts it matches with an error that is not a refused condition.
	fail func(item map[string]types.AttributeValue) bool
}

func (a *auditPuts) PutItem(ctx context.Context, in *dynamodb.PutItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if aws.ToString(in.TableName) == ddblocal.TableName && strings.HasPrefix(s(in.Item, "PK"), "Audit#") {
		a.mu.Lock()
		a.puts = append(a.puts, in)
		a.mu.Unlock()
		if a.fail != nil && a.fail(in.Item) {
			return nil, errors.New("injected audit PutItem failure")
		}
	}
	return a.recorder.PutItem(ctx, in, optFns...)
}

var _ fleet.Client = (*auditPuts)(nil)

// A rerun at the same time, and the next day's run while the row still exists, put the same entry again; the
// conditional put refuses it, the run succeeds, and the trail still has one entry.
func TestRuleExpire_RerunsRecordItOnce(t *testing.T) {
	reset(t)
	seed(t, mac{id: machineID(1), hostname: "a"})
	expiry := now.Add(-3 * time.Hour)
	machineRules(t, machineRule{machine: machineID(1), ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(1),
		policy: rudolphtypes.RulePolicyBlocklist, expires: expiry})

	var puts []*dynamodb.PutItemInput
	for i, at := range []time.Time{now, now, now.Add(10 * time.Minute), now.Add(24 * time.Hour)} {
		client := &auditPuts{recorder: newRecorder(t)}
		if err := fleet.Run(ctx, fleet.Options{Client: client, Table: ddblocal.EventsTableName, StoreTable: ddblocal.TableName, Now: func() time.Time { return at }}); err != nil {
			t.Fatalf("run %d: %v (a put refused because the entry exists is not an error)", i+1, err)
		}
		puts = append(puts, client.puts...)
	}
	got := expireEntries(t, now.AddDate(0, 0, -7))
	if len(got) != 1 {
		t.Fatalf("%d rule.expire entries after 4 runs, want 1:%s", len(got), describeEntries(got))
	}
	if !got[0].Time.Equal(expiry) {
		t.Errorf("entry dated %s, want %s", got[0].Time, expiry)
	}
	if len(puts) < 4 {
		t.Fatalf("%d audit PutItem calls over 4 runs, want one a run: the job may not read the trail (its role has PutItem on Audit#* only), so it puts the entry again and the condition refuses it", len(puts))
	}
	key := ""
	for _, in := range puts {
		if !strings.Contains(aws.ToString(in.ConditionExpression), "attribute_not_exists") {
			t.Errorf("audit PutItem without attribute_not_exists: %q", aws.ToString(in.ConditionExpression))
		}
		k := s(in.Item, "PK") + " " + s(in.Item, "SK")
		if key != "" && k != key {
			t.Errorf("the same expiry was put under two keys, %s and %s: the key must not depend on the run", key, k)
		}
		key = k
	}
}

// Recorded: an expiry at or before the run's time, back to 7 days. Not recorded: a permanent rule, a rule not yet
// expired, a row marked for removal (DeleteOnNextSync, or Policy REMOVE), and an expiry more than 7 days old. A rule not
// yet expired is recorded by the first run after it expires, dated at its expiry.
func TestRuleExpire_WhichRulesAreRecorded(t *testing.T) {
	reset(t)
	seed(t, mac{id: machineID(1), hostname: "a"})
	id := machineID(1)
	atRun := machineRule{machine: id, ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(1), policy: rudolphtypes.RulePolicyAllowlist, expires: now}
	sixDays := machineRule{machine: id, ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(2), policy: rudolphtypes.RulePolicyBlocklist, expires: now.Add(-6 * 24 * time.Hour)}
	later := machineRule{machine: id, ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(3), policy: rudolphtypes.RulePolicyAllowlist, expires: now.Add(time.Hour)}
	permanent := machineRule{machine: id, ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(4), policy: rudolphtypes.RulePolicyAllowlist}
	removing := machineRule{machine: id, ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(5), policy: rudolphtypes.RulePolicyAllowlist, expires: now.Add(-time.Hour), deleteOnNextSync: true}
	removed := machineRule{machine: id, ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(6), policy: rudolphtypes.RulePolicyRemove, expires: now.Add(-time.Hour)}
	tooOld := machineRule{machine: id, ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(7), policy: rudolphtypes.RulePolicyAllowlist, expires: now.Add(-8 * 24 * time.Hour)}
	machineRules(t, atRun, sixDays, later, permanent, removing, removed, tooOld)

	run(t)
	got := map[string]audit.Entry{}
	entries := expireEntries(t, now.AddDate(0, 0, -30))
	for _, e := range entries {
		got[e.Summary] = e
	}
	for name, r := range map[string]machineRule{"expiring at the run's time": atRun, "expired 6 days ago": sixDays} {
		e, ok := got[expiredSummary(r)]
		if !ok {
			t.Errorf("a rule %s was not recorded (want summary %q):%s", name, expiredSummary(r), describeEntries(entries))
			continue
		}
		if !e.Time.Equal(r.expires) {
			t.Errorf("a rule %s: dated %s, want %s", name, e.Time, r.expires)
		}
	}
	for _, e := range entries {
		for name, r := range map[string]machineRule{"not yet expired": later, "permanent": permanent, "marked DeleteOnNextSync": removing,
			"with Policy REMOVE": removed, "expired 8 days ago (past the 7-day look-back)": tooOld} {
			if strings.Contains(e.Summary, r.identifier) {
				t.Errorf("a rule %s was recorded: %q", name, e.Summary)
			}
		}
	}
	if len(entries) != 2 {
		t.Errorf("%d rule.expire entries, want 2:%s", len(entries), describeEntries(entries))
	}

	// Two hours later the rule that was not yet expired has expired: recorded, dated at its expiry, nothing else added.
	runAt(t, now.Add(2*time.Hour))
	entries = expireEntries(t, now.AddDate(0, 0, -30))
	if len(entries) != 3 {
		t.Fatalf("%d rule.expire entries after the later run, want 3:%s", len(entries), describeEntries(entries))
	}
	if e := entries[0]; e.Summary != expiredSummary(later) || !e.Time.Equal(later.expires) {
		t.Errorf("newest entry %s %q, want %s %q", e.Time, e.Summary, later.expires, expiredSummary(later))
	}
}

// Several Macs, several rules each: every expiry is recorded once on its own Mac, two rules of one Mac expiring in the
// same second included, and the same rule expiring at the same second on two Macs included. A Mac Rudolph intends to
// lock (whose unknown markers are not read) is checked too. Each Mac's machine rules are read with one Query of its
// own partition, Macs without machine rules included, and the entries page through ListPage like any others.
func TestRuleExpire_SeveralMacsAndRules(t *testing.T) {
	reset(t)
	seed(t,
		mac{id: machineID(1), hostname: "a"},
		mac{id: machineID(2), hostname: "b"},
		mac{id: machineID(3), hostname: "c", ownMode: lockdown},
		mac{id: machineID(4), hostname: "d"},
	)
	same := now.Add(-5 * time.Hour).Truncate(time.Second)
	expired := []machineRule{
		{machine: machineID(1), ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(1), policy: rudolphtypes.RulePolicyAllowlist, expires: same},
		{machine: machineID(1), ruleType: rudolphtypes.RuleTypeTeamID, identifier: teamID, policy: rudolphtypes.RulePolicyAllowlist, expires: same},
		{machine: machineID(1), ruleType: rudolphtypes.RuleTypeSigningID, identifier: signingID, policy: rudolphtypes.RulePolicySilentBlocklist, expires: now.Add(-30 * time.Hour)},
		{machine: machineID(2), ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(1), policy: rudolphtypes.RulePolicyAllowlist, expires: same},
		{machine: machineID(3), ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(9), policy: rudolphtypes.RulePolicyAllowlist, expires: now.Add(-50 * time.Hour)},
	}
	machineRules(t, expired...)
	machineRules(t, machineRule{machine: machineID(2), ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(2), policy: rudolphtypes.RulePolicyBlocklist})

	rec := run(t)

	entries := expireEntries(t, now.AddDate(0, 0, -7))
	got := map[string]int{}
	for _, e := range entries {
		got[e.Target+" | "+e.Summary]++
		if e.Actor != expireActor {
			t.Errorf("actor %q, want %q", e.Actor, expireActor)
		}
	}
	for _, r := range expired {
		if k := "machine:" + r.machine + " | " + expiredSummary(r); got[k] != 1 {
			t.Errorf("%d entries %q, want 1", got[k], k)
		}
	}
	if len(entries) != len(expired) {
		t.Errorf("%d rule.expire entries, want %d:%s", len(entries), len(expired), describeEntries(entries))
	}

	reads := map[string]int{}
	for _, c := range rec.calls {
		if c.op == "Query" && len(c.keys) == 1 && strings.HasPrefix(c.keys[0], "MachineRules#") {
			if c.table != ddblocal.TableName || c.index != "" {
				t.Errorf("machine rules read from %s index %q, want the store table itself", c.table, c.index)
			}
			reads[strings.TrimPrefix(c.keys[0], "MachineRules#")]++
		}
	}
	for i := 1; i <= 4; i++ {
		if reads[machineID(i)] != 1 {
			t.Errorf("Mac %d: %d Queries of its machine rules, want 1", i, reads[machineID(i)])
		}
	}
	if len(reads) != 4 {
		t.Errorf("machine rules of %d partitions read, want the 4 Macs': %v", len(reads), reads)
	}

	// The entries page one at a time, newest first, each once.
	var paged []audit.Entry
	cursor := ""
	for i := 0; i < 20; i++ {
		page, next, err := audit.ListPage(ddblocal.Client(t), now.AddDate(0, 0, -7), 1, cursor)
		if err != nil {
			t.Fatalf("ListPage page %d: %v", i+1, err)
		}
		paged = append(paged, page...)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(paged) != len(expired) {
		t.Errorf("ListPage with limit 1 returned %d entries, want %d:%s", len(paged), len(expired), describeEntries(paged))
	}
	for i := 1; i < len(paged); i++ {
		if paged[i].Time.After(paged[i-1].Time) {
			t.Errorf("ListPage not newest first:%s", describeEntries(paged))
			break
		}
	}
}

// A machine rules partition larger than one Query page (1 MB) is read to its end: an expiry on the last page is still
// recorded.
func TestRuleExpire_ReadsEveryPageOfAMacsRules(t *testing.T) {
	reset(t)
	seed(t, mac{id: machineID(1), hostname: "a"})
	padding := strings.Repeat("p", 3500)
	var big []machineRule
	for i := 0; i < 320; i++ {
		big = append(big, machineRule{machine: machineID(1), ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(100 + i),
			policy: rudolphtypes.RulePolicyAllowlist, description: padding})
	}
	machineRules(t, big...)
	// TeamID# sorts after Binary#, so this row is on the last page.
	last := machineRule{machine: machineID(1), ruleType: rudolphtypes.RuleTypeTeamID, identifier: teamID, policy: rudolphtypes.RulePolicyBlocklist, expires: now.Add(-time.Hour)}
	machineRules(t, last)

	first, err := ddblocal.Raw(t).Query(ctx, &dynamodb.QueryInput{
		TableName:                 aws.String(ddblocal.TableName),
		KeyConditionExpression:    aws.String("PK = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: machinerules.MachineRulesPK(machineID(1))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.LastEvaluatedKey) == 0 {
		t.Fatalf("fixture: the partition fits one Query page (%d items); the test needs more than one", len(first.Items))
	}

	run(t)
	entries := expireEntries(t, now.AddDate(0, 0, -7))
	if len(entries) != 1 || entries[0].Summary != expiredSummary(last) {
		t.Errorf("rule.expire entries %s, want one %q from the partition's last page", describeEntries(entries), expiredSummary(last))
	}
}

// An audit write that fails does not stop the run: every Mac's rows and the pointer are written, other Macs' expiries
// are still recorded, and Run returns an error so the job's alarm (Lambda Errors) sees it.
func TestRuleExpire_AuditFailureStillWritesTheSnapshotAndFailsTheRun(t *testing.T) {
	reset(t)
	seed(t, mac{id: machineID(1), hostname: "a"}, mac{id: machineID(2), hostname: "b"})
	machineRules(t,
		machineRule{machine: machineID(1), ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(1), policy: rudolphtypes.RulePolicyAllowlist, expires: now.Add(-time.Hour)},
		machineRule{machine: machineID(2), ruleType: rudolphtypes.RuleTypeBinary, identifier: sha(2), policy: rudolphtypes.RulePolicyAllowlist, expires: now.Add(-time.Hour)},
	)
	client := &auditPuts{recorder: newRecorder(t), fail: func(item map[string]types.AttributeValue) bool {
		return s(item, "Target") == "machine:"+machineID(1)
	}}
	err := fleet.Run(ctx, fleet.Options{Client: client, Table: ddblocal.EventsTableName, StoreTable: ddblocal.TableName, Now: func() time.Time { return now }})
	if err == nil {
		t.Fatal("Run returned nil after an audit write failed: the job's only alarm is Lambda Errors")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "audit") {
		t.Errorf("Run's error %q does not say it was the audit trail that failed", err)
	}
	p, ok := readPointer(t)
	if !ok {
		t.Fatal("no pointer: a failed audit write stopped the snapshot")
	}
	if p.Macs != 2 {
		t.Errorf("pointer counts %d Macs, want 2", p.Macs)
	}
	if got := len(rows(t, p, "Ready#All")); got != 2 {
		t.Errorf("Ready#All has %d rows, want 2", got)
	}
	entries := expireEntries(t, now.AddDate(0, 0, -7))
	if len(entries) != 1 || entries[0].Target != "machine:"+machineID(2) {
		t.Errorf("rule.expire entries %s, want the second Mac's only", describeEntries(entries))
	}
}
