package tahoma

import (
	"bytes"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

// A lab admin is an email and a manager a Slack id: when TAHOMA_LAB_ADMINS is unset,
// an email left in TAHOMA_MANAGERS edits lab grants, as before, and grants nothing in Slack.
func TestLabAdminEmailIsNotAManager(t *testing.T) {
	t.Setenv("TAHOMA_MANAGERS", "UOP,lead@example.org")
	set := SettingsFromEnv()
	srv := &Server{Set: set}
	if srv.isManager("lead@example.org") {
		t.Fatal("an email in TAHOMA_MANAGERS is a manager")
	}
	if !srv.isManager("UOP") {
		t.Fatal("a Slack id in TAHOMA_MANAGERS is not a manager")
	}
	if !srv.canManageLab(withWebUser(httptest.NewRequest("GET", "/", nil), webUser{Email: "lead@example.org"})) {
		t.Fatal("an email moved out of TAHOMA_MANAGERS can't edit lab grants")
	}
	for _, w := range set.Warnings() {
		if strings.Contains(w, "lead@example.org") {
			t.Fatalf("warning leaked email address: %q", w)
		}
	}
}

func TestLabAdminsExplicitDisablesLegacyFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		labAdmins string
		wantAlice bool
	}{
		{name: "nonempty list", labAdmins: "alice@example.org", wantAlice: true},
		{name: "explicitly empty", labAdmins: "", wantAlice: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TAHOMA_MANAGERS", "UOP,lead@example.org")
			t.Setenv("TAHOMA_LAB_ADMINS", tc.labAdmins)
			set := SettingsFromEnv()
			srv := &Server{Set: set}
			if !srv.isManager("UOP") || srv.isManager("lead@example.org") {
				t.Fatalf("unexpected managers %v", srv.Set.Managers)
			}
			reqLead := withWebUser(httptest.NewRequest("GET", "/", nil), webUser{Email: "lead@example.org"})
			if srv.canManageLab(reqLead) {
				t.Fatal("legacy email in TAHOMA_MANAGERS kept lab admin access when TAHOMA_LAB_ADMINS was set")
			}
			reqAlice := withWebUser(httptest.NewRequest("GET", "/", nil), webUser{Email: "alice@example.org"})
			if got := srv.canManageLab(reqAlice); got != tc.wantAlice {
				t.Fatalf("alice canManageLab = %v, want %v", got, tc.wantAlice)
			}
			for _, w := range set.Warnings() {
				if strings.Contains(w, "lead@example.org") {
					t.Fatalf("warning leaked email address: %q", w)
				}
			}
		})
	}
}

func TestNitroDomain(t *testing.T) {
	for override, want := range map[string]string{"": "tahoma.example.org", "Pods.EXAMPLE.org": "pods.example.org"} {
		values := map[string]string{"NITRO_ENDPOINT": "https://cluster.example.org", "TAHOMA_PUBLIC_URL": "https://Tahoma.Example.org:8443", "NITRO_DOMAIN": override}
		settings := SettingsFrom(func(k string) string { return values[k] })
		if got := settings.SandboxKeys.NitroDomain; got != want {
			t.Errorf("NITRO_DOMAIN=%q: got %q, want %q", override, got, want)
		}
	}
}

func TestNitroNamesIndependentOfRoot(t *testing.T) {
	env := map[string]string{"TAHOMA_ROOT_NAME": "Example", "NITRO_ENDPOINT": "https://cluster.example.org"}
	keys := SettingsFrom(func(k string) string { return env[k] }).SandboxKeys
	if keys.NitroNamespace != "" || keys.NitroStorageClass != "" || keys.NitroBaseImageName != "" || keys.NitroLargeImageName != "" {
		t.Fatal("root name overrode Nitro provider defaults")
	}
}

func TestSettingsValidateNamesEachBadVariable(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"TAHOMA_WORKERS":         "four",
		"TAHOMA_PER_COWORKER":    "-1",
		"TAHOMA_MAX_APP_TURNS":   "0",
		"TAHOMA_PUBLIC_URL":      "tahoma.example.org",
		"TAHOMA_ALB_ARN":         "arn:aws:elasticloadbalancing",
		"NITRO_ENDPOINT":         "http://eks.internal:6443",
		"NITRO_NAMESPACE":        "../evil",
		"NITRO_STORAGE_CLASS":    "evil/",
		"NITRO_BASE_IMAGE_NAME":  "same",
		"NITRO_LARGE_IMAGE_NAME": "same",
		"E2B_API_URL":            "http://e2b.internal:8080",
		"DAYTONA_API_URL":        "http://daytona.internal:8080",
		"PIPEDREAM_PROJECT_ID":   "proj_1",
		"GOOGLE_OAUTH_CLIENT_ID": "id",
		"TAHOMA_LAB_ADMINS":      "lead@example.org",
		"TAHOMA_SANDBOX_ENV":     "MODEL_KEY,UNSET_KEY",
		"MODEL_KEY":              "sk-1",
		"TAHOMA_AWS_ACCOUNTS":    "test=not-a-role",
		"TAHOMA_AWS_REGION":      "us-west-2/evil",
		"TAHOMA_PROXY_KEYS":      "GITHUB_TOKEN",
	}
	set := SettingsFrom(func(k string) string { return env[k] })
	err := set.Validate()
	for _, want := range []string{"TAHOMA_WORKERS", "TAHOMA_PER_COWORKER", "TAHOMA_MAX_APP_TURNS", "TAHOMA_PUBLIC_URL", "TAHOMA_ALB_ARN", "NITRO_ENDPOINT",
		"NITRO_NAMESPACE", "NITRO_STORAGE_CLASS", "NITRO_BASE_IMAGE_NAME", "NITRO_LARGE_IMAGE_NAME",
		"E2B_API_URL", "DAYTONA_API_URL", "PIPEDREAM_CLIENT_ID", "GOOGLE_OAUTH_CLIENT_SECRET", "TAHOMA_AWS_ACCOUNTS", "TAHOMA_AWS_REGION", "TAHOMA_PROXY_KEYS"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate = %v, want it to name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "four") || strings.Contains(err.Error(), "evil") {
		t.Errorf("Validate echoed raw invalid value in %v", err)
	}
	if len(set.LabAdmins) != 1 || len(set.SandboxEnv) != 1 || set.SandboxEnv["MODEL_KEY"] != "sk-1" {
		t.Errorf("lab admins %v, sandbox env %v", set.LabAdmins, set.SandboxEnv)
	}

	for _, arn := range []string{
		"arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
		"arn:aws-us-gov:elasticloadbalancing:us-gov-west-1:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
	} {
		good := SettingsFrom(func(k string) string {
			return map[string]string{"TAHOMA_ALB_ARN": arn}[k]
		})
		if err := good.Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", arn, err)
		}
	}
	if r, _ := albRegion("arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/hd/50dc6c495c0c9188"); r != "us-east-1" {
		t.Errorf("region %q", r)
	}
	for _, badARN := range []string{
		"arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/",
		"arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/hd",
		"arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app//50dc6c495c0c9188",
		"arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/hd/",
		"arn:aws:elasticloadbalancing:us-east-1@keys.example/:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
		"arn:aws:elasticloadbalancing:us-east-1.evil.com:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
		"arn:aws:elasticloadbalancing:us-east-1?x=1:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
		"arn:aws:elasticloadbalancing:us-east-1#frag:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
		"arn:aws:elasticloadbalancing:us-east-1/foo:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
		"arn:aws:elasticloadbalancing:-:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
		"arn::elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
	} {
		if _, err := albRegion(badARN); err == nil {
			t.Errorf("albRegion(%q) succeeded, want error", badARN)
		}
	}
}

func TestEndpointURLValidationAndCredentialRedaction(t *testing.T) {
	t.Parallel()
	for _, okURL := range []string{
		"https://tahoma.example",
		"https://tahoma.example/sub",
		"http://127.0.0.1:8080",
		"http://localhost:8080",
		"http://[::1]:8080",
	} {
		set := SettingsFrom(func(k string) string {
			return map[string]string{
				"TAHOMA_PUBLIC_URL": okURL,
				"NITRO_ENDPOINT":    okURL,
				"E2B_API_URL":       okURL,
				"DAYTONA_API_URL":   okURL,
			}[k]
		})
		if err := set.Validate(); err != nil {
			t.Errorf("Validate with %q = %v, want nil", okURL, err)
		}
	}

	// Wildcard listen addresses derive a loopback public URL when TAHOMA_PUBLIC_URL is omitted.
	for addr, wantPublic := range map[string]string{
		"0.0.0.0:8080": "http://127.0.0.1:8080",
		":8080":        "http://127.0.0.1:8080",
		"[::]:8080":    "http://[::1]:8080",
	} {
		set := SettingsFrom(func(k string) string {
			return map[string]string{"TAHOMA_ADDR": addr}[k]
		})
		if set.PublicURL != wantPublic {
			t.Errorf("TAHOMA_ADDR=%q PublicURL = %q, want %q", addr, set.PublicURL, wantPublic)
		}
		if err := set.Validate(); err != nil {
			t.Errorf("Validate with wildcard TAHOMA_ADDR=%q = %v, want nil", addr, err)
		}
		slackSet := SettingsFrom(func(k string) string {
			return map[string]string{"TAHOMA_ADDR": addr, "SLACK_APP_ID": "A123"}[k]
		})
		if err := slackSet.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_PUBLIC_URL") {
			t.Errorf("Validate with wildcard TAHOMA_ADDR=%q and SLACK_APP_ID = %v, want TAHOMA_PUBLIC_URL error", addr, err)
		}
	}

	// Omitted TAHOMA_PUBLIC_URL cannot mint private links for remote Slack users, while local dashboard users keep working.
	omitted := SettingsFrom(func(k string) string {
		return map[string]string{"TAHOMA_ADDR": ":8080"}[k]
	})
	srv := &Server{Set: omitted}
	if err := srv.sendSetupLink(Run{TriggerUser: "U123"}, "finch", "API_KEY", "need it"); err == nil || !strings.Contains(err.Error(), "TAHOMA_PUBLIC_URL") {
		t.Errorf("sendSetupLink for Slack user with omitted PublicURL = %v, want TAHOMA_PUBLIC_URL error", err)
	}
	if err := srv.propose(Run{TriggerUser: "U123"}, change{}, "update"); err == nil || !strings.Contains(err.Error(), "TAHOMA_PUBLIC_URL") {
		t.Errorf("propose for Slack user with omitted PublicURL = %v, want TAHOMA_PUBLIC_URL error", err)
	}
	if _, err := srv.startConnect("finch", Connection{}, "U123", 0); err == nil || !strings.Contains(err.Error(), "TAHOMA_PUBLIC_URL") {
		t.Errorf("startConnect for Slack user with omitted PublicURL = %v, want TAHOMA_PUBLIC_URL error", err)
	}
	if err := srv.requireRemotePublicURL("web:alice@example.org"); err != nil {
		t.Errorf("requireRemotePublicURL for web user = %v, want nil", err)
	}

	for _, badURL := range []string{
		"http://tahoma.example",
		"http://10.0.0.1:8080",
		"http://0.0.0.0:8080",
		"http://localhost.evil.com",
		"http://LOCALHOST:8080",
		"https://tahoma.example/?a=1",
		"https://tahoma.example/?",
		"https://tahoma.example/#dashboard",
		"https://tahoma.example/#",
		"https://user:secretpass@tahoma.example",
		"https://user:secretpass@tahoma.example/?token=tok123",
		"https://user:secretpass@bad\x7f",
		"ftp://tahoma.example",
		"https://:8080",
	} {
		set := SettingsFrom(func(k string) string {
			return map[string]string{
				"TAHOMA_PUBLIC_URL": badURL,
				"NITRO_ENDPOINT":    badURL,
				"E2B_API_URL":       badURL,
				"DAYTONA_API_URL":   badURL,
			}[k]
		})
		err := set.Validate()
		if err == nil {
			t.Errorf("Validate(%q) = nil, want error", badURL)
			continue
		}
		msg := err.Error()
		for _, want := range []string{"TAHOMA_PUBLIC_URL", "NITRO_ENDPOINT", "E2B_API_URL", "DAYTONA_API_URL"} {
			if !strings.Contains(msg, want) {
				t.Errorf("Validate(%q) = %q, want %s", badURL, msg, want)
			}
		}
		for _, leak := range []string{"secretpass", "tok123", "user:"} {
			if strings.Contains(msg, leak) {
				t.Errorf("Validate(%q) leaked %q in %q", badURL, leak, msg)
			}
		}
	}
}

func TestAWSAccountsValidationAndDuplicates(t *testing.T) {
	t.Parallel()
	const (
		role1 = "arn:aws:iam::111111111111:role/tahoma-coworker"
		role2 = "arn:aws:iam::222222222222:role/tahoma-coworker"
	)

	dup := SettingsFrom(func(k string) string {
		return map[string]string{
			"TAHOMA_AWS_ACCOUNTS": "test=" + role1 + ",test=" + role2,
		}[k]
	})
	if err := dup.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_AWS_ACCOUNTS") || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("dup Validate = %v, want duplicate TAHOMA_AWS_ACCOUNTS error", err)
	}
	if dup.AWSAccounts["test"] != role1 {
		t.Fatalf("duplicate overwrote first role: got %q, want %q", dup.AWSAccounts["test"], role1)
	}
	dup.Data = t.TempDir()
	dup.Database = "unused"
	if _, err := NewServer(dup, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("NewServer with duplicate AWS alias = %v, want duplicate error", err)
	}

	malformedThenDup := SettingsFrom(func(k string) string {
		return map[string]string{
			"TAHOMA_WORKERS":      "0",
			"TAHOMA_AWS_ACCOUNTS": "prod=secret-not-an-arn,prod=" + role1 + ",badentry",
		}[k]
	})
	err := malformedThenDup.Validate()
	if err == nil {
		t.Fatal("Validate = nil, want errors")
	}
	for _, want := range []string{"TAHOMA_WORKERS", "TAHOMA_AWS_ACCOUNTS", "duplicate", "entry 1", "entry 3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate = %v, want %q", err, want)
		}
	}
	for _, leak := range []string{"secret-not-an-arn", "badentry"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("Validate leaked malformed AWS account entry %q in %v", leak, err)
		}
	}
	if _, ok := malformedThenDup.AWSAccounts["prod"]; ok {
		t.Errorf("invalid/duplicate prod unexpectedly added to AWSAccounts: %v", malformedThenDup.AWSAccounts)
	}
}

func TestFeaturesPresenceValidation(t *testing.T) {
	t.Parallel()
	hasPresence := func(s Settings) bool {
		f := s.Features()
		for i := 0; i+1 < len(f); i += 2 {
			if f[i] == "presence" {
				b, _ := f[i+1].(bool)
				return b
			}
		}
		t.Fatal("presence key missing from Features()")
		return false
	}

	rawOnly := SettingsFrom(func(k string) string {
		return map[string]string{"TAHOMA_PRESENCE_TOKENS": "raw-token,not-sha256"}[k]
	})
	if hasPresence(rawOnly) {
		t.Fatal("Features() reported presence=true for invalid presence tokens")
	}

	var log bytes.Buffer
	r := newRigWriting(t, t.TempDir(), &log, func(s *Settings) {
		s.Workers = 0
		s.PresenceTokens = []string{"raw-token"}
	})
	if hasPresence(r.srv.Set) {
		t.Fatal("Server.Set.Features() reported presence=true after NewServer dropped invalid tokens")
	}

	validHash := HashToken("good-token")
	withValid := SettingsFrom(func(k string) string {
		return map[string]string{"TAHOMA_PRESENCE_TOKENS": "raw-token," + validHash}[k]
	})
	if !hasPresence(withValid) {
		t.Fatal("Features() reported presence=false when a valid sha256 token hash is present")
	}
}

func TestStoredSlackAndConnectionPathsRequirePublicURL(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	// Simulate an instance restarted without TAHOMA_PUBLIC_URL against existing DB Slack state.
	r.srv.Set.publicURLOmitted = true
	if err := r.srv.ValidateStoredSettings(); err != nil {
		t.Fatalf("ValidateStoredSettings without Slack = %v, want nil", err)
	}
	r.srv.S.SetKV("slack.config_token", "xoxe.xoxp-stored")
	if err := r.srv.ValidateStoredSettings(); err == nil || !strings.Contains(err.Error(), "TAHOMA_PUBLIC_URL") {
		t.Fatalf("ValidateStoredSettings with stored slack.config_token = %v, want TAHOMA_PUBLIC_URL error", err)
	}
	r.srv.S.SetKV("slack.config_token", "")
	if err := r.srv.ValidateStoredSettings(); err != nil {
		t.Fatalf("ValidateStoredSettings after clearing config_token = %v, want nil", err)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET slack_app_id = 'A123' WHERE id = 'finch'`)
	if err := r.srv.ValidateStoredSettings(); err == nil || !strings.Contains(err.Error(), "TAHOMA_PUBLIC_URL") {
		t.Fatalf("ValidateStoredSettings with stored slack_app_id = %v, want TAHOMA_PUBLIC_URL error", err)
	}

	// Failed Slack sign-in with omitted TAHOMA_PUBLIC_URL must not persist a new connection revision.
	beforeCW, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.addConnection("finch", "linear", "https://mcp.linear.app/mcp", "U123", 0); err == nil || !strings.Contains(err.Error(), "TAHOMA_PUBLIC_URL") {
		t.Fatalf("addConnection = %v, want TAHOMA_PUBLIC_URL error", err)
	}
	if _, err := r.srv.addProviderConnection("finch", "google", "U123", 0); err == nil || !strings.Contains(err.Error(), "TAHOMA_PUBLIC_URL") {
		t.Fatalf("addProviderConnection = %v, want TAHOMA_PUBLIC_URL error", err)
	}
	afterCW, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	if afterCW.Revision != beforeCW.Revision {
		t.Fatalf("failed addConnection/addProviderConnection saved revision %d -> %d", beforeCW.Revision, afterCW.Revision)
	}
}

func TestDashboardAuthSettingsValidation(t *testing.T) {
	t.Parallel()
	const validALB = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/hd/50dc6c495c0c9188"
	const oidcSecret = "super-secret-oidc-value-never-echo"

	cases := []struct {
		name      string
		env       map[string]string
		wantNames []string
		wantOK    bool
	}{
		{
			name:   "valid oidc",
			wantOK: true,
			env: map[string]string{
				"TAHOMA_OIDC_ISSUER":           "https://accounts.google.com",
				"TAHOMA_OIDC_CLIENT_ID":        "cid",
				"TAHOMA_OIDC_CLIENT_SECRET":    oidcSecret,
				"TAHOMA_ALLOWED_EMAIL_DOMAINS": "example.com",
			},
		},
		{
			name:   "valid oidc loopback issuer for tests",
			wantOK: true,
			env: map[string]string{
				"TAHOMA_OIDC_ISSUER":           "http://127.0.0.1:8081",
				"TAHOMA_OIDC_CLIENT_ID":        "cid",
				"TAHOMA_OIDC_CLIENT_SECRET":    oidcSecret,
				"TAHOMA_ALLOWED_EMAIL_DOMAINS": "example.com",
			},
		},
		{
			name:   "valid dev login on default loopback",
			wantOK: true,
			env: map[string]string{
				"TAHOMA_DEV_USER": "dev@example.com",
			},
		},
		{
			name:      "dev 0.0.0.0 addr refused",
			wantNames: []string{"TAHOMA_DEV_USER", "TAHOMA_ADDR"},
			env: map[string]string{
				"TAHOMA_ADDR":     "0.0.0.0:8080",
				"TAHOMA_DEV_USER": "dev@example.com",
			},
		},
		{
			name:      "dev wildcard port addr refused",
			wantNames: []string{"TAHOMA_DEV_USER", "TAHOMA_ADDR"},
			env: map[string]string{
				"TAHOMA_ADDR":     ":8080",
				"TAHOMA_DEV_USER": "dev@example.com",
			},
		},
		{
			name:      "dev ipv6 wildcard addr refused",
			wantNames: []string{"TAHOMA_DEV_USER", "TAHOMA_ADDR"},
			env: map[string]string{
				"TAHOMA_ADDR":     "[::]:8080",
				"TAHOMA_DEV_USER": "dev@example.com",
			},
		},
		{
			name:   "valid dev login on ipv6 loopback",
			wantOK: true,
			env: map[string]string{
				"TAHOMA_PUBLIC_URL": "http://[::1]:8080",
				"TAHOMA_DEV_USER":   "dev@example.com",
			},
		},
		{
			name:      "incomplete oidc missing secret and domains",
			wantNames: []string{"TAHOMA_OIDC_ISSUER", "TAHOMA_OIDC_CLIENT_ID", "TAHOMA_OIDC_CLIENT_SECRET", "TAHOMA_ALLOWED_EMAIL_DOMAINS"},
			env: map[string]string{
				"TAHOMA_OIDC_ISSUER":    "https://accounts.google.com",
				"TAHOMA_OIDC_CLIENT_ID": "cid",
			},
		},
		{
			name:      "incomplete oidc only secret",
			wantNames: []string{"TAHOMA_OIDC_ISSUER", "TAHOMA_OIDC_CLIENT_ID", "TAHOMA_OIDC_CLIENT_SECRET", "TAHOMA_ALLOWED_EMAIL_DOMAINS"},
			env: map[string]string{
				"TAHOMA_OIDC_CLIENT_SECRET": oidcSecret,
			},
		},
		{
			name:      "oidc missing allowed email domains",
			wantNames: []string{"TAHOMA_ALLOWED_EMAIL_DOMAINS"},
			env: map[string]string{
				"TAHOMA_OIDC_ISSUER":           "https://accounts.google.com",
				"TAHOMA_OIDC_CLIENT_ID":        "cid",
				"TAHOMA_OIDC_CLIENT_SECRET":    oidcSecret,
				"TAHOMA_ALLOWED_EMAIL_DOMAINS": " , ",
			},
		},
		{
			name:      "oidc non-https non-loopback issuer",
			wantNames: []string{"TAHOMA_OIDC_ISSUER"},
			env: map[string]string{
				"TAHOMA_OIDC_ISSUER":           "http://idp.example.com",
				"TAHOMA_OIDC_CLIENT_ID":        "cid",
				"TAHOMA_OIDC_CLIENT_SECRET":    oidcSecret,
				"TAHOMA_ALLOWED_EMAIL_DOMAINS": "example.com",
			},
		},
		{
			name:      "alb plus oidc mutually exclusive",
			wantNames: []string{"TAHOMA_ALB_ARN", "TAHOMA_OIDC_ISSUER", "TAHOMA_OIDC_CLIENT_ID", "TAHOMA_OIDC_CLIENT_SECRET"},
			env: map[string]string{
				"TAHOMA_ALB_ARN":               validALB,
				"TAHOMA_OIDC_ISSUER":           "https://accounts.google.com",
				"TAHOMA_OIDC_CLIENT_ID":        "cid",
				"TAHOMA_OIDC_CLIENT_SECRET":    oidcSecret,
				"TAHOMA_ALLOWED_EMAIL_DOMAINS": "example.com",
			},
		},
		{
			name:      "alb plus dev mutually exclusive",
			wantNames: []string{"TAHOMA_ALB_ARN", "TAHOMA_DEV_USER"},
			env: map[string]string{
				"TAHOMA_ALB_ARN":  validALB,
				"TAHOMA_DEV_USER": "dev@example.com",
			},
		},
		{
			name:      "oidc plus dev mutually exclusive",
			wantNames: []string{"TAHOMA_OIDC_ISSUER", "TAHOMA_DEV_USER"},
			env: map[string]string{
				"TAHOMA_OIDC_ISSUER":           "https://accounts.google.com",
				"TAHOMA_OIDC_CLIENT_ID":        "cid",
				"TAHOMA_OIDC_CLIENT_SECRET":    oidcSecret,
				"TAHOMA_ALLOWED_EMAIL_DOMAINS": "example.com",
				"TAHOMA_DEV_USER":              "dev@example.com",
			},
		},
		{
			name:      "dev non-loopback public url refused (#267)",
			wantNames: []string{"TAHOMA_DEV_USER", "TAHOMA_PUBLIC_URL"},
			env: map[string]string{
				"TAHOMA_PUBLIC_URL": "https://my-tunnel.trycloudflare.com",
				"TAHOMA_DEV_USER":   "dev@example.com",
			},
		},
		{
			name:      "dev invalid email formats",
			wantNames: []string{"TAHOMA_DEV_USER"},
			env: map[string]string{
				"TAHOMA_DEV_USER": "Alice <alice@example.com>",
			},
		},
		{
			name:      "dev invalid email no at",
			wantNames: []string{"TAHOMA_DEV_USER"},
			env: map[string]string{
				"TAHOMA_DEV_USER": "notanemail",
			},
		},
		{
			name:      "dev invalid email whitespace",
			wantNames: []string{"TAHOMA_DEV_USER"},
			env: map[string]string{
				"TAHOMA_DEV_USER": "alice @example.com",
			},
		},
		{
			name:      "dev container bridge without dev user refused",
			wantNames: []string{"TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE", "TAHOMA_DEV_USER"},
			env: map[string]string{
				"TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE": "1",
			},
		},
		{
			name:      "dev container bridge invalid bool refused",
			wantNames: []string{"TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE"},
			env: map[string]string{
				"TAHOMA_DEV_USER":                   "dev@example.com",
				"TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE": "maybe",
			},
		},
		{
			name:   "dev container bridge allows 0.0.0.0 with loopback public url",
			wantOK: true,
			env: map[string]string{
				"TAHOMA_ADDR":                       "0.0.0.0:8080",
				"TAHOMA_PUBLIC_URL":                 "http://127.0.0.1:8080",
				"TAHOMA_DEV_USER":                   "dev@example.com",
				"TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE": "true",
			},
		},
		{
			name:   "dev container bridge allows ipv6 wildcard with loopback public url",
			wantOK: true,
			env: map[string]string{
				"TAHOMA_ADDR":                       "[::]:8080",
				"TAHOMA_PUBLIC_URL":                 "http://localhost:8080",
				"TAHOMA_DEV_USER":                   "dev@example.com",
				"TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE": "1",
			},
		},
		{
			name:      "dev container bridge still refuses lan bind addr",
			wantNames: []string{"TAHOMA_DEV_USER", "TAHOMA_ADDR"},
			env: map[string]string{
				"TAHOMA_ADDR":                       "192.168.1.50:8080",
				"TAHOMA_PUBLIC_URL":                 "http://127.0.0.1:8080",
				"TAHOMA_DEV_USER":                   "dev@example.com",
				"TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE": "1",
			},
		},
		{
			name:      "dev container bridge still refuses non-loopback public url",
			wantNames: []string{"TAHOMA_DEV_USER", "TAHOMA_PUBLIC_URL"},
			env: map[string]string{
				"TAHOMA_ADDR":                       "0.0.0.0:8080",
				"TAHOMA_PUBLIC_URL":                 "https://my-tunnel.trycloudflare.com",
				"TAHOMA_DEV_USER":                   "dev@example.com",
				"TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE": "1",
			},
		},
		{
			name:   "docker mcp url allows internal http service",
			wantOK: true,
			env: map[string]string{
				"TAHOMA_DOCKER_MCP_URL": "http://tahoma:8080",
				"TAHOMA_DOCKER_NETWORK": "tahoma",
			},
		},
		{
			name:      "docker mcp url rejects query and non-http",
			wantNames: []string{"TAHOMA_DOCKER_MCP_URL"},
			env: map[string]string{
				"TAHOMA_DOCKER_MCP_URL": "ftp://tahoma:8080",
			},
		},
		{
			name:      "docker network rejects leading hyphen",
			wantNames: []string{"TAHOMA_DOCKER_NETWORK"},
			env: map[string]string{
				"TAHOMA_DOCKER_NETWORK": "--privileged",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set := SettingsFrom(func(k string) string { return tc.env[k] })
			err := set.Validate()
			if tc.wantOK {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want error naming %v", tc.wantNames)
			}
			msg := err.Error()
			if strings.Contains(msg, oidcSecret) {
				t.Fatalf("Validate() leaked OIDCClientSecret in %q", msg)
			}
			for _, name := range tc.wantNames {
				if !strings.Contains(msg, name) {
					t.Errorf("Validate() = %q, want it to name %s", msg, name)
				}
			}
		})
	}
}

func TestMigrationDatabaseURLValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{
			name: "valid postgres URL",
			env: map[string]string{
				"TAHOMA_DATABASE_URL":           "postgres://app:appsecret@db.example.com:5432/tahoma?sslmode=verify-full",
				"TAHOMA_MIGRATION_DATABASE_URL": "postgresql://mig:migsecret@db.example.com:5432/tahoma?sslmode=verify-full",
			},
		},
		{
			name: "valid keyword DSN",
			env: map[string]string{
				"TAHOMA_DATABASE_URL":           "host='127.0.0.1' port='5432' user='app' password='p' dbname='tahoma'",
				"TAHOMA_MIGRATION_DATABASE_URL": "host='127.0.0.1' port='5432' user='mig' password='p' dbname='tahoma'",
			},
		},
		{
			name: "valid keyword DSN with scheme-like password",
			env: map[string]string{
				"TAHOMA_DATABASE_URL":           "host=db dbname=tahoma user=app password='p://q'",
				"TAHOMA_MIGRATION_DATABASE_URL": "host=db dbname=tahoma user=mig password='p://q'",
			},
		},
		{
			name: "serving URL may use target_session_attrs when migration URL is separate",
			env: map[string]string{
				"TAHOMA_DATABASE_URL":           "postgres://app:p@db.example.com:5432/tahoma?target_session_attrs=read-write",
				"TAHOMA_MIGRATION_DATABASE_URL": "postgres://mig:p@db.example.com:5432/tahoma?sslmode=require",
			},
		},
		{
			name: "unix socket URL",
			env: map[string]string{
				"TAHOMA_MIGRATION_DATABASE_URL": "postgres:///tahoma?host=/var/run/postgresql",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := SettingsFrom(func(k string) string { return tc.env[k] })
			if err := set.Validate(); err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if want := tc.env["TAHOMA_MIGRATION_DATABASE_URL"]; set.MigrationDatabaseURL != want {
				t.Fatalf("MigrationDatabaseURL = %q, want %q", set.MigrationDatabaseURL, want)
			}
		})
	}

	const secret = "super-secret-db-pass"
	for _, tc := range []struct {
		name string
		val  string
	}{
		{name: "wrong scheme", val: "https://mig:" + secret + "@db.example.com/tahoma?token=1"},
		{name: "not a URL or DSN", val: "not-a-postgres-url-" + secret},
		{name: "whitespace only", val: "   "},
		{name: "empty postgres scheme", val: "postgres://"},
		{name: "missing host with port", val: "postgres://mig:" + secret + "@:5432/tahoma"},
		{name: "control character", val: "postgres://mig:" + secret + "@db.example.com\x7f/tahoma"},
		{name: "fragment", val: "postgres://mig:" + secret + "@db.example.com/tahoma#frag"},
		{name: "bad port", val: "postgres://mig:" + secret + "@db.example.com:notaport/tahoma"},
		{name: "invalid pgx option", val: "postgres://mig:" + secret + "@db.example.com/tahoma?statement_cache_capacity=bad"},
		{name: "keyword DSN spaced password with bad option", val: "host=db dbname=tahoma user=mig password = '" + secret + "' statement_cache_capacity=bad"},
		{name: "keyword DSN missing target", val: "user=mig password=" + secret},
		{name: "pgroll target_session_attrs", val: "postgres://mig:" + secret + "@db.example.com/tahoma?target_session_attrs=read-write"},
		{name: "pgroll multi-host", val: "postgres://mig:" + secret + "@h1:5432,h2:5432/tahoma"},
		{name: "pgroll repeated query param", val: "postgres://mig:" + secret + "@db.example.com/tahoma?sslmode=disable&sslmode=require"},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			set := SettingsFrom(func(k string) string {
				if k == "TAHOMA_MIGRATION_DATABASE_URL" {
					return tc.val
				}
				return ""
			})
			err := set.Validate()
			if err == nil {
				t.Fatalf("Validate(%q) = nil, want error", tc.val)
			}
			msg := err.Error()
			if !strings.Contains(msg, "TAHOMA_MIGRATION_DATABASE_URL") {
				t.Fatalf("Validate() = %q, want it to name TAHOMA_MIGRATION_DATABASE_URL", msg)
			}
			if strings.Contains(msg, secret) {
				t.Fatalf("Validate() leaked secret in %q", msg)
			}
		})
	}

	// TAHOMA_DATABASE_URL without TAHOMA_MIGRATION_DATABASE_URL enforces pgroll compatibility and redacts credentials.
	badDB := SettingsFrom(func(k string) string {
		if k == "TAHOMA_DATABASE_URL" {
			return "https://app:" + secret + "@db.example.com/tahoma"
		}
		return ""
	})
	if err := badDB.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_DATABASE_URL") || strings.Contains(err.Error(), secret) {
		t.Fatalf("Validate(bad TAHOMA_DATABASE_URL) = %v, want TAHOMA_DATABASE_URL without secret", err)
	}
	multiDB := SettingsFrom(func(k string) string {
		if k == "TAHOMA_DATABASE_URL" {
			return "postgres://app:" + secret + "@h1:5432,h2:5432/tahoma"
		}
		return ""
	})
	if err := multiDB.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_DATABASE_URL") || strings.Contains(err.Error(), secret) {
		t.Fatalf("Validate(multi-host TAHOMA_DATABASE_URL without migration URL) = %v, want error", err)
	}

	hasMigFeat := func(s Settings) bool {
		f := s.Features()
		for i := 0; i+1 < len(f); i += 2 {
			if f[i] == "migration_database" {
				b, _ := f[i+1].(bool)
				return b
			}
		}
		t.Fatal("migration_database key missing from Features()")
		return false
	}
	if hasMigFeat(Settings{}) {
		t.Fatal("Features() reported migration_database=true when unset")
	}
	if !hasMigFeat(Settings{MigrationDatabaseURL: "postgres://mig@localhost:5432/tahoma"}) {
		t.Fatal("Features() reported migration_database=false when set")
	}

	// migrateURL also sanitizes parse failures when called without Settings.Validate().
	if err := Migrate(t.Context(), "host=db dbname=tahoma user=mig password = '"+secret+"' statement_cache_capacity=bad"); err == nil || !strings.Contains(err.Error(), "TAHOMA_MIGRATION_DATABASE_URL") || strings.Contains(err.Error(), secret) {
		t.Fatalf("migrateURL error = %v, want TAHOMA_MIGRATION_DATABASE_URL without leaking secret", err)
	}
}

func TestAWSRegionAndInstructionsSettings(t *testing.T) {
	t.Parallel()
	for _, good := range []string{"", "us-west-2", "us-east-1", "us-gov-west-1", "ap-southeast-2", "eusc-de-east-1"} {
		set := SettingsFrom(func(k string) string {
			return map[string]string{"TAHOMA_AWS_REGION": good}[k]
		})
		if err := set.Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", good, err)
		}
		if set.AWSRegion != good || set.SandboxKeys.AWSRegion != good {
			t.Errorf("region %q: AWSRegion=%q SandboxKeys.AWSRegion=%q", good, set.AWSRegion, set.SandboxKeys.AWSRegion)
		}
	}

	for _, bad := range []string{
		"us-west-2/evil",
		"us-west-2?x=1",
		"US_WEST_2",
		"us-west-2 ",
		"-us-west-2",
		"us--west-2",
		strings.Repeat("a", 64),
	} {
		set := SettingsFrom(func(k string) string {
			return map[string]string{"TAHOMA_AWS_REGION": bad}[k]
		})
		err := set.Validate()
		if err == nil || !strings.Contains(err.Error(), "TAHOMA_AWS_REGION") {
			t.Errorf("Validate(%q) = %v, want TAHOMA_AWS_REGION error", bad, err)
		}
		if err != nil && strings.Contains(err.Error(), bad) {
			t.Errorf("Validate(%q) leaked raw value in %v", bad, err)
		}
	}

	// Fallback order: TAHOMA_AWS_REGION > AWS_REGION > AWS_DEFAULT_REGION.
	fromAWSRegion := SettingsFrom(func(k string) string {
		return map[string]string{"AWS_REGION": "eu-central-1", "AWS_DEFAULT_REGION": "ap-south-1"}[k]
	})
	if fromAWSRegion.AWSRegion != "eu-central-1" || fromAWSRegion.SandboxKeys.AWSRegion != "eu-central-1" {
		t.Fatalf("AWS_REGION fallback = %q / %q, want eu-central-1", fromAWSRegion.AWSRegion, fromAWSRegion.SandboxKeys.AWSRegion)
	}
	fromDefault := SettingsFrom(func(k string) string {
		return map[string]string{"AWS_DEFAULT_REGION": "ap-south-1"}[k]
	})
	if fromDefault.AWSRegion != "ap-south-1" || fromDefault.SandboxKeys.AWSRegion != "ap-south-1" {
		t.Fatalf("AWS_DEFAULT_REGION fallback = %q / %q, want ap-south-1", fromDefault.AWSRegion, fromDefault.SandboxKeys.AWSRegion)
	}
	override := SettingsFrom(func(k string) string {
		return map[string]string{"TAHOMA_AWS_REGION": "us-west-2", "AWS_REGION": "us-east-1", "AWS_DEFAULT_REGION": "ap-south-1"}[k]
	})
	if override.AWSRegion != "us-west-2" || override.SandboxKeys.AWSRegion != "us-west-2" {
		t.Fatalf("TAHOMA_AWS_REGION override = %q / %q, want us-west-2", override.AWSRegion, override.SandboxKeys.AWSRegion)
	}
	badFallback := SettingsFrom(func(k string) string {
		return map[string]string{"AWS_REGION": "bad_region"}[k]
	})
	if err := badFallback.Validate(); err == nil || !strings.Contains(err.Error(), "AWS_REGION") {
		t.Fatalf("bad AWS_REGION Validate = %v, want AWS_REGION error", err)
	}

	ins := SettingsFrom(func(k string) string {
		return map[string]string{
			"TAHOMA_INSTRUCTIONS":      "line 1\nline 2",
			"TAHOMA_ROOT_INSTRUCTIONS": "root line",
		}[k]
	})
	if ins.ExtraInstructions != "line 1\nline 2" || ins.RootInstructions != "root line" {
		t.Fatalf("instructions = %+v", ins)
	}
}

func TestTailnetPrefix(t *testing.T) {
	t.Parallel()
	for prefix, want := range map[string]string{
		"": "tahoma", "a": "a", "lab-2": "lab-2", strings.Repeat("x", 40): strings.Repeat("x", 40),
		"Lab": "", "1lab": "", "-lab": "", "lab-": "", "a.b": "", "a_b": "", "tag:lab": "",
		" lab": "", "lab\n": "", "é": "", strings.Repeat("x", 41): "",
	} {
		env := map[string]string{"TAHOMA_ROOT_NAME": "Another Name", "TAHOMA_TAILNET_PREFIX": prefix}
		set := SettingsFrom(func(k string) string { return env[k] })
		err := set.Validate()
		if want == "" {
			if err == nil || !strings.Contains(err.Error(), "TAHOMA_TAILNET_PREFIX") {
				t.Errorf("prefix %q: expected a validation error naming TAHOMA_TAILNET_PREFIX, got %v", prefix, err)
			}
		} else if err != nil || set.TailnetPrefix != want {
			t.Errorf("prefix %q: got %q, %v, want %q", prefix, set.TailnetPrefix, err, want)
		}
	}
}

// A TAHOMA_REX_SERVERS entry is a host, host:port or Tailscale tag, and a tag needs
// Tahoma's Tailscale OAuth client, which reads the tailnet's devices.
func TestRexServersSetting(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		"mac.example.ts.net,mac2.example.ts.net:8443": "",
		"tag:rex":                 "TAILSCALE_OAUTH_CLIENT_ID",
		"tag:7rex":                "a Tailscale tag",
		"https://mac.example.net": "host or host:port",
		"mac.example.ts.net:abc":  "host or host:port",
		"mac.example.ts.net?x=1":  "host or host:port",
		"mac.example.ts.net:0":    "host or host:port",
		":8443":                   "host or host:port",
		"[fd7a::1]:443":           "",
	} {
		set := SettingsFrom(func(k string) string { return map[string]string{"TAHOMA_REX_SERVERS": value}[k] })
		if err := set.Validate(); (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("TAHOMA_REX_SERVERS=%s: Validate = %v, want %q", value, err, want)
		}
	}
	set := SettingsFrom(func(k string) string {
		return map[string]string{"TAHOMA_REX_SERVERS": "tag:rex", "TAILSCALE_OAUTH_CLIENT_ID": "id", "TAILSCALE_OAUTH_CLIENT_SECRET": "secret"}[k]
	})
	if err := set.Validate(); err != nil {
		t.Errorf("a tag with the OAuth client: %v", err)
	}
}

func TestScopeConversationsSetting(t *testing.T) {
	t.Parallel()
	featureVal := func(attrs []any, key string) any {
		for i := 0; i+1 < len(attrs); i += 2 {
			if attrs[i] == key {
				return attrs[i+1]
			}
		}
		return nil
	}
	def := SettingsFrom(func(string) string { return "" })
	if def.ScopeConversations {
		t.Fatal("default ScopeConversations = true, want false")
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("default Validate() = %v, want nil", err)
	}
	if got := featureVal(def.Features(), "scope_conversations"); got != false {
		t.Fatalf("default Features()[scope_conversations] = %v, want false", got)
	}

	for _, val := range []string{"true", "1", "t"} {
		set := SettingsFrom(func(k string) string {
			if k == "TAHOMA_SCOPE_CONVERSATIONS" {
				return val
			}
			return ""
		})
		if !set.ScopeConversations {
			t.Fatalf("TAHOMA_SCOPE_CONVERSATIONS=%q: ScopeConversations = false, want true", val)
		}
		if err := set.Validate(); err != nil {
			t.Fatalf("TAHOMA_SCOPE_CONVERSATIONS=%q: Validate() = %v", val, err)
		}
		if got := featureVal(set.Features(), "scope_conversations"); got != true {
			t.Fatalf("TAHOMA_SCOPE_CONVERSATIONS=%q: Features()[scope_conversations] = %v, want true", val, got)
		}
	}

	for _, val := range []string{"false", "0", "f"} {
		set := SettingsFrom(func(k string) string {
			if k == "TAHOMA_SCOPE_CONVERSATIONS" {
				return val
			}
			return ""
		})
		if set.ScopeConversations {
			t.Fatalf("TAHOMA_SCOPE_CONVERSATIONS=%q: ScopeConversations = true, want false", val)
		}
		if err := set.Validate(); err != nil {
			t.Fatalf("TAHOMA_SCOPE_CONVERSATIONS=%q: Validate() = %v", val, err)
		}
	}

	for _, badVal := range []string{"maybe", "yes"} {
		bad := SettingsFrom(func(k string) string {
			if k == "TAHOMA_SCOPE_CONVERSATIONS" {
				return badVal
			}
			return ""
		})
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_SCOPE_CONVERSATIONS") {
			t.Fatalf("invalid TAHOMA_SCOPE_CONVERSATIONS=%q Validate() = %v, want TAHOMA_SCOPE_CONVERSATIONS error", badVal, err)
		}
	}
}
