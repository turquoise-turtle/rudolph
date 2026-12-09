package fleet_test

// The fleet job and the rule expiry stream function (internal/expirystream) write the same rule.expire entries, so that
// each de-duplicates the other through the conditional put. They must not drift apart: what counts as expired, the
// entry and its key live in internal/ruleexpiry, and the job calls it rather than keeping copies of its own. The job is
// now the backup for a stream outage (a stream keeps records for 24 hours), so its comments must not say that rows
// linger for days.

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/airbnb/rudolph/internal/fleet"
	"github.com/airbnb/rudolph/internal/ruleexpiry"
)

func TestRuleExpire_TheJobsActorAndActionAreTheSharedOnes(t *testing.T) {
	if fleet.ExpiryActor != ruleexpiry.Actor {
		t.Errorf("fleet.ExpiryActor %q, ruleexpiry.Actor %q: the two writers must agree", fleet.ExpiryActor, ruleexpiry.Actor)
	}
	if fleet.ExpiryAction != ruleexpiry.Action {
		t.Errorf("fleet.ExpiryAction %q, ruleexpiry.Action %q: the two writers must agree", fleet.ExpiryAction, ruleexpiry.Action)
	}
}

func TestRuleExpire_TheJobUsesTheSharedCode(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	imports := map[string]bool{}
	var src strings.Builder
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			imports[p] = true
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
		src.WriteString("\n")
	}
	code := src.String()
	if !imports["github.com/airbnb/rudolph/internal/ruleexpiry"] {
		t.Error("internal/fleet does not import internal/ruleexpiry")
	}
	if imports["crypto/sha256"] {
		t.Error("internal/fleet still imports crypto/sha256: the entry's key suffix belongs to internal/ruleexpiry")
	}
	for _, dup := range []string{"audit.PutItemInputAt", "row.DeleteOnNextSync", "RulePolicyRemove", "rules.AuditSummary"} {
		if strings.Contains(code, dup) {
			t.Errorf("internal/fleet still uses %s itself: the expired-row test and the entry belong to internal/ruleexpiry", dup)
		}
	}
	for _, want := range []string{"ruleexpiry.Expired(", "ruleexpiry.PutItemInput("} {
		if !strings.Contains(code, want) {
			t.Errorf("internal/fleet does not call %s", want)
		}
	}
	if regexp.MustCompile(`(?i)TTL[^.]*\bdays later\b`).MatchString(code) {
		t.Error("internal/fleet still says TTL deletes an expired rule's row days later; it took under two hours in production")
	}
	if !regexp.MustCompile(`(?i)stream[^.]*(backup|back-up|fallback|outage)|(backup|back-up|fallback|outage)[^.]*stream`).MatchString(code) {
		t.Error("internal/fleet does not say the job is the backup for the expiry stream")
	}
}
