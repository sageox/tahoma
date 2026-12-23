package tahoma

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testGrantRole = "arn:aws:iam::234567890123:role/tahoma-coworker"
	prodGrantRole = "arn:aws:iam::345678901234:role/tahoma-coworker"
)

var putDrops = AWSGrant{Statements: []map[string]any{{"Effect": "Allow", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::drops/*"}}}

func TestAWSGrantsAreChecked(t *testing.T) {
	t.Parallel()
	read := AWSGrant{Policies: []string{"ReadOnlyAccess", "job-function/ViewOnlyAccess", "arn:aws:iam::234567890123:policy/team-read"}}
	ok := Config{Harness: "script", Sandbox: "local", AWS: map[string]AWSGrant{"test": read, "prod": putDrops}}
	if err := validate(ok); err != nil {
		t.Fatalf("valid grants refused: %v", err)
	}
	for _, c := range []struct {
		name string
		set  func(*Config)
		want string
	}{
		{"an empty grant, which would get every permission of the role", func(c *Config) { c.AWS["test"] = AWSGrant{} }, "needs policies"},
		{"eleven policies", func(c *Config) { c.AWS["test"] = AWSGrant{Policies: slices.Repeat([]string{"ReadOnlyAccess"}, 11)} }, "at most 10"},
		{"a role's ARN as a policy", func(c *Config) { c.AWS["test"] = AWSGrant{Policies: []string{"arn:aws:iam::234567890123:role/admin"}} }, "managed policy"},
		{"a policy name with a space", func(c *Config) { c.AWS["test"] = AWSGrant{Policies: []string{"ReadOnly Access"}} }, "managed policy"},
		{"statements longer than STS takes", func(c *Config) {
			c.AWS["test"] = AWSGrant{Statements: slices.Repeat(putDrops.Statements, 30)}
		}, "2,048"},
		{"an account name with capitals", func(c *Config) { c.AWS["Prod"] = read }, "account name"},
		{"grants beside an alert's role", func(c *Config) { c.AWSRole, c.MaxRuns = testAWSRole, 1 }, "aws_role"},
		{"grants on a machine, whose commands are stored", func(c *Config) { c.Sandbox, c.Image = "machine", "laptop" }, "must not be stored"},
	} {
		cfg := ok
		cfg.AWS = maps.Clone(ok.AWS)
		c.set(&cfg)
		if err := validate(cfg); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one naming %s", c.name, err, c.want)
		}
	}
	s := &Server{Set: Settings{AWSAccounts: map[string]string{"test": testGrantRole}}}
	if err := s.checkAWSAccounts(ok); err == nil || !strings.Contains(err.Error(), `"prod"`) || !strings.Contains(err.Error(), "its accounts: test") {
		t.Fatalf("a grant for an account Tahoma has no role in: %v", err)
	}
}

// A coworker with aws grants starts every turn pointed at its credentials file and told
// its accounts, and the file is gone once the turn ends. aws_credentials writes one
// profile per account, each made with the account's grant as the session policy, and
// never answers with a credential. Tahoma reads every account, and gives grants in
// chat, confirmed on a link.
func TestAWSGrants(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.AWSAccounts = map[string]string{"test": testGrantRole, "prod": prodGrantRole}
		s.AWSRegion = "eu-west-1"
		s.HostEnv = map[string]string{"AWS_SHARED_CREDENTIALS_FILE": "", "AWS_REGION": "", "AWS_DEFAULT_REGION": "", "AWS_PROFILE": ""}
	})
	type call struct {
		role, session string
		p             sessionPolicy
	}
	var (
		mu    sync.Mutex
		calls []call
	)
	assumed := func() []call {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	expires := time.Now().Add(time.Hour)
	r.srv.assumeRole = func(_ context.Context, role, session string, p sessionPolicy) (awsCredential, error) {
		mu.Lock()
		calls = append(calls, call{role, session, p})
		mu.Unlock()
		if role == prodGrantRole && strings.HasPrefix(session, "tahoma-robin-") {
			return awsCredential{}, errors.New("AccessDenied: not authorized to perform sts:AssumeRole")
		}
		return awsCredential{KeyID: testAWSKey, Secret: testAWSSecret, Token: testAWSToken, Expires: expires}, nil
	}
	grants := map[string]AWSGrant{"test": awsRead, "prod": putDrops}

	// A turn: the script writes the file as aws_credentials would.
	r.coworker("Wren", Config{Args: []string{emit + `mkdir -p "$(dirname "$AWS_SHARED_CREDENTIALS_FILE")" && echo x > "$AWS_SHARED_CREDENTIALS_FILE"
printf '{"type":"result","subtype":"success","session_id":"%s","result":"file=%s region=%s | %s"}\n' "$sid" "$AWS_SHARED_CREDENTIALS_FILE" "${AWS_REGION:-none}" "$(printf %s "$1" | tr -d '"\\\n')"
`}, AWS: grants})
	_, id := r.chat("wren", "how big is the drops bucket?")
	got := r.wait(id, "succeeded")
	sb, err := r.srv.runSandbox(context.Background(), got)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sb.Home(), "runs", itoa(id), awsCredentialsName)
	if !strings.HasPrefix(got.Result, "file="+file+" region=eu-west-1 | ") ||
		!strings.Contains(got.Result, "You have AWS access in the accounts prod ({Action:s3:PutObject,Effect:Allow,Resource:arn:aws:s3:::drops/*}), test (ReadOnlyAccess, job-function/ViewOnlyAccess)") ||
		!strings.Contains(got.Result, "(region eu-west-1)") {
		t.Fatalf("turn: %s", got.Result)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the credentials file outlived its turn: %v", err)
	}
	if c := assumed(); len(c) != 0 {
		t.Fatalf("a turn that never called aws_credentials got credentials: %+v", c)
	}

	run := r.parkedRun("wren", "schedule", "schedule")
	sched := r.srv.S.testSchedule(t, "wren", "turn", "check", "", "U1")
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET schedule_id=? WHERE id=?`, sched, run); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.toolNames(run), "aws_credentials") {
		t.Fatal("aws_credentials is not offered")
	}
	out, isErr := r.callTool(run, "aws_credentials", nil)
	if isErr || !strings.Contains(out, "profiles prod, test are in $AWS_SHARED_CREDENTIALS_FILE until "+expires.UTC().Format("15:04 UTC")) {
		t.Fatalf("answer: %s", out)
	}
	// The run's tools scan for these credentials from here on: a status card is shown on
	// the dashboard, and the secret key has no shape the leak scan would know it by.
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "stuck", "headline": "AWS refuses " + testAWSSecret}); !isErr || !strings.Contains(out, "contains a credential") {
		t.Fatalf("a status card with a credential aws_credentials wrote: %s", out)
	}
	if x, _ := r.srv.S.Run(run); x.Flagged != "AWS_SECRET_ACCESS_KEY" {
		t.Fatalf("the turn that put it there is flagged %q", x.Flagged)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run)
	session := fmt.Sprintf("tahoma-wren-run-%d", run)
	want := []call{
		{prodGrantRole, session, putDrops.policy()},
		{testGrantRole, session, sessionPolicy{ARNs: []string{"arn:aws:iam::aws:policy/ReadOnlyAccess", "arn:aws:iam::aws:policy/job-function/ViewOnlyAccess"}}},
	}
	if c := assumed(); !reflect.DeepEqual(c, want) || !strings.Contains(want[0].p.Inline, `"Action":"s3:PutObject"`) {
		t.Fatalf("AssumeRole calls = %+v, want %+v", c, want)
	}
	file = filepath.Join(sb.Home(), "runs", itoa(run), awsCredentialsName)
	profile := fmt.Sprintf("aws_access_key_id = %s\naws_secret_access_key = %s\naws_session_token = %s\n", testAWSKey, testAWSSecret, testAWSToken)
	if b, err := os.ReadFile(file); err != nil || string(b) != "[prod]\n"+profile+"\n[test]\n"+profile+"\n" {
		t.Fatalf("file %s: %q, %v", file, b, err)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	var audit string
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'wren' AND action = 'aws-credentials'`).Scan(&audit)
	for _, v := range []string{testAWSKey, testAWSSecret, testAWSToken} {
		if strings.Contains(out, v) || strings.Contains(audit, v) {
			t.Fatalf("a credential is in the answer or the audit log: %s | %s", out, audit)
		}
	}
	if audit != fmt.Sprintf("run %d: prod, test until %s", run, expires.UTC().Format(time.RFC3339)) {
		t.Fatalf("audit: %q", audit)
	}

	// An account whose role refuses is left out, and named.
	r.coworker("Robin", Config{AWS: grants})
	out, isErr = r.callTool(r.parkedRun("robin", "human", "U1"), "aws_credentials", nil)
	if isErr || !strings.Contains(out, "profiles test are in") || !strings.Contains(out, "None for prod: AccessDenied") {
		t.Fatalf("answer with one account refused: %s", out)
	}
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'robin' AND action = 'aws-credentials'`).Scan(&audit)
	if !strings.Contains(audit, "test until ") || !strings.Contains(audit, "; none for prod: AccessDenied") {
		t.Fatalf("audit of a call with one account refused: %q", audit)
	}

	// A coworker without a grant is refused.
	r.coworker("Jay", Config{})
	if out, isErr := r.callTool(r.parkedRun("jay", "human", "U1"), "aws_credentials", nil); !isErr || !strings.Contains(out, "no AWS access") {
		t.Fatalf("a coworker without grants: %v %s", isErr, out)
	}
	audit = ""
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'jay' AND action = 'aws-credentials-failed'`).Scan(&audit)
	if !strings.Contains(audit, "no AWS access") {
		t.Fatalf("a call that got no credentials is not audited: %q", audit)
	}

	// Tahoma reads every account Tahoma has a role in.
	if err := r.srv.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	root, _ := r.srv.S.Coworker("tahoma")
	if cfg, _ := r.srv.S.Config("tahoma", root.Revision); !reflect.DeepEqual(cfg.AWS, map[string]AWSGrant{"test": awsRead, "prod": awsRead}) {
		t.Fatalf("Tahoma's grants: %+v", cfg.AWS)
	}

	// Every coworker but Tahoma is told the accounts and how to ask for one.
	if ins := r.srv.instructions(Run{Coworker: "jay", Revision: 1}, Conversation{}, Config{}); !strings.Contains(ins, "AWS accounts prod, test. When a person asks for AWS access") {
		t.Fatalf("a coworker's instructions don't name the AWS accounts: %s", ins)
	}
	if ins := r.srv.instructions(Run{Coworker: "tahoma", Revision: 1}, Conversation{}, Config{}); strings.Contains(ins, "AWS accounts") {
		t.Fatal("Tahoma, whose grants are set in code, is told to ask for its own")
	}
	if ins := r.srv.instructions(Run{Coworker: "jay", Revision: 1}, Conversation{}, Config{AWSRole: testAWSRole}); strings.Contains(ins, "AWS accounts") {
		t.Fatal("a coworker with an aws_role, which validate refuses grants beside, is told to ask for one")
	}
	// Even when Tahoma has a -secrets account, no SageOx-specific guidance is added
	// unless TAHOMA_INSTRUCTIONS sets it; grantAccess still covers generic AWS profiles
	// and uses AWSRegion only when configured.
	if ins := r.srv.instructions(Run{Coworker: "jay", Revision: 1}, Conversation{}, Config{}); strings.Contains(ins, "-secrets") {
		t.Fatal("a coworker is told about -secrets accounts tahoma doesn't have")
	}
	withRegion := &Server{S: r.srv.S, Set: Settings{AWSRegion: "eu-west-1"}}
	if env, note := withRegion.grantAccess(Run{ID: 7}, Config{AWS: map[string]AWSGrant{"prod": awsRead, "test-secrets": awsRead}}, "/h"); env["AWS_REGION"] != "eu-west-1" ||
		!strings.Contains(note, "There is no default profile (region eu-west-1): pass --profile <account> to aws commands, and set AWS_PROFILE=<account> for any other tool that uses AWS.") ||
		strings.Contains(note, "infra-plan") || strings.Contains(note, "sageox") {
		t.Fatalf("grantAccess with region: env=%v note=%s", env, note)
	}
	noRegion := &Server{S: r.srv.S}
	if env, note := noRegion.grantAccess(Run{ID: 7}, Config{AWS: map[string]AWSGrant{"prod": awsRead, "test-secrets": awsRead}}, "/h"); env["AWS_REGION"] != "" ||
		!strings.Contains(note, "There is no default profile: pass --profile <account> to aws commands, and set AWS_PROFILE=<account> for any other tool that uses AWS.") ||
		strings.Contains(note, "region") {
		t.Fatalf("grantAccess without region: env=%v note=%s", env, note)
	}

	// Tahoma changes a coworker's grants an account at a time, once the asker confirms.
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err) // the confirmation link goes to UBOSS by Slack DM
	}
	boss := r.parkedRun("tahoma", "human", "UBOSS")
	read := map[string]any{"policies": []string{"ReadOnlyAccess"}}
	if out, isErr := r.callTool(boss, "update_coworker", map[string]any{"name": "jay", "aws": map[string]any{"staging": read}, "note": "x"}); !isErr || !strings.Contains(out, `no AWS account named "staging"`) {
		t.Fatalf("a grant for an account Tahoma has no role in: %v %s", isErr, out)
	}
	for i, aws := range []map[string]any{{"prod": read, "test": read}, {"test": map[string]any{}}} {
		if out, isErr := r.callTool(boss, "update_coworker", map[string]any{"name": "jay", "aws": aws, "note": "x"}); isErr || !strings.Contains(out, "confirm") {
			t.Fatalf("change %d: %v %s", i, isErr, out)
		}
		if page := r.confirm(boss); !strings.Contains(page, fmt.Sprintf("Saved Jay revision %d", i+2)) {
			t.Fatalf("confirm %d: %s", i, page)
		}
	}
	jay, _ := r.srv.S.Coworker("jay")
	if cfg, _ := r.srv.S.Config("jay", jay.Revision); !reflect.DeepEqual(cfg.AWS, map[string]AWSGrant{"prod": {Policies: []string{"ReadOnlyAccess"}}}) {
		t.Fatalf("Jay's grants: %+v", cfg.AWS)
	}
	if out, _ := r.callTool(boss, "list_coworkers", nil); !strings.Contains(out, "(id jay, r3, script on local, slack: -, aws: prod (ReadOnlyAccess))") {
		t.Fatalf("list_coworkers does not show Jay's grant: %s", out)
	}
}

func TestAWSScheduledContinuation(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.AWSAccounts = map[string]string{"test": testGrantRole}
	})
	r.coworker("Finch", Config{Repos: []string{"example/web", "example/api"}, AWS: map[string]AWSGrant{"test": awsRead}})
	s := r.srv
	var calls int
	s.assumeRole = func(context.Context, string, string, sessionPolicy) (awsCredential, error) {
		calls++
		return awsCredential{KeyID: testAWSKey, Secret: testAWSSecret, Token: testAWSToken, Expires: time.Now().Add(time.Hour)}, nil
	}
	id := s.S.testSchedule(t, "finch", "turn", "check", "", "U1")
	if got := s.testFire(t, "schedule", id, now()); got.Result != "queued" {
		t.Fatalf("schedule delivery: %v", got)
	}
	first, _, err := s.S.Claim(s.Boot, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out, failed := r.callTool(first.ID, "work_in", map[string]any{"repo": "api"}); failed {
		t.Fatal(out)
	}
	r.finishParked(first.ID)
	next, _, err := s.S.Claim(s.Boot, 1)
	if err != nil || next.Continues != first.ID || next.ScheduleID != 0 || next.TriggerKind != "schedule" {
		t.Fatalf("expected a scheduled continuation of run %d: %v", first.ID, err)
	}
	if _, err := s.awsCredentials(t.Context(), next); err != nil || calls != 1 {
		t.Fatalf("active schedule: %v, AssumeRole calls %d", err, calls)
	}
	for _, op := range []string{"disable", "delete"} {
		if _, _, err := s.changeOwned(t.Context(), id, op, "finch", "U1", false, false, dashboardGrantEditor{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.awsCredentials(t.Context(), next); err == nil || !strings.Contains(err.Error(), "active schedule") || calls != 1 {
			t.Fatalf("after %s: %v, AssumeRole calls %d", op, err, calls)
		}
	}
}

func TestLoadAWSConfigRegionBehavior(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing-creds"))
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")

	cfg, err := loadAWSConfig(context.Background(), "")
	if err != nil {
		t.Fatalf("loadAWSConfig empty: %v", err)
	}
	if cfg.Region != "" {
		t.Fatalf("loadAWSConfig without region = %q, want empty (no us-west-2 fallback)", cfg.Region)
	}

	t.Setenv("AWS_REGION", "us-east-1")
	cfg, err = loadAWSConfig(context.Background(), "eu-west-1")
	if err != nil {
		t.Fatalf("loadAWSConfig explicit: %v", err)
	}
	if cfg.Region != "eu-west-1" {
		t.Fatalf("loadAWSConfig explicit = %q, want eu-west-1", cfg.Region)
	}
}

// With no TAHOMA_AWS_REGION, TAHOMA_INSTRUCTIONS, or TAHOMA_ROOT_INSTRUCTIONS,
// neither coworkers nor Tahoma nor AWS turn environments mention SageOx,
// internal repository names, us-west-2, or dash0 (even when accounts include -secrets).
func TestDefaultSettingsAreSageOxFree(t *testing.T) {
	t.Parallel()
	set := settingsWithTemporal(func(k string) string {
		return map[string]string{
			"TAHOMA_AWS_ACCOUNTS": "prod=" + prodGrantRole + ",prod-secrets=" + prodGrantRole + ",test-secrets=" + testGrantRole,
		}[k]
	})
	if err := set.Validate(); err != nil {
		t.Fatal(err)
	}
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.AWSAccounts = set.AWSAccounts
		s.AWSRegion = set.AWSRegion
		s.ExtraInstructions = set.ExtraInstructions
		s.RootInstructions = set.RootInstructions
		s.HostEnv = map[string]string{"AWS_SHARED_CREDENTIALS_FILE": "", "AWS_REGION": "", "AWS_DEFAULT_REGION": "", "AWS_PROFILE": "", "AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": ""}
	})
	neutralAlertRole := "arn:aws:iam::234567890123:role/alert-logs-read"
	r.srv.assumeRole = func(_ context.Context, role, session string, _ sessionPolicy) (awsCredential, error) {
		return awsCredential{KeyID: testAWSKey, Secret: testAWSSecret, Token: testAWSToken, Expires: time.Now().Add(time.Hour)}, nil
	}

	if _, listed := r.srv.knownMCPs()["dash0"]; listed {
		t.Fatal("dash0 should not be in knownMCP")
	}

	assertNeutral := func(label, text string) {
		t.Helper()
		lower := strings.ToLower(text)
		for _, forbidden := range []string{"sageox", "us-west-2", "dash0"} {
			if strings.Contains(lower, forbidden) {
				t.Fatalf("%s unexpectedly mentions %q:\n%s", label, forbidden, text)
			}
		}
	}

	// Regular coworker with -secrets grant.
	r.coworker("Wren", Config{
		Instructions: "investigate incidents",
		Args:         []string{emit + `printf '{"type":"result","subtype":"success","session_id":"%s","result":"region=%s | %s"}\n' "$sid" "${AWS_REGION:-none}" "$(printf %s "$1" | base64 | tr -d '\n')"`},
		AWS:          map[string]AWSGrant{"prod": awsRead, "prod-secrets": awsRead},
	})
	_, runID := r.chat("wren", "check status")
	got := r.wait(runID, "succeeded")
	regionPart, b64Prompt, ok := strings.Cut(got.Result, " | ")
	if !ok || regionPart != "region=none" {
		t.Fatalf("wren turn result = %q, want region=none | ...", got.Result)
	}
	wrenPromptBytes, err := base64.StdEncoding.DecodeString(b64Prompt)
	if err != nil {
		t.Fatal(err)
	}
	wrenPrompt := string(wrenPromptBytes)
	assertNeutral("wren prompt", wrenPrompt)
	if !strings.Contains(wrenPrompt, "pass --profile <account> to aws commands") || !strings.Contains(wrenPrompt, "update_coworker") {
		t.Fatalf("wren prompt missing generic AWS guidance:\n%s", wrenPrompt)
	}
	if strings.Contains(wrenPrompt, "infra-plan") || strings.Contains(wrenPrompt, "-secrets accounts also read secrets") {
		t.Fatalf("wren prompt unexpectedly contains SageOx -secrets guidance:\n%s", wrenPrompt)
	}

	// Alert turn with aws_role and empty AWSRegion omits AWS_REGION and us-west-2.
	alertEnv, alertNote := r.srv.alertAccess(context.Background(), Run{ID: 99, Coworker: "wren", TriggerKind: "alert"}, Config{AWSRole: neutralAlertRole}, newScanner(nil))
	if _, hasRegion := alertEnv["AWS_REGION"]; hasRegion {
		t.Fatalf("alertAccess set AWS_REGION when AWSRegion was empty: %v", alertEnv)
	}
	assertNeutral("alert note", alertNote)

	// Root Tahoma coworker instructions.
	rootCW, err := r.srv.S.Coworker("tahoma")
	if err != nil {
		t.Fatal(err)
	}
	rootCfg, err := r.srv.S.Config("tahoma", rootCW.Revision)
	if err != nil {
		t.Fatal(err)
	}
	rootIns := r.srv.instructions(Run{Coworker: "tahoma", Revision: rootCW.Revision}, Conversation{}, rootCfg)
	assertNeutral("tahoma instructions", rootIns)
	for _, want := range []string{"ask_choice", "shorter handle", "@bunyan"} {
		if !strings.Contains(rootIns, want) {
			t.Fatalf("tahoma instructions missing %q:\n%s", want, rootIns)
		}
	}
}

// Deployment-level AWSRegion, ExtraInstructions, and RootInstructions flow to prompts
// and AWS credential injection; RootInstructions goes only to the root coworker.
func TestExtraAndRootInstructionsAndAWSRegion(t *testing.T) {
	t.Parallel()
	const extraNote = "Follow team change-control rules."
	const rootNote = "Ask about optional workspace integrations when creating a coworker."
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.AWSAccounts = map[string]string{"prod": prodGrantRole}
		s.AWSRegion = "us-west-2"
		s.ExtraInstructions = extraNote
		s.RootInstructions = rootNote
	})
	r.srv.assumeRole = func(_ context.Context, role, session string, _ sessionPolicy) (awsCredential, error) {
		return awsCredential{KeyID: testAWSKey, Secret: testAWSSecret, Token: testAWSToken, Expires: time.Now().Add(time.Hour)}, nil
	}
	r.coworker("Wren", Config{Instructions: "handle ops", AWS: map[string]AWSGrant{"prod": awsRead}})

	wrenCfg := r.config("wren")
	wrenIns := r.srv.instructions(Run{Coworker: "wren", Revision: 1}, Conversation{}, wrenCfg)
	if !strings.Contains(wrenIns, extraNote) {
		t.Fatalf("coworker instructions missing ExtraInstructions:\n%s", wrenIns)
	}
	if strings.Contains(wrenIns, rootNote) {
		t.Fatalf("regular coworker received RootInstructions:\n%s", wrenIns)
	}

	rootCW, err := r.srv.S.Coworker("tahoma")
	if err != nil {
		t.Fatal(err)
	}
	rootCfg, err := r.srv.S.Config("tahoma", rootCW.Revision)
	if err != nil {
		t.Fatal(err)
	}
	rootIns := r.srv.instructions(Run{Coworker: "tahoma", Revision: rootCW.Revision}, Conversation{}, rootCfg)
	for _, want := range []string{"ask_choice", rootNote, extraNote} {
		if !strings.Contains(rootIns, want) {
			t.Fatalf("root instructions missing %q:\n%s", want, rootIns)
		}
	}

	alertEnv, alertNote := r.srv.alertAccess(context.Background(), Run{ID: 77, Coworker: "wren", TriggerKind: "alert"}, Config{AWSRole: testAWSRole}, newScanner(nil))
	if alertEnv["AWS_REGION"] != "us-west-2" || !strings.Contains(alertNote, "(region us-west-2)") {
		t.Fatalf("alertAccess: env=%v note=%s", alertEnv, alertNote)
	}
	grantEnv, grantNote := r.srv.grantAccess(Run{ID: 78, Coworker: "wren"}, wrenCfg, "/sandbox")
	if grantEnv["AWS_REGION"] != "us-west-2" || !strings.Contains(grantNote, "(region us-west-2)") {
		t.Fatalf("grantAccess: env=%v note=%s", grantEnv, grantNote)
	}
}
