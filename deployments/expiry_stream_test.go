package deployments

// Rule expiries recorded from the store table's stream (owner approved, 2026-12-09). DynamoDB's TTL deleted an expired
// machine rule's row less than two hours after its expiry in production, before the daily fleet job could record it.
//
//   - The store table (modules/store, aws_dynamodb_table.store) has a stream, view type OLD_IMAGE (the deleted row is
//     all the function reads), and the store module outputs its ARN. The events table has none.
//   - aws_lambda_function.expiry_stream, `${var.prefix}_rudolph_expiry_stream`: the fleet job's zip (the same
//     aws_s3_object.fleet_source and local.lambda_fleet_hash, so no new zip or variable), arm64, its own log group
//     (aws_cloudwatch_log_group.expiry_stream, log_retention_in_days), environment RUDOLPH_FLEET_MODE = "expiry-stream",
//     DYNAMODB_NAME = local.dynamodb_table_name and REGION; no EVENTS_DYNAMODB_NAME, which it never uses.
//   - aws_lambda_event_source_mapping.expiry_stream on the stream: starting_position LATEST, function_response_types
//     ["ReportBatchItemFailures"], bisect_batch_on_function_error, a bounded maximum_retry_attempts (1 to 10,000; -1,
//     Lambda's default, retries a failing record until it leaves the stream), and a filter that invokes the function
//     for REMOVE records of `MachineRules#` partitions only (tests/expiry_stream.tftest.hcl decodes the pattern).
//   - Its own role, aws_iam_role.expiry_stream (path /rudolph/, assumable by Lambda only, no managed policy), allowed
//     exactly: dynamodb:DescribeStream, GetRecords and GetShardIterator (and optionally ListStreams) on the store
//     table's stream ARN only; dynamodb:PutItem on the store table with the fleet role's Audit#* conditions (LeadingKeys
//     Audit#* with its Null check, and no ExpiresAfter attribute); logs:CreateLogStream and logs:PutLogEvents on its own
//     log group. No Query, GetItem, UpdateItem, DeleteItem, Scan or BatchWriteItem, no wildcard, no KMS statement.
//   - The role is in the store key's Lambda role list (module "rule_store", kms_key_lambda_role_arns): reading an
//     encrypted stream needs the key (tableRoles in data_exposure_test.go).
//   - Its errors and timeouts are watched like the ranker's: it is in local.error_alarm_function_names (lambda_errors)
//     and its log group in local.all_log_groups (lambda_timeouts).

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclsyntax"
)

func storeModuleFiles(t *testing.T) []tfFile {
	t.Helper()
	return filesIn(loadTerraform(t, storeModule), storeModule)
}

// storeStreamOutput returns the name of the store module's output that carries the store table's stream ARN.
func storeStreamOutput(t *testing.T) string {
	t.Helper()
	files := storeModuleFiles(t)
	var names []string
	for _, o := range blocks(files, "output") {
		if strings.Contains(attrSource(t, files, o, "value"), "aws_dynamodb_table.store.stream_arn") {
			names = append(names, o.Labels[0])
		}
	}
	if len(names) != 1 {
		t.Fatalf("the store module has %d outputs of aws_dynamodb_table.store.stream_arn (%v), want 1", len(names), names)
	}
	return names[0]
}

func TestExpiryStream_StoreTableStreamsOldImages(t *testing.T) {
	files := storeModuleFiles(t)
	store := oneBlock(t, files, "resource", "aws_dynamodb_table", "store")
	if got := attrSource(t, files, store, "stream_enabled"); got != "true" {
		t.Errorf("store table stream_enabled = %q, want true", got)
	}
	if got := attrSource(t, files, store, "stream_view_type"); got != `"OLD_IMAGE"` {
		t.Errorf("store table stream_view_type = %s, want \"OLD_IMAGE\": the deleted row is all the function reads, and no more of the table should flow through the stream", got)
	}
	// The TTL attribute stays as it is: the stream records TTL's deletes, it does not replace them.
	ttl := nested(store, "ttl")
	if len(ttl) != 1 || attrSource(t, files, ttl[0], "attribute_name") != `"ExpiresAfter"` || attrSource(t, files, ttl[0], "enabled") != "true" {
		t.Error("the store table's TTL on ExpiresAfter changed")
	}
	events := oneBlock(t, files, "resource", "aws_dynamodb_table", "events")
	for _, attr := range []string{"stream_enabled", "stream_view_type"} {
		if got := attrSource(t, files, events, attr); got != "" && got != "false" {
			t.Errorf("the events table sets %s = %s; only the store table has a stream", attr, got)
		}
	}
	storeStreamOutput(t)
}

func TestExpiryStream_FunctionReusesTheFleetZip(t *testing.T) {
	module := santaAPIModule(t)
	fn := oneBlock(t, module, "resource", "aws_lambda_function", "expiry_stream")
	name := inlineLocals(t, module, attrSource(t, module, fn, "function_name"))
	if !strings.Contains(name, "var.prefix") || !strings.Contains(name, "_rudolph_expiry_stream") {
		t.Errorf("function_name %s, want ${var.prefix}_rudolph_expiry_stream", name)
	}
	for attr, want := range map[string]string{
		"role":             "aws_iam_role.expiry_stream.arn",
		"architectures":    `["arm64"]`,
		"handler":          `"bootstrap"`,
		"s3_bucket":        "aws_s3_object.fleet_source.bucket",
		"s3_key":           "aws_s3_object.fleet_source.key",
		"source_code_hash": "local.lambda_fleet_hash",
	} {
		if got := squash(attrSource(t, module, fn, attr)); got != want {
			t.Errorf("expiry stream function %s = %q, want %q", attr, got, want)
		}
	}
	if _, ok := fn.Body.Attributes["filename"]; ok {
		t.Error("the expiry stream function has a filename; it runs the fleet job's zip from the source bucket")
	}
	for _, v := range blocks(module, "variable") {
		if strings.HasPrefix(v.Labels[0], "lambda_") && strings.HasSuffix(v.Labels[0], "_zip") && strings.Contains(v.Labels[0], "expiry") {
			t.Errorf("santa_api declares %s; the function reuses lambda_fleet_zip", v.Labels[0])
		}
	}

	env := nested(fn, "environment")
	if len(env) != 1 {
		t.Fatal("the expiry stream function has no environment block")
	}
	vars := attrSource(t, module, env[0], "variables")
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`RUDOLPH_FLEET_MODE\s*=\s*"expiry-stream"`),
		regexp.MustCompile(`DYNAMODB_NAME\s*=\s*local\.dynamodb_table_name`),
		regexp.MustCompile(`REGION\s*=\s*var\.region`),
	} {
		if !want.MatchString(vars) {
			t.Errorf("the expiry stream function's environment does not set %s:\n%s", want, vars)
		}
	}
	if strings.Contains(vars, "EVENTS_DYNAMODB_NAME") {
		t.Error("the expiry stream function is given EVENTS_DYNAMODB_NAME; it never uses the events table")
	}

	if !strings.Contains(attrSource(t, module, fn, "depends_on"), "aws_cloudwatch_log_group.expiry_stream") {
		t.Error("the expiry stream function does not depend on its log group (Lambda would create one without retention)")
	}
	lg := oneBlock(t, module, "resource", "aws_cloudwatch_log_group", "expiry_stream")
	if got := attrSource(t, module, lg, "retention_in_days"); got != "var.log_retention_in_days" {
		t.Errorf("expiry stream log group retention %q, want var.log_retention_in_days", got)
	}
	if got := inlineLocals(t, module, attrSource(t, module, lg, "name")); !strings.Contains(got, "/aws/lambda/") || !strings.Contains(got, "_rudolph_expiry_stream") {
		t.Errorf("expiry stream log group name %s, want /aws/lambda/<the function's name>", got)
	}

	// The scheduled job stays the scheduled job.
	fleetFn := oneBlock(t, module, "resource", "aws_lambda_function", "fleet")
	if fv := nested(fleetFn, "environment"); len(fv) == 1 && strings.Contains(attrSource(t, module, fv[0], "variables"), "expiry-stream") {
		t.Error("the fleet function is set to the expiry-stream mode")
	}
	for _, s := range blocks(module, "resource", "aws_scheduler_schedule") {
		if strings.Contains(blockText(t, module, s), "expiry_stream") {
			t.Errorf("schedule %s invokes the expiry stream function; only its stream does", s.Labels[1])
		}
	}
}

func TestExpiryStream_EventSourceMapping(t *testing.T) {
	module := santaAPIModule(t)
	stream := "module.rule_store." + storeStreamOutput(t)
	var mappings []*hclsyntax.Block
	for _, m := range blocks(module, "resource", "aws_lambda_event_source_mapping") {
		if strings.Contains(attrSource(t, module, m, "event_source_arn"), stream) {
			mappings = append(mappings, m)
		}
	}
	if len(mappings) != 1 {
		t.Fatalf("%d event source mappings read %s, want 1", len(mappings), stream)
	}
	m := mappings[0]
	if m.Labels[1] != "expiry_stream" {
		t.Errorf("the store stream's mapping is aws_lambda_event_source_mapping.%s, want expiry_stream", m.Labels[1])
	}
	if got := attrSource(t, module, m, "event_source_arn"); got != stream {
		t.Errorf("event_source_arn = %s, want %s", got, stream)
	}
	if got := attrSource(t, module, m, "function_name"); got != "aws_lambda_function.expiry_stream.arn" && got != "aws_lambda_function.expiry_stream.function_name" {
		t.Errorf("function_name = %s, want the expiry stream function", got)
	}
	for attr, want := range map[string]string{
		"starting_position":              `"LATEST"`,
		"function_response_types":        `["ReportBatchItemFailures"]`,
		"bisect_batch_on_function_error": "true",
	} {
		if got := squash(attrSource(t, module, m, attr)); got != want {
			t.Errorf("mapping %s = %s, want %s", attr, got, want)
		}
	}
	if enabled := attrSource(t, module, m, "enabled"); enabled != "" && enabled != "true" {
		t.Errorf("mapping enabled = %s", enabled)
	}
	retries, err := strconv.Atoi(attrSource(t, module, m, "maximum_retry_attempts"))
	if err != nil || retries < 1 || retries > 10000 {
		t.Errorf("mapping maximum_retry_attempts = %q, want a number from 1 to 10000: unset (-1) retries a failing record until it leaves the stream, 0 gives up on a passing fault", attrSource(t, module, m, "maximum_retry_attempts"))
	}
	fc := nested(m, "filter_criteria")
	if len(fc) != 1 {
		t.Fatal("the mapping has no filter_criteria: every write to the store table would invoke the function")
	}
	filters := nested(fc[0], "filter")
	if len(filters) != 1 {
		t.Fatalf("the mapping has %d filters, want 1 (filters are ORed: a second one widens it)", len(filters))
	}
	pattern := attrSource(t, module, filters[0], "pattern")
	for _, want := range []string{"REMOVE", "OldImage", "MachineRules#", "prefix"} {
		if !strings.Contains(pattern, want) {
			t.Errorf("the mapping's filter pattern does not mention %s:\n%s", want, pattern)
		}
	}
}

// streamStatement is one statement of the expiry stream role's policies, reduced to what least privilege is about.
type streamStatement struct {
	actions    []string
	resources  string
	conditions []string // "test variable values", sorted
}

func streamConditions(t *testing.T, files []tfFile, st *hclsyntax.Block) []string {
	t.Helper()
	var out []string
	for _, c := range nested(st, "condition") {
		test, _ := literal(c.Body.Attributes["test"])
		variable, _ := literal(c.Body.Attributes["variable"])
		out = append(out, test+" "+variable+" "+squash(attrSource(t, files, c, "values")))
	}
	sort.Strings(out)
	return out
}

func streamActionsOf(t *testing.T, files []tfFile, st *hclsyntax.Block) []string {
	t.Helper()
	var names []string
	for _, a := range regexp.MustCompile(`"([A-Za-z0-9]+:[A-Za-z*]+)"`).FindAllStringSubmatch(attrSource(t, files, st, "actions"), -1) {
		names = append(names, a[1])
	}
	sort.Strings(names)
	return names
}

// streamRoleDocs returns the policy documents attached to aws_iam_role.<role> through aws_iam_role_policy, and complains
// about managed policies.
func streamRoleDocs(t *testing.T, module []tfFile, role string) []*hclsyntax.Block {
	t.Helper()
	var docs []*hclsyntax.Block
	for _, rp := range blocks(module, "resource", "aws_iam_role_policy") {
		if !strings.Contains(attrSource(t, module, rp, "role"), "aws_iam_role."+role+".") {
			continue
		}
		pol := attrSource(t, module, rp, "policy")
		for _, d := range blocks(module, "data", "aws_iam_policy_document") {
			if strings.Contains(pol, "data.aws_iam_policy_document."+d.Labels[1]+".") {
				docs = append(docs, d)
			}
		}
	}
	for _, typ := range []string{"aws_iam_role_policy_attachment", "aws_iam_policy_attachment", "aws_iam_role_policy_attachments_exclusive"} {
		for _, a := range blocks(module, "resource", typ) {
			if strings.Contains(blockText(t, module, a), "aws_iam_role."+role+".") {
				t.Errorf("%s.%s attaches a managed policy to aws_iam_role.%s", typ, a.Labels[1], role)
			}
		}
	}
	return docs
}

func TestExpiryStream_RoleIsLeastPrivilege(t *testing.T) {
	module := santaAPIModule(t)
	stream := "module.rule_store." + storeStreamOutput(t)

	role := oneBlock(t, module, "resource", "aws_iam_role", "expiry_stream")
	if got := attrSource(t, module, role, "path"); got != `"/rudolph/"` {
		t.Errorf("expiry stream role path %s, want \"/rudolph/\"", got)
	}
	if _, ok := role.Body.Attributes["managed_policy_arns"]; ok {
		t.Error("the expiry stream role has managed_policy_arns")
	}
	trust := regexp.MustCompile(`data\.aws_iam_policy_document\.([A-Za-z0-9_]+)\.json`).FindStringSubmatch(attrSource(t, module, role, "assume_role_policy"))
	if trust == nil {
		t.Fatal("the expiry stream role's assume_role_policy is not a policy document")
	}
	if got := squash(blockText(t, module, oneBlock(t, module, "data", "aws_iam_policy_document", trust[1]))); !strings.Contains(got, `"lambda.amazonaws.com"`) || strings.Count(got, "amazonaws.com") != 1 {
		t.Errorf("the expiry stream role must be assumable by Lambda only:\n%s", got)
	}

	docs := streamRoleDocs(t, module, "expiry_stream")
	if len(docs) == 0 {
		t.Fatal("no policy document is attached to aws_iam_role.expiry_stream")
	}

	// The fleet role's Audit#* statement: the stream function puts the same entries, under the same conditions.
	var fleetAudit []string
	for _, doc := range streamRoleDocs(t, module, "fleet") {
		for _, st := range statementsOf(doc) {
			if strings.Join(streamActionsOf(t, module, st), ",") == "dynamodb:PutItem" && strings.Contains(blockText(t, module, st), "Audit#*") {
				fleetAudit = streamConditions(t, module, st)
			}
		}
	}
	wantAudit := []string{
		`ForAllValues:StringLike dynamodb:LeadingKeys ["Audit#*"]`,
		`ForAllValues:StringNotEquals dynamodb:Attributes ["ExpiresAfter"]`,
		`Null dynamodb:LeadingKeys ["false"]`,
	}

	streamActions := map[string]bool{}
	var logs, put bool
	for _, doc := range docs {
		for _, st := range statementsOf(doc) {
			text := squash(blockText(t, module, st))
			if a, ok := st.Body.Attributes["effect"]; ok {
				if effect, _ := literal(a); effect != "Allow" {
					continue
				}
			}
			if _, ok := st.Body.Attributes["not_actions"]; ok {
				t.Errorf("an expiry stream statement uses not_actions: %s", text)
			}
			if _, ok := st.Body.Attributes["not_resources"]; ok {
				t.Errorf("an expiry stream statement uses not_resources: %s", text)
			}
			actions := streamActionsOf(t, module, st)
			resources := squash(attrSource(t, module, st, "resources"))
			if strings.Contains(resources, `"*"`) {
				t.Errorf("an expiry stream statement has a wildcard resource: %s", text)
			}
			for _, a := range actions {
				if strings.Contains(a, "*") {
					t.Errorf("the expiry stream role may %s", a)
				}
			}
			joined := strings.Join(actions, ",")
			conds := streamConditions(t, module, st)
			switch {
			case strings.HasPrefix(joined, "logs:"):
				if joined != "logs:CreateLogStream,logs:PutLogEvents" || !strings.Contains(resources, "aws_cloudwatch_log_group.expiry_stream.arn") || strings.Count(resources, ",") > 1 {
					t.Errorf("expiry stream logs statement %v on %s, want CreateLogStream and PutLogEvents on its own log group", actions, resources)
				}
				logs = true
			case joined == "dynamodb:PutItem":
				if compact := strings.ReplaceAll(strings.ReplaceAll(resources, " ", ""), ",]", "]"); compact != "[module.rule_store.dynamodb_table_arn]" {
					t.Errorf("expiry stream PutItem on %s, want the store table only", resources)
				}
				if strings.Join(conds, " | ") != strings.Join(wantAudit, " | ") {
					t.Errorf("expiry stream PutItem conditions:\n %v\nwant exactly\n %v", conds, wantAudit)
				}
				if fleetAudit != nil && strings.Join(conds, " | ") != strings.Join(fleetAudit, " | ") {
					t.Errorf("expiry stream PutItem conditions %v differ from the fleet role's Audit#* statement %v", conds, fleetAudit)
				}
				put = true
			default:
				for _, a := range actions {
					switch a {
					case "dynamodb:DescribeStream", "dynamodb:GetRecords", "dynamodb:GetShardIterator", "dynamodb:ListStreams":
						streamActions[a] = true
					default:
						t.Errorf("the expiry stream role may %s (statement %s); it reads the stream and puts audit entries, nothing else", a, text)
					}
				}
				if !strings.Contains(resources, stream) || strings.Count(resources, "module.") != 1 || strings.Contains(resources, "aws_") {
					t.Errorf("expiry stream read statement on %s, want the store table's stream only (%s)", resources, stream)
				}
				if len(conds) != 0 {
					t.Errorf("expiry stream read statement has conditions %v", conds)
				}
			}
		}
	}
	for _, a := range []string{"dynamodb:DescribeStream", "dynamodb:GetRecords", "dynamodb:GetShardIterator"} {
		if !streamActions[a] {
			t.Errorf("the expiry stream role may not %s on the store table's stream; Lambda needs it to read the stream", a)
		}
	}
	if !logs {
		t.Error("the expiry stream role may not write to its log group")
	}
	if !put {
		t.Error("the expiry stream role has no PutItem statement for the audit trail")
	}
}

func TestExpiryStream_RoleMayUseTheStoreKey(t *testing.T) {
	module := santaAPIModule(t)
	call := oneBlock(t, module, "module", "rule_store")
	roles := attrSource(t, module, call, "kms_key_lambda_role_arns")
	if !strings.Contains(inlineLocals(t, module, roles), "aws_iam_role.expiry_stream.arn") {
		t.Errorf("module \"rule_store\" kms_key_lambda_role_arns does not list aws_iam_role.expiry_stream.arn: with store_kms_key_user_arns set, the function could not read the encrypted stream\n%s", roles)
	}
}

func TestExpiryStream_ErrorsAndTimeoutsAreAlarmed(t *testing.T) {
	module := santaAPIModule(t)
	local := func(name string) string {
		for _, l := range blocks(module, "locals") {
			if a, ok := l.Body.Attributes[name]; ok {
				return sourceOf(t, module, a.Expr)
			}
		}
		t.Fatalf("no local.%s", name)
		return ""
	}
	if !strings.Contains(local("error_alarm_function_names"), "aws_lambda_function.expiry_stream.function_name") {
		t.Error("local.error_alarm_function_names does not include the expiry stream function: lambda_errors would not see it fail")
	}
	if !strings.Contains(local("all_log_groups"), "aws_cloudwatch_log_group.expiry_stream.name") {
		t.Error("local.all_log_groups does not include the expiry stream function's log group: lambda_timeouts would not see it time out")
	}
}
