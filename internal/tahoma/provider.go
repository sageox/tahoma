package tahoma

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sageox/tahoma/internal/sandbox"
)

// Some services have no MCP server to sign a coworker in to, or do not let a client
// register itself. A connection to one of them is a sign-in Tahoma does with its own
// pre-registered OAuth client ("kind": "google"): Tahoma keeps the refresh token and
// hands a turn a short-lived access token. When the service has an MCP server that
// takes that token, the proxy also reaches it for the coworker (upstream in connect.go).

// oauthProvider is one such service.
type oauthProvider struct {
	Kind       string            // the connection kind that uses it
	AuthURL    string            // where the person signs in
	TokenURL   string            // where a code or refresh token becomes an access token
	RevokeURL  string            // where a grant is invalidated
	Scope      string            // what the grant allows
	AuthParams map[string]string // extra authorization parameters the service needs
	Env        string            // the sandbox variable a turn gets the access token in
	MCP        string            // the service's own MCP server, which takes that access token; "" when it has none
	Grants     string            // what the person is granting, as one plain phrase
}

// oauthProviders is Tahoma's list of these services, by connection id, beside
// knownMCP. The scope is part of a row so a narrower connection is one more row.
var oauthProviders = map[string]oauthProvider{
	"google-drive": {
		Kind:       "google",
		AuthURL:    "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:   "https://oauth2.googleapis.com/token",
		RevokeURL:  "https://oauth2.googleapis.com/revoke",
		Scope:      "https://www.googleapis.com/auth/drive",
		AuthParams: map[string]string{"access_type": "offline", "prompt": "consent"}, // without these Google may send no refresh token
		Env:        "GOOGLE_ACCESS_TOKEN",
		MCP:        "https://drivemcp.googleapis.com/mcp/v1", // developers.google.com/workspace/drive/api/guides/configure-mcp-server
		Grants:     "see, change and delete all the Google Drive files of the account you sign in with",
	},
}

// providerOf is the provider row c uses: its id is on the list and its kind is the row's.
func (s *Server) providerOf(c Connection) (oauthProvider, bool) {
	p, ok := s.providersMap()[c.ID]
	return p, ok && p.Kind == c.Kind
}

// pendingConnection rebuilds the connection a pending sign-in is for. A provider
// connection has no URL.
func (s *Server) pendingConnection(conn, mcpURL string) Connection {
	if p, ok := s.providersMap()[conn]; ok && mcpURL == "" {
		return Connection{ID: conn, Kind: p.Kind}
	}
	return Connection{ID: conn, Kind: "oauth", URL: mcpURL}
}

// errProviderOnMachine is why a provider connection is not for a machine sandbox: a
// machine's commands are stored in the database with their environment while they run
// (machineBox.Exec), and the token must not be stored. Like aws_role's rule.
var errProviderOnMachine = forUser(errors.New("a google connection cannot be used with sandbox machine: a machine's commands are queued in Tahoma's database with their environment, and the access token must not be stored"))

// errProviderNotSetUp says what to set when Tahoma has no OAuth client for p.
func errProviderNotSetUp(p oauthProvider) error {
	if p.Kind == "google" {
		return forUser(errors.New("Google sign-in is not set up on this tahoma: set GOOGLE_OAUTH_CLIENT_ID and GOOGLE_OAUTH_CLIENT_SECRET to a Google OAuth client (type Web application) whose redirect URI is this Tahoma's /oauth/callback"))
	}
	return forUserf("%s sign-in is not set up on this tahoma", p.Kind)
}

// providerServer is what p's sign-in needs, with no request to anyone: the fixed
// endpoints and Tahoma's own client.
func (s *Server) providerServer(p oauthProvider) (oauthServer, error) {
	id, secret := "", ""
	if p.Kind == "google" {
		id, secret = s.Set.GoogleClientID, s.Set.GoogleClientSecret
	}
	if id == "" || secret == "" {
		return oauthServer{}, errProviderNotSetUp(p)
	}
	return oauthServer{AuthURL: p.AuthURL, TokenURL: p.TokenURL, RevokeURL: p.RevokeURL, ClientID: id, ClientSecret: secret, Scope: p.Scope}, nil
}

// addProviderConnection adds the provider connection name to the coworker's config,
// unless it is there, and returns a sign-in link for the person by.
func (s *Server) addProviderConnection(coworker, name, by string, run int64) (string, error) {
	if coworker == "tahoma" {
		return "", errRootConfigInCode
	}
	if err := s.requireRemotePublicURL(by); err != nil {
		return "", err
	}
	conn := Connection{ID: name, Kind: s.providersMap()[name].Kind}
	p, ok := s.providerOf(conn)
	if !ok {
		return "", forUserf("%s is not a sign-in Tahoma knows", name)
	}
	// Before any config changes, so a Tahoma that cannot sign in leaves no entry behind.
	if _, err := s.providerServer(p); err != nil {
		return "", err
	}
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return "", coworkerErr(coworker, err)
	}
	cfg, _ := s.S.Config(coworker, cw.Revision)
	if tr, _ := sandbox.TraitsOf(cfg.Sandbox); tr.QueuedEnv { // Revise does not validate
		return "", errProviderOnMachine
	}
	if i := cfg.connectionIndex(name); i < 0 {
		cfg.Connections = append(cfg.Connections, conn)
		if _, err := s.S.Revise(coworker, by, "connect "+name, cfg); err != nil {
			return "", err
		}
	} else if c := cfg.Connections[i]; c.Kind != p.Kind {
		return "", forUserf("%s is already a %q connection", name, c.Kind)
	}
	return s.startConnect(coworker, conn, by, run)
}

// providerSignInText goes with a provider's sign-in link. It says what is granted and
// that the coworker acts as whoever signs in, so the signer knows.
func providerSignInText(coworker, name string, p oauthProvider, link string) string {
	return fmt.Sprintf("Connect %s to %s (private, one use, 30 minutes): %s\nSigning in lets %s %s. It acts as the account that signs in, so sign in with the one it should use.",
		coworker, name, link, coworker, strings.TrimSuffix(p.Grants, "."))
}

// isProvider says whether c is a provider connection.
func (s *Server) isProvider(c Connection) bool {
	_, ok := s.providerOf(c)
	return ok
}
