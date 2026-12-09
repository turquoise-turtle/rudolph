package expirystream_test

// A record whose put fails is retried, but one that fails every retry is lost for good: TTL has already deleted the
// row, so the fleet job never sees it either. Each failure must therefore page someone (owner decision, 2026-12-09).
// The handler logs one line per failed record, through the standard library's log package, containing
// expirystream.NotRecordedPhrase together with the machine ID, the rule's sort key and the error. A metric filter on
// the function's log group matches the phrase, and the alarm rule_expiry_not_recorded fires on it
// (deployments/expiry_stream_alarm_test.go). Records that are recorded, already recorded or skipped log no such line.

import (
	"bytes"
	"errors"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/airbnb/rudolph/internal/expirystream"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	"github.com/airbnb/rudolph/pkg/model/rules"
	rudolphtypes "github.com/airbnb/rudolph/pkg/types"
)

func captured(t *testing.T, f func()) []string {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	f()
	return strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
}

func linesWith(lines []string, phrase string) []string {
	var out []string
	for _, l := range lines {
		if strings.Contains(l, phrase) {
			out = append(out, l)
		}
	}
	return out
}

func TestNotRecordedPhrase(t *testing.T) {
	if expirystream.NotRecordedPhrase != "rule expiry not recorded from the stream" {
		t.Errorf("NotRecordedPhrase %q, want %q: the alarm's metric filter matches it", expirystream.NotRecordedPhrase, "rule expiry not recorded from the stream")
	}
	if strings.ContainsAny(expirystream.NotRecordedPhrase, "\"\n") {
		t.Error("NotRecordedPhrase holds a quote or a newline; it is used as a quoted term in a CloudWatch Logs filter pattern")
	}
}

func TestHandle_FailedRecordLogsOneLineWithItsDetails(t *testing.T) {
	ok := ruleRow(machineID)
	failing := ruleRow(otherMac, func(r *machinerules.MachineRuleRow) {
		r.RuleType = rudolphtypes.RuleTypeBinary
		r.Identifier = binary
		r.SortKey = rules.RuleSortKeyFromTypeIdentifier(binary, rudolphtypes.RuleTypeBinary)
	})
	c := &fakeClient{fail: func(in *dynamodb.PutItemInput) error {
		if s(in.Item, "Target") == "machine:"+otherMac {
			return errors.New("injected PutItem failure")
		}
		return nil
	}}
	lines := captured(t, func() { handle(t, c, batch(ttlRemove(t, "1", ok), ttlRemove(t, "2", failing))) })
	got := linesWith(lines, expirystream.NotRecordedPhrase)
	if len(got) != 1 {
		t.Fatalf("%d lines with %q, want exactly 1 for the one failed record:\n%s", len(got), expirystream.NotRecordedPhrase, strings.Join(lines, "\n"))
	}
	for what, want := range map[string]string{"machine ID": otherMac, "rule sort key": failing.SortKey, "error": "injected PutItem failure"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("the line %q does not carry the %s %q", got[0], what, want)
		}
	}
	if strings.Contains(got[0], machineID) {
		t.Errorf("the line %q names the record that was recorded", got[0])
	}
}

func TestHandle_NoNotRecordedLineWithoutAFailure(t *testing.T) {
	recorded := ruleRow(machineID)
	permanent := ruleRow(otherMac, func(r *machinerules.MachineRuleRow) { r.ExpiresAfter = 0 })
	lines := captured(t, func() {
		handle(t, &fakeClient{}, batch(ttlRemove(t, "1", recorded), ttlRemove(t, "2", permanent)))
		exists := &fakeClient{fail: func(*dynamodb.PutItemInput) error {
			return &types.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")}
		}}
		handle(t, exists, batch(ttlRemove(t, "3", recorded)))
	})
	if got := linesWith(lines, expirystream.NotRecordedPhrase); len(got) != 0 {
		t.Errorf("lines with %q although nothing failed (a skip or an entry that exists is no failure):\n%s", expirystream.NotRecordedPhrase, strings.Join(got, "\n"))
	}
}
