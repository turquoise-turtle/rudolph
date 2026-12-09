package deployments

// The Lambda source bucket drops its customer managed KMS key (owner decision). The bucket only holds the Lambda zips,
// built from public open-source code, so the key protected nothing secret and cost US$1 a month. The bucket now uses
// SSE-S3 (AES256), like the access-log buckets. The store key and the Firehose module's key stay as they are.
//
// Upgrade hazard: a new bucket default does not re-encrypt objects already in the bucket. Once the old key is deleted
// (Terraform schedules deletion, 30 days by default), a zip still encrypted with it cannot be read, so a later deploy
// or rollback that points a Lambda at it fails. Every source zip Terraform manages therefore declares SSE-S3 itself
// and is replaced by the upgrade (see TestSourceObjects_ReplacedUnderANewKeyName).
//
// The doc checks look for key facts only, so the wording stays the writer's.

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const lambdaSourceModule = santaAPI + "/modules/lambda/lambda-source"

// The title words of the upgrade step that drops the key; the tests find it by title, whatever its number.
var sourceKeyStepTitle = regexp.MustCompile(`(?i)Lambda source bucket[^\n]*key|key[^\n]*Lambda source bucket`)

// The step after 36 ("Rules hash outliers removed").
const sourceKeyRemovedStep = "37"

func TestSourceBucket_NoKMSKeyAndSSES3(t *testing.T) {
	files := loadTerraform(t, lambdaSourceModule)
	for _, typ := range []string{"aws_kms_key", "aws_kms_alias"} {
		for _, b := range blocks(files, "resource", typ) {
			t.Errorf("%s: %s.%s still exists; the Lambda source bucket holds only public code and needs no customer managed key (US$1 a month)", lambdaSourceModule, typ, b.Labels[1])
		}
	}
	for _, f := range files {
		if bytes.Contains(f.src, []byte("aws_kms_key.")) || bytes.Contains(f.src, []byte("aws_kms_alias.")) {
			t.Errorf("%s still refers to a KMS key or alias of the Lambda source module", f.path)
		}
	}

	encs := blocks(files, "resource", "aws_s3_bucket_server_side_encryption_configuration", "santa_api_source")
	if len(encs) != 1 {
		t.Fatalf("%s: %d encryption configurations for the Lambda source bucket (aws_s3_bucket_server_side_encryption_configuration.santa_api_source), want 1", lambdaSourceModule, len(encs))
	}
	defaults := 0
	for _, rule := range nested(encs[0], "rule") {
		for _, def := range nested(rule, "apply_server_side_encryption_by_default") {
			defaults++
			attr, ok := def.Body.Attributes["sse_algorithm"]
			if !ok {
				t.Error("the Lambda source bucket's default encryption sets no sse_algorithm, want \"AES256\" (SSE-S3)")
			} else if v, isLit := literal(attr); !isLit || v != "AES256" {
				t.Errorf("the Lambda source bucket's default encryption is %s, want \"AES256\" (SSE-S3)", strings.TrimSpace(sourceOf(t, files, attr.Expr)))
			}
			if _, ok := def.Body.Attributes["kms_master_key_id"]; ok {
				t.Error("the Lambda source bucket's default encryption still names a KMS key (kms_master_key_id)")
			}
		}
	}
	if defaults != 1 {
		t.Errorf("the Lambda source bucket's encryption configuration has %d apply_server_side_encryption_by_default blocks, want 1", defaults)
	}
}

// The DynamoDB store key and the Firehose sink's key are not part of this change.
func TestSourceBucket_StoreAndFirehoseKeysStay(t *testing.T) {
	store := loadTerraform(t, storeModule)
	keys := blocks(store, "resource", "aws_kms_key", "store_sse_key")
	if len(keys) != 1 {
		t.Fatalf("%s: aws_kms_key.store_sse_key found %d times, want once: the store key stays", storeModule, len(keys))
	}
	if !boolTrue(t, store, keys[0], "enable_key_rotation") {
		t.Error("the store key no longer has enable_key_rotation = true")
	}
	if p, ok := keys[0].Body.Attributes["policy"]; !ok || strings.TrimSpace(sourceOf(t, store, p.Expr)) != "data.aws_iam_policy_document.store_sse_permissions.json" {
		t.Error("the store key's policy is no longer data.aws_iam_policy_document.store_sse_permissions.json")
	}
	if len(blocks(store, "data", "aws_iam_policy_document", "store_sse_permissions")) != 1 {
		t.Error("the store key's policy document store_sse_permissions is gone")
	}
	aliases := blocks(store, "resource", "aws_kms_alias", "store_sse_key")
	if len(aliases) != 1 {
		t.Fatalf("%s: aws_kms_alias.store_sse_key found %d times, want once", storeModule, len(aliases))
	}
	if n, ok := aliases[0].Body.Attributes["name"]; !ok || strings.TrimSpace(sourceOf(t, store, n.Expr)) != `"alias/${var.prefix}-santa-rules-tables-sse"` {
		t.Error("the store key's alias is no longer alias/${var.prefix}-santa-rules-tables-sse")
	}
	text := allText(t, storeModule)
	for _, sid := range []string{
		"Enable IAM User Permissions",
		"Allow principals in the account to use the key",
		"Allow DynamoDB to create grants for principals in the account",
		"Allow DynamoDB to get information about the CMK",
		"Allow access for Key Administrators",
	} {
		if !strings.Contains(text, `"`+sid+`"`) {
			t.Errorf("the store key policy lost its statement %q", sid)
		}
	}

	firehose := loadTerraform(t, firehoseModule)
	fkeys := blocks(firehose, "resource", "aws_kms_key")
	if len(fkeys) != 1 {
		t.Fatalf("%s: %d aws_kms_key resources, want 1: the Firehose sink keeps its key", firehoseModule, len(fkeys))
	}
	if !boolTrue(t, firehose, fkeys[0], "enable_key_rotation") {
		t.Error("the Firehose module's key no longer has enable_key_rotation = true")
	}
	if len(blocks(firehose, "resource", "aws_kms_alias")) != 1 {
		t.Error("the Firehose module's key alias is gone")
	}
}

// isLambdaSourceBucket reports whether an aws_s3_object's bucket is the Lambda source bucket.
func isLambdaSourceBucket(src string) bool {
	src = strings.TrimSpace(src)
	return src == "local.lambda_source_bucket" ||
		strings.Contains(src, "module.lambda_source") ||
		strings.Contains(src, "var.lambda_source_s3_bucket_name")
}

func TestSourceObjects_DeclareSSES3(t *testing.T) {
	files := santaAPIModule(t)
	want := map[string]bool{"santa_api_source": false, "santa_api_authorizer_source": false, "ranker_source": false, "fleet_source": false}
	found := 0
	for _, b := range blocks(files, "resource", "aws_s3_object") {
		name := b.Labels[1]
		bucket, ok := b.Body.Attributes["bucket"]
		if !ok || !isLambdaSourceBucket(sourceOf(t, files, bucket.Expr)) {
			continue
		}
		found++
		if _, ok := want[name]; ok {
			want[name] = true
		}
		attr, ok := b.Body.Attributes["server_side_encryption"]
		if !ok {
			t.Errorf("aws_s3_object.%s does not set server_side_encryption = \"AES256\": an object uploaded under the old key stays encrypted with it, and is unreadable once the key is deleted", name)
			continue
		}
		if v, isLit := literal(attr); !isLit || v != "AES256" {
			t.Errorf("aws_s3_object.%s sets server_side_encryption = %s, want \"AES256\" (SSE-S3)", name, strings.TrimSpace(sourceOf(t, files, attr.Expr)))
		}
		if _, ok := b.Body.Attributes["kms_key_id"]; ok {
			t.Errorf("aws_s3_object.%s still names a KMS key (kms_key_id)", name)
		}
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("aws_s3_object.%s in the Lambda source bucket not found; the check is out of date", name)
		}
	}
	if found == 0 {
		t.Fatal("no aws_s3_object in the Lambda source bucket found")
	}
}

// The provider cannot re-encrypt an aws_s3_object in place: kms_key_id is computed, so an update reads the old key's
// ARN from the state and sends it with AES256, which S3 refuses. The upgrade must therefore replace each zip, and it
// does so through the object key, which forces a new resource: the names start with rudolph-lambda-, where zips
// uploaded under the old KMS key were named rudolph-source-. A key that went back to the old prefix would let an
// unchanged zip be updated in place again.
func TestSourceObjects_ReplacedUnderANewKeyName(t *testing.T) {
	files := santaAPIModule(t)
	for name, part := range map[string]string{
		"santa_api_source":            "api",
		"santa_api_authorizer_source": "authorizer",
		"ranker_source":               "ranker",
		"fleet_source":                "fleet",
	} {
		obj := oneBlock(t, files, "resource", "aws_s3_object", name)
		key := expandLocals(t, files, santaAPIDir, attrSource(t, files, obj, "key"))
		want := `"rudolph-lambda-` + part + `-${filemd5(var.lambda_` + part + `_zip)}.zip"`
		if !strings.Contains(key, want) {
			t.Errorf("aws_s3_object.%s has key %s, want %s: a new name, so the upgrade replaces the zip uploaded under the old KMS key", name, key, want)
		}
		if strings.Contains(key, "rudolph-source-") {
			t.Errorf("aws_s3_object.%s still uses the key prefix rudolph-source- of zips uploaded under the old KMS key: %s", name, key)
		}
		// Replacement must stay destroy-then-create on a key of its own, and must not be switched off.
		if lc := nested(obj, "lifecycle"); len(lc) != 0 {
			t.Errorf("aws_s3_object.%s has a lifecycle block; the upgrade relies on a plain replacement", name)
		}
	}

	// Each function follows its object's key, so the replacement repoints it.
	for _, fn := range []struct{ name, object string }{{"ranker", "ranker_source"}, {"fleet", "fleet_source"}} {
		if got := attrSource(t, files, oneBlock(t, files, "resource", "aws_lambda_function", fn.name), "s3_key"); got != "aws_s3_object."+fn.object+".key" {
			t.Errorf("aws_lambda_function.%s has s3_key = %s, want aws_s3_object.%s.key", fn.name, got, fn.object)
		}
	}
	handlers := 0
	for _, m := range blocks(files, "module") {
		got := attrSource(t, files, m, "lambda_source_key")
		if got == "" {
			continue
		}
		want := "aws_s3_object.santa_api_source.key"
		if m.Labels[0] == "rudolph_api_authorizer" {
			want = "aws_s3_object.santa_api_authorizer_source.key"
		} else {
			handlers++
		}
		if got != want {
			t.Errorf("module.%s has lambda_source_key = %s, want %s", m.Labels[0], got, want)
		}
	}
	if handlers != 6 {
		t.Errorf("%d API handler modules take aws_s3_object.santa_api_source.key, want 6; the upgrade step's counts are out of date", handlers)
	}
}

func TestDocs_CostsCountOneKMSKey(t *testing.T) {
	costs := readDoc(t, "docs/costs.md")

	bullet := regexp.MustCompile(`(?m)^\* KMS customer managed key.*$`).FindString(costs)
	if bullet == "" {
		t.Fatal("docs/costs.md has no \"* KMS customer managed key...\" item among the fixed monthly items")
	}
	if regexp.MustCompile(`(?i)\btwo\b|Lambda source bucket's key`).MatchString(bullet) {
		t.Errorf("docs/costs.md still counts two keys, the Lambda source bucket's among them:\n%s", bullet)
	}
	if !regexp.MustCompile(`(?i)\bone\b|a single|only the DynamoDB`).MatchString(bullet) {
		t.Errorf("docs/costs.md does not say the default deployment has one customer managed key (the DynamoDB tables'):\n%s", bullet)
	}

	var kmsRow string
	for _, line := range strings.Split(costs, "\n") {
		if strings.HasPrefix(line, "| ") && strings.Contains(line, "KMS customer managed key") && !strings.Contains(line, "per key") {
			kmsRow = line
		}
	}
	if kmsRow == "" {
		t.Fatal("docs/costs.md's Fixed monthly costs table has no KMS customer managed key row")
	}
	if strings.Contains(kmsRow, "Lambda source") || strings.Contains(kmsRow, "| 2.00 |") || strings.HasPrefix(kmsRow, "| 2 ") {
		t.Errorf("docs/costs.md's Fixed monthly costs row still counts two keys (US$2.00), the Lambda source bucket's among them:\n%s", kmsRow)
	}
	if !strings.HasSuffix(strings.TrimSpace(kmsRow), "| 1.00 |") {
		t.Errorf("docs/costs.md's Fixed monthly costs row for KMS does not say 1.00 (one key):\n%s", kmsRow)
	}

	fixed := regexp.MustCompile(`(?m)^\* \*\*Fixed\*\*.*$`).FindString(costs)
	if fixed == "" {
		t.Fatal("docs/costs.md has no \"* **Fixed**\" assumption")
	}
	for _, old := range []string{"10.40", "11.20", "12.50"} {
		if strings.Contains(fixed, old) {
			t.Errorf("docs/costs.md's Fixed assumption still says US$%s, which counted two KMS keys:\n%s", old, fixed)
		}
	}
	// Upgrade step 40 adds US$0.10: lambda_errors sums one more function's Errors (one alarm metric). The stream
	// function's timeouts filter writes the existing LambdaTimeouts metric, so no custom metric is added.
	for _, now := range []string{"9.50", "10.30", "11.60"} {
		if !strings.Contains(fixed, "US$"+now) {
			t.Errorf("docs/costs.md's Fixed assumption does not say US$%s (one KMS key; US$0.10 more since upgrade step 40 added the rule expiry stream function to lambda_errors):\n%s", now, fixed)
		}
	}

	script, err := os.ReadFile(filepath.Join("..", "scripts", "cost_grid.py"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^KMS_KEYS = 1\b`).Match(script) {
		t.Error("scripts/cost_grid.py does not set KMS_KEYS = 1, so the estimates still count the Lambda source bucket's key")
	}
}

// The estimate tables in costs.md are the output of scripts/cost_grid.py; with one key fewer every total drops by
// US$1, so the pasted tables must be regenerated.
func TestDocs_CostTablesMatchTheScript(t *testing.T) {
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv not installed")
	}
	cmd := exec.Command(uv, "run", "scripts/cost_grid.py")
	cmd.Dir = ".."
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("uv run scripts/cost_grid.py failed: %v", err)
	}
	costs := readDoc(t, "docs/costs.md")
	lines := map[string]bool{}
	for _, l := range strings.Split(costs, "\n") {
		lines[l] = true
	}
	inGrid := false
	rows := 0
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "| Rules | Interval |"):
			inGrid = true
		case !strings.HasPrefix(l, "|"):
			inGrid = false
		case inGrid:
			rows++
			if !lines[l] {
				t.Errorf("docs/costs.md lacks this row of scripts/cost_grid.py's estimate tables (regenerate them):\n%s", l)
			}
		}
	}
	if rows == 0 {
		t.Fatal("scripts/cost_grid.py printed no estimate table; the check is out of date")
	}
}

func TestDocs_SmokeTestExpectsOneKMSKey(t *testing.T) {
	smoke := readDoc(t, "docs/smoke-test.md")
	if strings.Contains(smoke, "rudolph-source-s3-sse") {
		t.Error("docs/smoke-test.md still expects the alias -rudolph-source-s3-sse of the Lambda source bucket's key")
	}

	kms := regexp.MustCompile(`(?m)^- \*\*KMS:\*\*.*$`).FindString(smoke)
	if kms == "" {
		t.Fatal("docs/smoke-test.md has no \"- **KMS:**\" item in the plan check")
	}
	if regexp.MustCompile(`(?i)\btwo keys\b|Lambda source bucket's key`).MatchString(kms) {
		t.Errorf("docs/smoke-test.md's KMS item still expects two keys:\n%s", kms)
	}
	if !regexp.MustCompile(`(?i)\bone key\b|\bone customer managed key\b|a single key`).MatchString(kms) || !strings.Contains(kms, "santa-rules-tables-sse") {
		t.Errorf("docs/smoke-test.md's KMS item does not expect one key, the tables' (alias ...-santa-rules-tables-sse):\n%s", kms)
	}

	s3 := regexp.MustCompile("(?m)^- \\*\\*S3:\\*\\* `prod-<org>-rudolph-source` \\(([^)]*)\\)").FindStringSubmatch(smoke)
	if s3 == nil {
		t.Fatal("docs/smoke-test.md has no \"- **S3:**\" item describing `prod-<org>-rudolph-source` (...)")
	}
	if strings.Contains(s3[1], "SSE-KMS") || !regexp.MustCompile(`SSE-S3|AES256`).MatchString(s3[1]) {
		t.Errorf("docs/smoke-test.md's S3 item does not expect the source bucket to use SSE-S3: (%s)", s3[1])
	}

	var sourceRow string
	for _, line := range strings.Split(smoke, "\n") {
		if strings.HasPrefix(line, "| Lambda source buckets") {
			sourceRow = line
		}
	}
	if sourceRow == "" {
		t.Fatal("docs/smoke-test.md's plan table has no Lambda source buckets row")
	}
	if strings.Contains(sourceRow, "KMS") {
		t.Errorf("docs/smoke-test.md's Lambda source buckets row still counts a KMS key and alias:\n%s", sourceRow)
	}
	if !strings.HasSuffix(strings.TrimSpace(sourceRow), "| 13 |") {
		t.Errorf("docs/smoke-test.md's Lambda source buckets row should count 13 resources (15 less the key and alias):\n%s", sourceRow)
	}
	if strings.Contains(smoke, "**N = 164**") || !strings.Contains(smoke, "**N = 169**") {
		t.Error("docs/smoke-test.md's first plan should count N = 169 (164 less the source bucket's key and alias, plus upgrade step 40's seven: the rule expiry stream function, log group, role, its two policies, event source mapping and its lambda_timeouts filter)")
	}

	if regexp.MustCompile(`(?i)two KMS customer managed keys`).MatchString(smoke) {
		t.Error("docs/smoke-test.md still compares the bill with two KMS customer managed keys")
	}
}

func TestDocs_UpgradeStepDropsTheSourceBucketKey(t *testing.T) {
	doc := readDoc(t, "docs/deploy.md")
	var heading, step string
	for _, p := range regexp.MustCompile(`(?m)^### `).Split(doc, -1)[1:] {
		h, b, _ := strings.Cut(p, "\n")
		if sourceKeyStepTitle.MatchString(h) {
			b, _, _ = strings.Cut(b, "\n## ")
			heading, step = strings.TrimSpace(h), b
		}
	}
	if heading == "" {
		t.Fatalf("docs/deploy.md has no upgrade step \"### %s. ...\" titled about the Lambda source bucket's key", sourceKeyRemovedStep)
	}
	if !strings.HasPrefix(heading, sourceKeyRemovedStep+". ") {
		t.Errorf("the Lambda source bucket key upgrade step is %q, want step %s (after step 36)", heading, sourceKeyRemovedStep)
	}
	if !strings.Contains(step, "make deploy") {
		t.Errorf("upgrade step %q does not say to run make deploy", heading)
	}
	checks := []struct{ what, re string }{
		{"the plan destroys the key and its alias", `(?i)(destroy|remov|delet)[^\n]*(aws_kms_key|key)[^\n]*alias|alias[^\n]*(destroy|remov|delet)`},
		{"the bucket's default encryption changes to SSE-S3", `(?i)(SSE-S3|AES256)`},
		{"the source objects are replaced (created afresh with SSE-S3)", `(?i)(aws_s3_object|source (zips?|objects?))[^\n]*replace|replace[^\n]*(aws_s3_object|source (zips?|objects?))`},
		{"every function's s3_key changes", "`s3_key`"},
		{"the key is scheduled for deletion after a waiting period, not deleted at once", `(?i)schedul[^\n]*delet|waiting period`},
		{"the deletion can be cancelled during the wait", `aws kms cancel-key-deletion`},
		{"rolling back is make deploy of the previous release", `(?i)roll(ing)? ?back[^\n]*make deploy[^\n]*previous release|previous release[^\n]*make deploy`},
		{"a rollback brings a new key back", `(?i)(new|another) key|key[^\n]*(back|again)`},
	}
	for _, c := range checks {
		if !regexp.MustCompile(c.re).MatchString(step) {
			t.Errorf("upgrade step %q does not say that %s", heading, c.what)
		}
	}
}
