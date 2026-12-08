package rules

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/airbnb/rudolph/pkg/dynamodb"
	"github.com/airbnb/rudolph/pkg/model/globalrules"
	rudolphrules "github.com/airbnb/rudolph/pkg/model/rules"
	"github.com/airbnb/rudolph/pkg/rulesfile"
)

func addRuleExportCommand() {
	var filename string
	var format string
	var ruleExportCmd = &cobra.Command{
		Use:     "export -f <file-path> [--fileformat csv|json]",
		Aliases: []string{"rules-export"},
		Short:   "Export the global rules to a CSV or JSON file",
		Long: `Export the global rules to a CSV or JSON file, in the format "rules import" reads. The format is --fileformat, or
else JSON for a file named .json and CSV otherwise. Machine rules and group rules
are not exported. The collect_allowed_events column is for information: "rules import" does not set it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if filename == "" {
				return errors.New("pass the file to write with -f <file-path>")
			}
			fileFormat, err := exportFormat(filename, format)
			if err != nil {
				return err
			}
			region, _ := cmd.Flags().GetString("region")
			table, _ := cmd.Flags().GetString("dynamodb_table")

			dynamodbClient, err := dynamodb.GetClient(table, region)
			if err != nil {
				return err
			}
			return runExport(dynamodbClient, filename, fileFormat)
		},
	}

	addFileFlags(ruleExportCmd, &filename, "The file to write the rules to; it is replaced")
	ruleExportCmd.Flags().StringVar(&format, "fileformat", "", "File format: csv or json; by default json for a .json file and csv otherwise")

	RulesCmd.AddCommand(ruleExportCmd)
}

// exportFormat returns the format to export in: format if given, else json for a .json file and csv otherwise
func exportFormat(filename, format string) (string, error) {
	if format == "" {
		if strings.EqualFold(filepath.Ext(filename), ".json") {
			return "json", nil
		}
		return "csv", nil
	}
	format = strings.ToLower(format)
	if format != "csv" && format != "json" {
		return "", fmt.Errorf("--fileformat %q: must be csv or json", format)
	}
	return format, nil
}

// addFileFlags adds -f/--filepath, and --filename, its former name, to an export or import command
func addFileFlags(cmd *cobra.Command, filename *string, usage string) {
	cmd.Flags().StringVarP(filename, "filepath", "f", "", usage)
	cmd.Flags().StringVar(filename, "filename", "", usage)
	_ = cmd.Flags().MarkDeprecated("filename", "use -f or --filepath")
}

// fileRule is a rule of an export or import file
type fileRule = rulesfile.Rule

// ruleOptions returns the optional rule fields of a file rule
func ruleOptions(r fileRule) []rudolphrules.RuleOption {
	return []rudolphrules.RuleOption{
		rudolphrules.WithCustomMessage(r.CustomMessage),
		rudolphrules.WithCustomURL(r.CustomURL),
		rudolphrules.WithEventDetailButtonLabel(r.EventDetailButtonLabel),
		rudolphrules.WithNotificationAppName(r.NotificationAppName),
		rudolphrules.WithCELExpr(r.CELExpr),
	}
}

func runExport(
	client dynamodb.QueryAPI,
	filename string,
	format string,
) (err error) {
	write := rulesfile.WriteCSV
	switch format {
	case "json":
		write = rulesfile.WriteJSON
	case "csv":
	default:
		return fmt.Errorf("unknown file format %q; must be csv or json", format)
	}

	var rules []fileRule
	fmt.Println("Querying rules from DynamoDB...")
	total, err := getRules(client, func(rule globalrules.GlobalRuleRow) error {
		rules = append(rules, fileRule{
			Identifier:             rule.Identifier,
			RuleType:               rule.RuleType,
			Policy:                 rule.Policy,
			CustomMessage:          rule.CustomMessage,
			CustomURL:              rule.CustomURL,
			EventDetailButtonLabel: rule.EventDetailButtonLabel,
			NotificationAppName:    rule.NotificationAppName,
			CELExpr:                rule.CELExpr,
			Description:            rule.Description,
			CollectAllowedEvents:   rule.CollectAllowedEvents,
		})
		return nil
	})
	if err != nil {
		return err
	}

	// Rendered before the file is touched, so a rule that cannot be written leaves an existing file as it was
	var contents bytes.Buffer
	if err := write(&contents, rules); err != nil {
		return err
	}
	if err := os.WriteFile(filename, contents.Bytes(), 0644); err != nil {
		return fmt.Errorf("failed to write file: %s: %w", filename, err)
	}

	fmt.Printf("rules discovered: %d, rules written: %d\n", total, len(rules))
	return nil
}

func getRules(client dynamodb.QueryAPI, callback func(globalrules.GlobalRuleRow) error) (total int64, err error) {
	var key *dynamodb.PrimaryKey
	for {
		rules, nextkey, inerr := globalrules.GetPaginatedGlobalRules(client, 50, key)
		if inerr != nil {
			err = fmt.Errorf("something went wrong querying global rules: %w", inerr)
			return
		}
		if len(rules) == 0 {
			break
		}

		for _, rule := range rules {
			total += 1
			err = callback(*rule)
			if err != nil {
				return
			}
		}

		if nextkey == nil {
			break
		}
		key = nextkey
	}
	return
}
