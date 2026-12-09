//go:build integration

package expirystream_test

import (
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/airbnb/rudolph/internal/expirystream"
	"github.com/airbnb/rudolph/internal/ruleexpiry"
	"github.com/airbnb/rudolph/internal/testutil/ddblocal"
	"github.com/airbnb/rudolph/pkg/model/audit"
)

func TestMain(m *testing.M) { os.Exit(ddblocal.Main(m)) }

func expireEntries(t *testing.T) []audit.Entry {
	t.Helper()
	all, err := audit.List(ddblocal.Client(t), expiry.AddDate(0, 0, -2), 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []audit.Entry
	for _, e := range all {
		if e.Action == ruleexpiry.Action {
			out = append(out, e)
		}
	}
	return out
}

// The entry lands in the trail as the fleet job's would, item for item, and a second delivery of the same record
// succeeds without a second entry.
func TestHandleIntegration_RecordsOneEntryAndReplaysQuietly(t *testing.T) {
	ddblocal.Reset(t)
	r := ruleRow(machineID)
	h := expirystream.New(ddblocal.Raw(t), ddblocal.TableName, func() time.Time { return now })
	event := batch(ttlRemove(t, "1000", r))

	for delivery := 1; delivery <= 2; delivery++ {
		resp, err := h.Handle(ctx, event)
		if err != nil {
			t.Fatalf("delivery %d: %v", delivery, err)
		}
		if len(resp.BatchItemFailures) != 0 {
			t.Errorf("delivery %d: BatchItemFailures %v, want none (an entry that exists is success)", delivery, resp.BatchItemFailures)
		}
		entries := expireEntries(t)
		if len(entries) != 1 {
			t.Fatalf("delivery %d: %d rule.expire entries, want 1", delivery, len(entries))
		}
		e := entries[0]
		if e.Actor != "system:fleet-job" || e.Target != "machine:"+machineID || !e.Time.Equal(expiry) ||
			e.Summary != "SIGNINGID rule "+signingID+" ALLOWLIST, expired 2026-11-21T04:11:11Z" {
			t.Errorf("delivery %d: entry %s %s %s %q, want system:fleet-job machine:%s dated %s", delivery, e.Time, e.Actor, e.Target, e.Summary, machineID, expiry)
		}
	}

	w, err := ruleexpiry.PutItemInput(ddblocal.TableName, machineID, r)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ddblocal.Raw(t).GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(ddblocal.TableName),
		Key:            map[string]types.AttributeValue{"PK": w.Item["PK"], "SK": w.Item["SK"]},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.Item, w.Item) {
		t.Errorf("stored item\n %#v\nis not the fleet job's entry\n %#v", out.Item, w.Item)
	}
}

// A real refusal from DynamoDB (the entry is already there) is told apart from a failure.
func TestHandleIntegration_EntryWrittenBeforeIsSuccess(t *testing.T) {
	ddblocal.Reset(t)
	r := ruleRow(machineID)
	w, err := ruleexpiry.PutItemInput(ddblocal.TableName, machineID, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ddblocal.Raw(t).PutItem(ctx, w); err != nil {
		t.Fatal(err)
	}
	resp, err := expirystream.New(ddblocal.Raw(t), ddblocal.TableName, func() time.Time { return now }).Handle(ctx, batch(ttlRemove(t, "1000", r)))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("BatchItemFailures %v, want none", resp.BatchItemFailures)
	}
	if n := len(expireEntries(t)); n != 1 {
		t.Errorf("%d rule.expire entries, want 1", n)
	}
}
