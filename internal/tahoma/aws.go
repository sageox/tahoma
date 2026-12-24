package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/sageox/tahoma/internal/sandbox"
)

// A coworker gets AWS access in two ways. Both are credentials Tahoma gets by assuming
// a role as its own AWS identity (on ECS, its task role), and both last at most an hour.
//
// Its aws grants (Config.AWS) work in every turn. Each names an account in
// TAHOMA_AWS_ACCOUNTS, which gives the role Tahoma assumes there for every coworker,
// and the grant is that session's policy: AWS gives the session only what both the role's
// own policy and the grant allow. The credentials are made when the turn calls
// aws_credentials, and written to a file in the run's directory that is removed when the
// turn ends (removeTokenFiles).
//
// Its aws_role works only in a turn an alert started (alert_bots): not when a person, a
// schedule, another coworker or another app starts the turn, and not when someone replies
// in the alert's thread. Tahoma assumes the role when that turn launches and passes the
// credential in that launch's environment. It is never written to the database, a file or
// a log, and it ends within the hour.

const (
	// awsSessionSeconds is how long a turn's credential lasts. An hour is the longest a
	// role allows by default, and the longest AWS allows a role that Tahoma's own role
	// assumes (role chaining).
	awsSessionSeconds = 3600
	// awsCredentialsName is the file in the run's directory that aws_credentials writes.
	awsCredentialsName = "aws-credentials"
)

func (s *Server) awsRegion() string {
	if s == nil {
		return ""
	}
	return s.Set.AWSRegion
}

// awsCredential is a temporary AWS credential.
type awsCredential struct {
	KeyID, Secret, Token string
	Expires              time.Time
}

// sessionPolicy limits a credential to what both it and the role's own policy allow:
// managed policies by ARN, and an inline policy document. The zero value limits nothing.
type sessionPolicy struct {
	ARNs   []string
	Inline string
}

func loadAWSConfig(ctx context.Context, region string) (aws.Config, error) {
	var opts []func(*config.LoadOptions) error
	if region != "" {
		opts = append(opts, config.WithRegion(region))
	}
	return config.LoadDefaultConfig(ctx, opts...)
}

func (s *Server) assume(ctx context.Context, role, session string, p sessionPolicy) (awsCredential, error) {
	if s != nil && s.assumeRole != nil {
		return s.assumeRole(ctx, role, session, p)
	}
	return assumeRoleInRegion(ctx, s.awsRegion(), role, session, p)
}

// assumeRoleInRegion asks STS for a credential for role, as Tahoma's own AWS identity.
func assumeRoleInRegion(ctx context.Context, region, role, session string, p sessionPolicy) (awsCredential, error) {
	cfg, err := loadAWSConfig(ctx, region)
	if err != nil {
		return awsCredential{}, err
	}
	return assumeRoleWithConfig(ctx, cfg, role, session, p)
}

func assumeRoleWithConfig(ctx context.Context, cfg aws.Config, role, session string, p sessionPolicy) (awsCredential, error) {
	in := &sts.AssumeRoleInput{RoleArn: &role, RoleSessionName: &session, DurationSeconds: aws.Int32(awsSessionSeconds)}
	for _, arn := range p.ARNs {
		in.PolicyArns = append(in.PolicyArns, types.PolicyDescriptorType{Arn: aws.String(arn)})
	}
	if p.Inline != "" {
		in.Policy = aws.String(p.Inline)
	}
	out, err := sts.NewFromConfig(cfg).AssumeRole(ctx, in)
	if err != nil {
		return awsCredential{}, err
	}
	c := out.Credentials
	if c == nil || aws.ToString(c.AccessKeyId) == "" || aws.ToString(c.SecretAccessKey) == "" || aws.ToString(c.SessionToken) == "" {
		return awsCredential{}, fmt.Errorf("STS answered without a credential")
	}
	return awsCredential{KeyID: *c.AccessKeyId, Secret: *c.SecretAccessKey, Token: *c.SessionToken, Expires: aws.ToTime(c.Expiration)}, nil
}

// awsSessionName names the role session after the coworker and the run, so AWS's own
// record of what the credential did (CloudTrail) leads back to the turn. STS allows 64
// characters; the run id is what must survive a long coworker name.
func awsSessionName(r Run) string {
	cw := r.Coworker
	if len(cw) > 32 {
		cw = cw[:32]
	}
	return fmt.Sprintf("tahoma-%s-run-%d", cw, r.ID)
}

// accessDecision is what alertAccess does for a turn: nothing, tell the turn it has no
// AWS access (note), or assume the coworker's aws_role.
type accessDecision struct {
	assume bool
	note   string
}

// alertAWSAccess decides, with no AWS call, which turns of a coworker with an aws_role
// get it: only one an alert starts, and none in local dev mode.
func alertAWSAccess(trigger string, cfg Config, dev bool) accessDecision {
	switch {
	case cfg.AWSRole == "":
		return accessDecision{}
	case dev:
		return accessDecision{note: "AWS access is disabled in local dev mode.\n\n"}
	case trigger != "alert":
		return accessDecision{note: "You have no AWS access in this turn. You get it only in a turn an alert starts.\n\n"}
	}
	return accessDecision{assume: true}
}

// alertAccess gets the AWS credential of a turn an alert started. It returns the
// variables to add to that turn's environment and what the prompt says about AWS
// access, both empty for a coworker without a role. The values go to the turn's leak
// scan. A turn nothing could be assumed for still runs, and is told it has no access.
func (s *Server) alertAccess(ctx context.Context, r Run, cfg Config, scan *scanner) (env map[string]string, note string) {
	if d := alertAWSAccess(r.TriggerKind, cfg, s.Set.AuthMode() == "dev"); !d.assume {
		return nil, d.note
	}
	// An alert in the thread of a webhook's answer continues the webhook's conversation,
	// whose session holds the outside request.
	if s.webhookStarted(r) {
		return nil, "You have no AWS access in this turn: a webhook started this conversation, and its request came from outside tahoma.\n\n"
	}
	// A hung STS call must not hold the turn; without AWS the turn is still worth running.
	actx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c, err := s.assume(actx, cfg.AWSRole, awsSessionName(r), sessionPolicy{})
	if err != nil {
		s.Log.Error("alert turn runs without AWS access", "run", r.ID, "coworker", r.Coworker, "role", cfg.AWSRole, "err", err)
		s.statusEvent(r, fmt.Sprintf("no AWS access in this turn: assuming %s failed: %v", cfg.AWSRole, err))
		s.S.Audit("tahoma", r.Coworker, "aws-access-failed", fmt.Sprintf("run %d: %s: %v", r.ID, cfg.AWSRole, err))
		return nil, fmt.Sprintf("You have no AWS access in this turn: Tahoma could not get a credential for %s. Say so in your answer and do what you can without AWS.\n\n", cfg.AWSRole)
	}
	env = map[string]string{"AWS_ACCESS_KEY_ID": c.KeyID, "AWS_SECRET_ACCESS_KEY": c.Secret, "AWS_SESSION_TOKEN": c.Token}
	for k, v := range env {
		scan.add(k, v)
	}
	regionNote := ""
	if region := s.awsRegion(); region != "" {
		env["AWS_REGION"] = region
		regionNote = " (region " + region + ")"
	}
	until := c.Expires.UTC().Format("15:04 UTC")
	s.Log.Info("alert turn has AWS access", "run", r.ID, "coworker", r.Coworker, "role", cfg.AWSRole, "expires", c.Expires.UTC().Format(time.RFC3339))
	s.statusEvent(r, fmt.Sprintf("AWS access as %s until %s", cfg.AWSRole, until))
	s.S.Audit("tahoma", r.Coworker, "aws-access", fmt.Sprintf("run %d: %s until %s", r.ID, cfg.AWSRole, c.Expires.UTC().Format(time.RFC3339)))
	return env, fmt.Sprintf("In this turn only, you have AWS access as %s, until %s: the aws CLI and SDKs read it from the environment%s. Later turns in this thread have none, so write down what you find. Never print the credential or save it to a file.\n\n", cfg.AWSRole, until, regionNote)
}

// policy is g as STS takes it: the ARNs of its managed policies, and its statements as
// one policy document.
func (g AWSGrant) policy() sessionPolicy {
	var p sessionPolicy
	for _, name := range g.Policies {
		if !strings.HasPrefix(name, "arn:") {
			name = "arn:aws:iam::aws:policy/" + name
		}
		p.ARNs = append(p.ARNs, name)
	}
	if len(g.Statements) > 0 {
		b, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": g.Statements})
		p.Inline = string(b)
	}
	return p
}

// awsRead is the grant that reads an account with ReadOnlyAccess, and ViewOnlyAccess for
// the few read actions ReadOnlyAccess lacks.
var awsRead = AWSGrant{Policies: []string{"ReadOnlyAccess", "job-function/ViewOnlyAccess"}}

// goalRunIsUnverified reports whether run belongs to a goal created in local dev mode
// or by a dev: actor, failing closed when the goal record cannot be verified.
func (s *Server) goalRunIsUnverified(run Run) bool {
	if run.TriggerKind != "goal" && run.GoalID == 0 {
		return false
	}
	if run.GoalID == 0 || s == nil || s.S == nil || s.S.DB.DB == nil {
		return true
	}
	g, err := s.S.Goal(run.GoalID)
	if err != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(g.AuthMode), "dev") || strings.HasPrefix(normalizeActor(g.Owner), "dev:")
}

// grantAccess is what a turn of a coworker with aws grants starts with: the variables that
// point the aws CLI and SDKs at the run's credentials file (and region, when set), and
// what the prompt says about them. home is the sandbox's $TAHOMA_HOME. The file is
// written only when the turn calls aws_credentials.
func (s *Server) grantAccess(r Run, cfg Config, home string) (env map[string]string, note string) {
	if len(cfg.AWS) == 0 {
		return nil, ""
	}
	if s.webhookStarted(r) {
		return nil, "You have no AWS access in this turn: a webhook started this conversation, and its request came from outside tahoma.\n\n"
	}
	if s.goalRunIsUnverified(r) {
		return nil, "You have no AWS access in this turn: this goal was started in local dev mode without a verified sign-in.\n\n"
	}
	env = map[string]string{"AWS_SHARED_CREDENTIALS_FILE": fmt.Sprintf("%s/runs/%d/%s", home, r.ID, awsCredentialsName)}
	regionNote := ""
	if region := s.awsRegion(); region != "" {
		env["AWS_REGION"] = region
		regionNote = " (region " + region + ")"
	}
	note = fmt.Sprintf("You have AWS access in the accounts %s. Before you use AWS, call the tahoma aws_credentials tool: it writes credentials for an hour to $AWS_SHARED_CREDENTIALS_FILE, one profile per account; call it again once they expire. "+
		"There is no default profile%s: pass --profile <account> to aws commands, and set AWS_PROFILE=<account> for any other tool that uses AWS. Never print the credentials or copy them anywhere.\n\n", awsSummary(cfg.AWS), regionNote)
	return env, note
}

// awsSummary lists grants by account, each with its policies and statements, as a turn's
// prompt and list_coworkers show them.
func awsSummary(grants map[string]AWSGrant) string {
	var accounts []string
	for _, name := range slices.Sorted(maps.Keys(grants)) {
		g := grants[name]
		what := slices.Clone(g.Policies)
		for _, st := range g.Statements {
			b, _ := json.Marshal(st)
			what = append(what, string(b))
		}
		accounts = append(accounts, fmt.Sprintf("%s (%s)", name, strings.Join(what, ", ")))
	}
	return strings.Join(accounts, ", ")
}

// awsCredentials assumes, for each account the run's revision grants, the role
// TAHOMA_AWS_ACCOUNTS names for that account, with the grant as the session policy, and
// writes the credentials to the run's credentials file in its sandbox as one profile per
// account. The answer names the profiles and when they expire, never the credentials.
// They go on the run's record (issue), which this process's scans of the turn's output
// and of what its tools show to people read from then on, with the ones an earlier call
// got; a process that did not issue them knows a key id and a session token by their
// shape only (tokenPatterns). An account that gets no credential is named in the answer
// and the audit log, and a call that gets none at all is audited as failed.
func (s *Server) awsCredentials(ctx context.Context, run Run) (_ string, err error) {
	defer func() {
		if err != nil {
			s.S.Audit("tahoma", run.Coworker, "aws-credentials-failed", fmt.Sprintf("run %d: %v", run.ID, err))
		}
	}()
	if s.Set.AuthMode() == "dev" || strings.HasPrefix(run.TriggerUser, "dev:") {
		return "", forUser(errors.New("AWS credentials require a verified sign-in (unavailable in local dev mode)"))
	}
	if s.goalRunIsUnverified(run) {
		return "", forUser(errors.New("AWS credentials require a verified sign-in (unavailable for dev-created goals)"))
	}
	if run.TriggerKind == "cron" && run.ID > 0 && s.S != nil && s.S.DB.DB != nil {
		var createdBy string
		query := `SELECT COALESCE(sc.created_by, '') FROM runs r JOIN schedules sc ON sc.id = r.schedule_id WHERE r.id = ?`
		if s.S.owners != nil {
			query = `SELECT a.created_by FROM runs r JOIN action_inputs a ON a.schedule_id=r.schedule_id AND a.coworker=r.coworker WHERE r.id=? AND NOT a.revoked AND NOT a.removed`
		}
		err := s.S.DB.QueryRow(query, run.ID).Scan(&createdBy)
		if (s.S.owners != nil && err != nil) || strings.HasPrefix(createdBy, "dev:") {
			return "", forUser(errors.New("AWS credentials require a verified sign-in (unavailable for dev-created schedules)"))
		}
	}
	cfg, err := s.S.Config(run.Coworker, run.Revision)
	if err != nil {
		return "", err
	}
	if len(cfg.AWS) == 0 {
		return "", fmt.Errorf("you have no AWS access in this turn: a person can ask the root coworker to give you some, and it applies from your next turn")
	}
	if s.webhookStarted(run) {
		return "", forUserf("you have no AWS access in this conversation: a webhook started it, and its request came from outside tahoma")
	}
	if tr, _ := sandbox.TraitsOf(cfg.Sandbox); tr.QueuedEnv {
		return "", errAWSOnMachine
	}
	actx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var file strings.Builder
	var got, failed []string
	var until time.Time
	for _, name := range slices.Sorted(maps.Keys(cfg.AWS)) {
		role, ok := s.Set.AWSAccounts[name]
		p := cfg.AWS[name].policy()
		if !ok {
			failed = append(failed, name+": Tahoma has no role for this account")
			continue
		}
		// Without a session policy, the credential would have every permission of the role.
		if len(p.ARNs) == 0 && p.Inline == "" {
			failed = append(failed, name+": the grant is empty")
			continue
		}
		c, err := s.assume(actx, role, awsSessionName(run), p)
		if err != nil {
			s.Log.Error("no AWS credential for a grant", "run", run.ID, "coworker", run.Coworker, "account", name, "err", err)
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		var issueErr error
		for _, kv := range [][2]string{
			{"AWS_ACCESS_KEY_ID", c.KeyID},
			{"AWS_SECRET_ACCESS_KEY", c.Secret},
			{"AWS_SESSION_TOKEN", c.Token},
		} {
			if err := s.issue(run.ID, kv[0], kv[1]); err != nil {
				issueErr = err
				break
			}
		}
		if issueErr != nil {
			if s.Log != nil {
				s.Log.Error("run secret not saved; withholding AWS credential", "run", run.ID, "coworker", run.Coworker, "account", name, "err", issueErr)
			}
			failed = append(failed, fmt.Sprintf("%s: could not record credential: %v", name, issueErr))
			continue
		}
		fmt.Fprintf(&file, "[%s]\naws_access_key_id = %s\naws_secret_access_key = %s\naws_session_token = %s\n\n", name, c.KeyID, c.Secret, c.Token)
		got = append(got, name)
		if until.IsZero() || c.Expires.Before(until) {
			until = c.Expires
		}
	}
	if len(got) == 0 {
		return "", fmt.Errorf("no AWS credentials: %s", strings.Join(failed, "; "))
	}
	sb, err := s.runSandbox(ctx, run)
	if err != nil {
		return "", fmt.Errorf("sandbox: %v", err)
	}
	if err := writeSecretFile(ctx, sb, fmt.Sprintf("runs/%d/%s", run.ID, awsCredentialsName), file.String()); err != nil {
		return "", err
	}
	s.Log.Info("AWS credentials written", "run", run.ID, "coworker", run.Coworker, "accounts", got, "expires", until.UTC().Format(time.RFC3339))
	detail := fmt.Sprintf("run %d: %s until %s", run.ID, strings.Join(got, ", "), until.UTC().Format(time.RFC3339))
	msg := fmt.Sprintf("Credentials for the profiles %s are in $AWS_SHARED_CREDENTIALS_FILE until %s. Pass --profile <account> to aws commands or set AWS_PROFILE=<account> for other tools, and call this tool again once they expire.",
		strings.Join(got, ", "), until.UTC().Format("15:04 UTC"))
	if len(failed) > 0 {
		detail += "; none for " + strings.Join(failed, "; ")
		msg += " None for " + strings.Join(failed, "; ") + "."
	}
	s.S.Audit("tahoma", run.Coworker, "aws-credentials", detail)
	return msg, nil
}

// errAWSOnMachine is why aws grants are not for a machine sandbox: a machine's commands
// are stored in the database with their environment while they run (machineBox.Exec), and
// aws_credentials passes the credentials to the command that writes their file.
var errAWSOnMachine = errors.New("aws cannot be used with sandbox machine: a machine's commands are queued in Tahoma's database with their environment, and AWS credentials must not be stored")

// awsHowTo is the line of a coworker's instructions that names the AWS accounts it can be
// given and how to ask for them, or "" when Tahoma has none or it cannot have a grant:
// Tahoma's are set in code, and validateAWS refuses one on the machine sandbox or
// beside an aws_role.
func (s *Server) awsHowTo(coworker string, cfg Config) string {
	tr, _ := sandbox.TraitsOf(cfg.Sandbox)
	if len(s.Set.AWSAccounts) == 0 || coworker == "tahoma" || tr.QueuedEnv || cfg.AWSRole != "" {
		return ""
	}
	names := slices.Sorted(maps.Keys(s.Set.AWSAccounts))
	return "- The root coworker can give you access to the AWS accounts " + strings.Join(names, ", ") + ". " +
		"When a person asks for AWS access, or for work that needs an account you can't use yet, call the tahoma update_coworker tool for yourself with aws set to " +
		`{"<account>": {"statements": [{"Effect": "Allow", "Action": "*", "Resource": "*"}]}} for each account it needs: that grants everything the account's role allows. ` +
		"The person gets a private link to confirm, and you have the access from your next turn. Never ask anyone for AWS keys, with request_secret or otherwise.\n"
}
