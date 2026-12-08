package rules

import (
	"fmt"
	"time"

	"github.com/airbnb/rudolph/pkg/types"
)

// AuditSummary describes a rule for the audit trail, e.g. "BINARY rule ab12... BLOCKLIST"; extra is appended after a
// comma. The CLI's rule commands and the fleet job's rule.expire entries share it, so an expiry reads like the
// rule.add it follows.
func AuditSummary(ruleType types.RuleType, identifier string, policy types.Policy, extra string) string {
	typeName, err := ruleType.MarshalText()
	if err != nil {
		typeName = []byte(fmt.Sprint(ruleType))
	}
	policyName, err := policy.MarshalText()
	if err != nil {
		policyName = []byte(fmt.Sprint(policy))
	}
	summary := fmt.Sprintf("%s rule %s %s", typeName, identifier, policyName)
	if extra != "" {
		summary += ", " + extra
	}
	return summary
}

// AuditExpiryText formats when a machine rule expires for an audit record summary: plain UTC, because the summary is
// stored and read later from anywhere. The zero time is never.
func AuditExpiryText(expires time.Time) string {
	if expires.IsZero() {
		return "never"
	}
	return expires.UTC().Format(time.RFC3339)
}
