//go:build integration

package fleet_test

// Rules hashes are never compared across Macs. Santa's maintainers confirmed that the rules hash a Mac reports is only
// meant for comparing that Mac with itself across its own syncs: two Macs sent the same rules may report different
// hashes, so a "Macs sent the same rules should agree" check (the former Reason Outlier) lists healthy Macs and cannot
// be fixed. The owner removed it. What stays under Rules is NotApplied only: a sync with a postflight that applied
// fewer rules than it received, with RulesReceived, RulesProcessed and the Mac's own Hash when it reported one.
//
// With the check gone the job has no reason to know when rules last changed: it reads neither the rules feed
// (`RulesFeed`, which its role no longer grants) nor the group registry a second time for groups' RulesChangedAt.
// RulesChangedAt itself stays on the registry (the CLI and the web view write it, `rudolph group show` prints it).

import (
	"testing"
	"time"

	"github.com/airbnb/rudolph/internal/testutil/ddblocal"
	"github.com/airbnb/rudolph/pkg/clock"
	"github.com/airbnb/rudolph/pkg/model/feedrules"
	"github.com/airbnb/rudolph/pkg/model/globalrules"
	"github.com/airbnb/rudolph/pkg/model/syncstate"
	rudolphtypes "github.com/airbnb/rudolph/pkg/types"
)

// feedRow stores a rules feed row stamped at, as the rule writers do, for the rule on binary n.
func feedRow(t *testing.T, at time.Time, n int) {
	t.Helper()
	putStore(t, map[string]any{"PK": feedrules.Partition, "SK": clock.RFC3339(at) + "#Binary#" + sha(n),
		"DataType": string(feedrules.GetDataType()), "RuleType": 1, "Policy": 1, "Identifier": sha(n),
		"ExpiresAfter": at.AddDate(0, 0, 90).Unix()})
}

// hashMacs builds Macs that completed a sync at the given times, applied every rule they received, and reported the
// given digest and rules hash.
type hashMacs struct {
	t    *testing.T
	next int
	macs []mac
}

func (h *hashMacs) add(digest, hash string, postflight time.Time) mac {
	h.next++
	m := mac{id: machineID(h.next), hostname: "m" + machineID(h.next)[:8], digest: digest, rulesHash: hash,
		rulesReceived: 3, rulesProcessed: 3, preflightAt: postflight.Add(-time.Minute), postflightAt: postflight}
	h.macs = append(h.macs, m)
	return m
}

// notApplied adds a Mac like add's that applied 2 of the 3 rules it received.
func (h *hashMacs) notApplied(digest, hash string, postflight time.Time) mac {
	m := h.add(digest, hash, postflight)
	h.macs[len(h.macs)-1].rulesProcessed = 2
	m.rulesProcessed = 2
	return m
}

// inGroup adds a Mac assigned to group.
func (h *hashMacs) inGroup(group, digest, hash string, postflight time.Time) mac {
	m := h.add(digest, hash, postflight)
	h.macs[len(h.macs)-1].assigned = []string{group}
	m.assigned = []string{group}
	return m
}

func (h *hashMacs) seed() { h.t.Helper(); seed(h.t, h.macs...) }

// stampedGroup is a registry entry with, when changed is not zero, the time its rules last changed.
type stampedGroup struct {
	name    string
	changed time.Time
}

// stampedRegistry writes the group registry as Rudolph stores it, with RulesChangedAt where given.
func stampedRegistry(t *testing.T, groups ...stampedGroup) {
	t.Helper()
	entries := map[string]any{}
	for i, g := range groups {
		e := map[string]any{"Description": g.name, "AcceptReported": false, "RulesVersion": i + 1, "CreatedAt": rfc(now.AddDate(0, -1, 0))}
		if !g.changed.IsZero() {
			e["RulesChangedAt"] = rfc(g.changed)
		}
		entries[g.name] = e
	}
	putStore(t, map[string]any{"PK": "GroupRegistry", "SK": "Current", "DataType": "GroupRegistry", "Groups": entries,
		"MembershipVersion": 1, "RulesVersionCounter": len(groups)})
}

// groupRuleWithPolicy stores a group rule on binary n with the given policy.
func groupRuleWithPolicy(t *testing.T, group string, n, policy int) {
	t.Helper()
	putStore(t, map[string]any{"PK": "GroupRules#" + group, "SK": "Binary#" + sha(n), "RuleType": 1, "Policy": policy,
		"Identifier": sha(n), "Group": group, "DataType": "GroupRule", "Description": "fleet test"})
}

// expectOnlyNotApplied runs the job and fails unless the Rules list holds exactly the want Mac, as NotApplied, with
// the attributes a NotApplied row has always had and none that only the outlier check wrote. The pointer must count
// that one Mac, both under Rules and in Attention (every other Mac in these fleets is healthy).
func expectOnlyNotApplied(t *testing.T, want mac) *recorder {
	t.Helper()
	rec := run(t)
	p := mustPointer(t)
	listed := rows(t, p, "Health#Rules")
	for _, row := range listed {
		if row["ExpectedHash"] != nil {
			t.Errorf("Rules row %s has ExpectedHash %q; no row may carry it now that hashes are not compared across Macs", s(row, "MachineID"), s(row, "ExpectedHash"))
		}
		if got := s(row, "Reason"); got != "NotApplied" {
			t.Errorf("Rules row %s has Reason %q; NotApplied is the only reason left", s(row, "MachineID"), got)
		}
	}
	if len(listed) != 1 {
		t.Errorf("Rules lists %v, want only %s (the Mac that applied 2 of 3 rules); differing rules hashes list nobody", sks(listed), want.id)
	}
	if got := p.Health["Rules"]; got != 1 {
		t.Errorf("Health.Rules %d, want 1 (the NotApplied Mac only)", got)
	}
	if p.Attention != 1 {
		t.Errorf("Attention %d, want 1 (the NotApplied Mac only)", p.Attention)
	}
	row := byMachine(listed)[want.id]
	if row == nil {
		t.Errorf("the Mac that applied 2 of 3 rules (%s) is not listed under Rules", want.id)
		return rec
	}
	if got := s(row, "SK"); got != want.id {
		t.Errorf("NotApplied row sort key %q, want the machine ID %q", got, want.id)
	}
	if got := s(row, "Hash"); got != want.rulesHash {
		t.Errorf("NotApplied row Hash %q, want the Mac's own hash %q", got, want.rulesHash)
	}
	received, _ := n(row, "RulesReceived")
	processed, _ := n(row, "RulesProcessed")
	if received != 3 || processed != 2 {
		t.Errorf("NotApplied row received %d, processed %d; want 3 and 2", received, processed)
	}
	allowed := map[string]bool{"PK": true, "SK": true, "MachineID": true, "Hostname": true, "SerialNum": true, "LastSeen": true,
		"LastCompleted": true, "ExpiresAfter": true, "Reason": true, "RulesReceived": true, "RulesProcessed": true, "Hash": true}
	for name := range row {
		if !allowed[name] {
			t.Errorf("NotApplied row has attribute %s, which it did not have before the outlier check was removed", name)
		}
	}
	return rec
}

// noRulesChangeReads fails when the run read the rules feed, or the group registry more than once: both were only read
// to judge rules hash outliers.
func noRulesChangeReads(t *testing.T, rec *recorder) {
	t.Helper()
	registryReads := 0
	for _, c := range rec.calls {
		for _, k := range c.keys {
			if k == feedrules.Partition {
				t.Errorf("the run made a %s of the %s partition (limit %d, newest first %v); nothing in the fleet job needs the rules feed now", c.op, k, c.limit, c.backward)
			}
		}
		if c.op == "GetItem" && len(c.keys) == 1 && c.keys[0] == "GroupRegistry" {
			registryReads++
		}
	}
	if registryReads != 1 {
		t.Errorf("the group registry was read %d times, want once (at the start of the run; groups' RulesChangedAt is not read again)", registryReads)
	}
}

// Three Macs of one digest agree, a fourth reports another hash: under the outlier check it was listed against the
// three. Now nobody is listed for it, while a Mac of the same digest that applied fewer rules than it received is
// still listed as NotApplied, once.
func TestFleet_DifferingRulesHashesAreNotListed(t *testing.T) {
	reset(t)
	base := now.Add(-2 * time.Hour)
	h := &hashMacs{t: t}
	for i := 0; i < 3; i++ {
		h.add("d1", "h1", base.Add(time.Duration(i)*time.Minute))
	}
	h.add("d1", "h2", base.Add(11*time.Minute))
	partial := h.notApplied("d1", "h3", base.Add(20*time.Minute))
	h.seed()

	ddblocal.ResetCounts()
	rec := expectOnlyNotApplied(t, partial)
	noRulesChangeReads(t, rec)
	if n := ddblocal.Counts()["Scan"]; n != 0 {
		t.Errorf("%d Scan calls", n)
	}
}

// The case that used to need the rules feed: a global rule removed late in the day, most Macs not synced since and
// still reporting the old hash, one Mac synced since reporting a third hash. None of them is listed, the feed is not
// read, and the NotApplied Mac among them still is.
func TestFleet_DifferingRulesHashesAfterAGlobalRuleChangeAreNotListed(t *testing.T) {
	reset(t)
	ruleChange := now.Add(-4 * time.Hour)
	added := clock.FrozenTimeProvider{Current: ruleChange.AddDate(0, 0, -3)}
	if err := globalrules.AddNewGlobalRule(added, ddblocal.Client(t), sha(1), rudolphtypes.RuleTypeBinary, rudolphtypes.RulePolicyAllowlist, "fleet test"); err != nil {
		t.Fatal(err)
	}
	removed := clock.FrozenTimeProvider{Current: ruleChange}
	if err := globalrules.RemoveGlobalRule(removed, ddblocal.Client(t), ddblocal.Client(t), "Binary#"+sha(1), "fleet-test-remove"); err != nil {
		t.Fatal(err)
	}
	feedRow(t, ruleChange.AddDate(0, 0, -10), 2)
	after := ruleChange.Add(syncstate.FeedSyncCursorOverlap + time.Minute)

	h := &hashMacs{t: t}
	for i := 0; i < 3; i++ {
		h.add("d1", "old", ruleChange.Add(-3*time.Hour+time.Duration(i)*time.Minute))
	}
	for i := 0; i < 4; i++ {
		h.add("d1", "new", after.Add(time.Duration(i)*15*time.Minute))
	}
	h.add("d1", "other", after.Add(5*time.Minute))
	// Within the old feed cursor overlap after the change.
	h.add("d1", "old", ruleChange.Add(5*time.Minute))
	partial := h.notApplied("d1", "partial", after.Add(30*time.Minute))
	h.seed()

	rec := expectOnlyNotApplied(t, partial)
	noRulesChangeReads(t, rec)
}

// Groups with a rule for the same identifier and different policies, a group whose rules changed recently, and a
// group without RulesChangedAt: no Mac is listed for its hash, whatever its groups, and the registry is read once.
func TestFleet_DifferingRulesHashesInGroupsAreNotListed(t *testing.T) {
	reset(t)
	groupChange := now.Add(-4 * time.Hour)
	stampedRegistry(t, stampedGroup{name: "A"}, stampedGroup{name: "B"}, stampedGroup{name: "G", changed: groupChange})
	groupRuleWithPolicy(t, "A", 1, 1)
	groupRuleWithPolicy(t, "B", 1, 2)
	groupRuleWithPolicy(t, "G", 2, 2)
	feedRow(t, groupChange.AddDate(0, 0, -3), 5)

	base := now.Add(-2 * time.Hour)
	h := &hashMacs{t: t}
	for i := 0; i < 5; i++ {
		h.inGroup("A", "d1", "HA", base.Add(time.Duration(i)*time.Minute))
	}
	for i := 0; i < 3; i++ {
		h.inGroup("B", "d1", "HB", base.Add(time.Duration(10+i)*time.Minute))
	}
	h.inGroup("B", "d1", "HX", now.Add(-90*time.Minute))
	after := groupChange.Add(syncstate.FeedSyncCursorOverlap + time.Minute)
	for i := 0; i < 4; i++ {
		h.inGroup("G", "d2", "old", groupChange.Add(-3*time.Hour+time.Duration(i)*time.Minute))
	}
	for i := 0; i < 3; i++ {
		h.inGroup("G", "d2", "new", after.Add(time.Duration(i)*20*time.Minute))
	}
	h.inGroup("G", "d2", "third", after.Add(5*time.Minute))
	partial := h.inGroup("G", "d2", "partial", after.Add(40*time.Minute))
	h.macs[len(h.macs)-1].rulesProcessed = 2
	h.seed()

	rec := expectOnlyNotApplied(t, partial)
	noRulesChangeReads(t, rec)
}
