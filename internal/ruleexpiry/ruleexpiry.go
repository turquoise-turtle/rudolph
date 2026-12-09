// Package ruleexpiry decides which machine rules have expired and builds the audit entry that records an expiry. A
// machine rule's expiry is no write: ruledownload stops serving the rule (machinerules.MachineRuleRow.AppliesAt) and
// DynamoDB's TTL deletes the row, so something has to notice. Two writers do: the rule expiry stream function
// (internal/expirystream), when TTL deletes the row, and the daily fleet job (internal/fleet), from the rows it still
// finds. Both must put the very same item under the very same key, so that the conditional put refuses whichever
// comes second and the trail holds one entry. That is why the predicate and the entry live here and nowhere else.
package ruleexpiry

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/airbnb/rudolph/pkg/model/audit"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	"github.com/airbnb/rudolph/pkg/model/rules"
	rudolphtypes "github.com/airbnb/rudolph/pkg/types"
)

const (
	// Actor is the actor of an expiry's audit entry. It names the fleet job for both writers: the entry must be the
	// same whoever writes it, and the web view and the docs already know this actor.
	Actor = "system:fleet-job"
	// Action is the action of an entry recording that a machine rule expired.
	Action = "rule.expire"
)

// Expired reports whether the rule had run out at now. A row marked for removal did not: an admin removed it, and that
// was recorded when it happened.
func Expired(row machinerules.MachineRuleRow, now time.Time) bool {
	if row.ExpiresAfter <= 0 || row.DeleteOnNextSync || row.Policy == rudolphtypes.RulePolicyRemove {
		return false
	}
	return row.ExpiresAfter <= now.Unix()
}

// PutItemInput is the conditional put of the entry for one expired rule of the Mac machineID. The entry is dated at
// the expiry, so it sits in the trail where the rule ran out, between the Mac's other entries, not where a writer
// happened to notice. The caller must tell a refusal because the entry exists (ConditionalCheckFailedException) from
// a failure.
func PutItemInput(table, machineID string, row machinerules.MachineRuleRow) (*dynamodb.PutItemInput, error) {
	if row.ExpiresAfter <= 0 {
		return nil, errors.New("the rule has no expiry to date an audit entry at")
	}
	at := time.Unix(row.ExpiresAfter, 0).UTC()
	return audit.PutItemInputAt(table, audit.Entry{
		Actor:   Actor,
		Action:  Action,
		Target:  "machine:" + machineID,
		Summary: rules.AuditSummary(row.RuleType, row.Identifier, row.Policy, "expired "+rules.AuditExpiryText(at)),
	}, at, keySuffix(machineID, row.SortKey, row.ExpiresAfter))
}

// keySuffix is the part of the entry's sort key after the time. It is derived from what expired, not random, so
// every writer that sees the same expiry puts the same key and the conditional put keeps the first. A rule given a
// new expiry, or replaced by a rule that expires at another time, gets another key. Two different expiries share a
// key only if they fall in the same second and agree in 48 bits of a SHA-256; the second would then go unrecorded.
// The derivation must never change: entries already in the trail would stop refusing a second put.
func keySuffix(machineID, ruleSortKey string, expiresAfter int64) string {
	h := sha256.New()
	// Lengths keep the fields apart, whatever characters an identifier holds.
	fmt.Fprintf(h, "%d:%s%d:%s%d", len(machineID), machineID, len(ruleSortKey), ruleSortKey, expiresAfter)
	return hex.EncodeToString(h.Sum(nil)[:6])
}
