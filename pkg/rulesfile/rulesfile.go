// Package rulesfile is the file format of `rudolph rules export` and `rudolph rules import`: the global rules as CSV
// or JSON. It is a public package so that other programs (rudolph-web's download) write the same bytes the CLI does
// rather than a copy of the format that could drift.
package rulesfile

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/airbnb/rudolph/pkg/types"
)

// Rule is one rule of a file. The field order is the order of the JSON keys, which files already written depend on.
type Rule struct {
	RuleType               types.RuleType `json:"type"`
	Policy                 types.Policy   `json:"policy"`
	Identifier             string         `json:"identifier"`
	CustomMessage          string         `json:"custom_msg,omitempty"`
	CustomURL              string         `json:"custom_url,omitempty"`
	EventDetailButtonLabel string         `json:"event_detail_button_label,omitempty"`
	NotificationAppName    string         `json:"notification_app_name,omitempty"`
	CELExpr                string         `json:"cel_expr,omitempty"`
	Description            string         `json:"description"`
	// CollectAllowedEvents is written for information. ReadCSV leaves it false, and an import does not set it.
	CollectAllowedEvents bool `json:"collect_allowed_events,omitempty"`
}

// Columns is the CSV header WriteCSV writes. ReadCSV accepts the columns in any order, needs only the first three, and
// ignores collect_allowed_events.
var Columns = []string{
	"identifier",
	"type",
	"policy",
	"custom_msg",
	"custom_url",
	"event_detail_button_label",
	"notification_app_name",
	"cel_expr",
	"description",
	"collect_allowed_events",
}

var requiredColumns = Columns[:3]

// WriteCSV writes the header and one record per rule. A rule whose type or policy has no name is an error, since a
// file holding it could not be imported; what was written before it stays written.
func WriteCSV(w io.Writer, rules []Rule) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(Columns); err != nil {
		return fmt.Errorf("could not write csv header: %w", err)
	}
	for _, rule := range rules {
		ruleType, err := rule.RuleType.MarshalText()
		if err != nil {
			return err
		}
		policy, err := rule.Policy.MarshalText()
		if err != nil {
			return err
		}
		err = cw.Write([]string{
			rule.Identifier,
			string(ruleType),
			string(policy),
			rule.CustomMessage,
			rule.CustomURL,
			rule.EventDetailButtonLabel,
			rule.NotificationAppName,
			rule.CELExpr,
			rule.Description,
			strconv.FormatBool(rule.CollectAllowedEvents),
		})
		if err != nil {
			return fmt.Errorf("could not write csv line: %w", err)
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return fmt.Errorf("could not write csv: %w", err)
	}
	return nil
}

// WriteJSON writes the rules as an indented JSON array with no trailing newline, and `null` for no rules: the bytes
// the CLI has always written, which ReadJSON reads back as no rules.
func WriteJSON(w io.Writer, rules []Rule) error {
	data, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// ReadJSON reads a file WriteJSON wrote. Unlike ReadCSV it is all or nothing: one rule with an unknown type or policy
// fails the file.
func ReadJSON(r io.Reader) ([]Rule, error) {
	contents, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var rules []Rule
	if err := json.Unmarshal(contents, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// ReadCSV reads a CSV file with a header row. A record that is not a rule (unknown type or policy, wrong number of
// fields) is returned in recordErrs, numbered from 1 after the header, and the other records are still read. err is
// for a file that cannot be read as rules at all: no header, a required column missing, or CSV the parser cannot
// recover from; the rules read before that point are discarded.
func ReadCSV(r io.Reader) (rules []Rule, recordErrs []error, err error) {
	reader := csv.NewReader(r)
	header, err := reader.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil, errors.New("no csv header")
		}
		return nil, nil, fmt.Errorf("failed to read csv header: %w", err)
	}
	column := make(map[string]int, len(header))
	for i, name := range header {
		column[name] = i
	}
	for _, name := range requiredColumns {
		if _, ok := column[name]; !ok {
			return nil, nil, fmt.Errorf("no %s column", name)
		}
	}

	for record := 1; ; record++ {
		line, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return rules, recordErrs, nil
		}
		if errors.Is(err, csv.ErrFieldCount) {
			// The parser is still in step after a record of the wrong length, so only this record is lost
			recordErrs = append(recordErrs, fmt.Errorf("record %d: %d fields, the header has %d", record, len(line), len(header)))
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("record %d: %w", record, err)
		}
		rule, err := parseRecord(line, column)
		if err != nil {
			recordErrs = append(recordErrs, fmt.Errorf("record %d: %w", record, err))
			continue
		}
		rules = append(rules, rule)
	}
}

func parseRecord(line []string, column map[string]int) (rule Rule, err error) {
	// Optional columns default to empty
	field := func(name string) string {
		i, ok := column[name]
		if !ok {
			return ""
		}
		return line[i]
	}
	if err = rule.RuleType.UnmarshalText([]byte(field("type"))); err != nil {
		return Rule{}, fmt.Errorf("invalid rule type: %w", err)
	}
	if err = rule.Policy.UnmarshalText([]byte(field("policy"))); err != nil {
		return Rule{}, fmt.Errorf("invalid policy: %w", err)
	}
	rule.Identifier = field("identifier")
	rule.Description = field("description")
	rule.CustomMessage = field("custom_msg")
	rule.CustomURL = field("custom_url")
	rule.EventDetailButtonLabel = field("event_detail_button_label")
	rule.NotificationAppName = field("notification_app_name")
	rule.CELExpr = field("cel_expr")
	return rule, nil
}
