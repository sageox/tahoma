package tahoma

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
)

// OAuth connections ("kind": "oauth") sign a coworker in to a service's own MCP
// server, as the MCP authorization spec describes: Tahoma finds the server's
// authorization server, registers itself as a client there, and sends a person a
// sign-in link. The resulting grant belongs to that one coworker, records who
// approved it, and is stored sealed; the proxy adds it to each call, refreshing it as
// needed. No broker sits in between.

// oauthGrant is what a coworker holds for one connection. The client it was issued
// to travels with it, so refresh and revoke never depend on a later registration.
type oauthGrant struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	TokenURL     string `json:"token_url"`
	RevokeURL    string `json:"revoke_url,omitempty"`
	Resource     string `json:"resource"`
	Access       string `json:"access"`
	Refresh      string `json:"refresh,omitempty"`
	Expiry       int64  `json:"expiry,omitempty"` // unix seconds; 0 = no expiry given
}

// oauthServer is what discovery and registration learn about one MCP server.
type oauthServer struct {
	Issuer       string `json:"issuer,omitempty"`
	IssRequired  bool   `json:"iss_required,omitempty"`
	AuthURL      string `json:"auth_url"`
	TokenURL     string `json:"token_url"`
	RevokeURL    string `json:"revoke_url,omitempty"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	Scope        string `json:"scope,omitempty"` // what the resource says it supports
}

func (s *Server) redirectURI() string { return s.Set.PublicURL + "/oauth/callback" }

func (s *Server) loadCachedOAuthServer(ctx context.Context, pol connPolicy, mcpURL string, requireIssuer bool) (oauthServer, bool) {
	var srv oauthServer
	raw := s.S.KV("oauth.server." + mcpURL)
	if raw == "" || json.Unmarshal([]byte(raw), &srv) != nil {
		return oauthServer{}, false
	}
	if requireIssuer && srv.Issuer == "" || !requireIssuer && srv.ClientID == "" {
		return oauthServer{}, false
	}
	if !validAuthURL(srv.AuthURL) {
		return oauthServer{}, false
	}
	if _, err := pol.checkSchemeURL(srv.AuthURL); err != nil || pol.checkURL(ctx, srv.TokenURL) != nil {
		return oauthServer{}, false
	}
	return srv, true
}

func (s *Server) cachedOAuthServer(ctx context.Context, mcpURL string) (oauthServer, bool) {
	return s.loadCachedOAuthServer(ctx, s.connPolicyFor(mcpURL), mcpURL, false)
}

// oauthServerFor is what signing in to connection c uses. A provider connection gets
// its fixed endpoints and Tahoma's own client, with no request. Any other discovers
// c.URL's authorization server and registers Tahoma with it, once per server; the
// result is kept in kv.
func (s *Server) oauthServerFor(c Connection) (oauthServer, error) {
	if p, ok := s.providerOf(c); ok {
		return s.providerServer(p)
	}
	mcpURL := c.URL
	key := "oauth.server." + mcpURL
	pol := s.connPolicyFor(mcpURL)
	if srv, ok := s.loadCachedOAuthServer(context.Background(), pol, mcpURL, true); ok {
		return srv, nil
	}
	var srv oauthServer
	client := s.connClientForPolicy(pol)
	issuer, scopes, err := s.authorizationServerWith(client, mcpURL)
	if err != nil {
		return srv, err
	}
	type oauthMeta struct {
		Issuer       string `json:"issuer"`
		IssSupported bool   `json:"authorization_response_iss_parameter_supported"`
		AuthURL      string `json:"authorization_endpoint"`
		TokenURL     string `json:"token_endpoint"`
		RegisterURL  string `json:"registration_endpoint"`
		RevokeURL    string `json:"revocation_endpoint"`
	}
	var meta oauthMeta
	if err := s.getJSON(client, wellKnown(issuer, "oauth-authorization-server"), &meta); err != nil || meta.TokenURL == "" {
		meta = oauthMeta{}
		if err := s.getJSON(client, wellKnown(issuer, "openid-configuration"), &meta); err != nil || meta.TokenURL == "" {
			return srv, &upstreamHTTPError{op: "oauth metadata", host: sanitizedHost(issuer), err: err}
		}
	}
	expectedIssuer := issuer
	if meta.Issuer != "" {
		if meta.Issuer != issuer {
			return srv, fmt.Errorf("OAuth metadata issuer %q does not match %q", meta.Issuer, issuer)
		}
		expectedIssuer = meta.Issuer
	}
	if meta.RegisterURL == "" {
		return srv, forUserf("%s does not allow clients to register themselves; this service needs an OAuth app set up by hand", sanitizedHost(issuer))
	}
	if !validAuthURL(meta.AuthURL) {
		return srv, fmt.Errorf("invalid authorization endpoint at %s", issuer)
	}
	if _, err := pol.checkSchemeURL(meta.AuthURL); err != nil {
		return srv, fmt.Errorf("invalid authorization endpoint: %w", err)
	}
	if err := pol.checkURL(context.Background(), meta.TokenURL); err != nil {
		return srv, fmt.Errorf("invalid token endpoint: %w", err)
	}
	body, _ := json.Marshal(map[string]any{
		"client_name": "tahoma", "redirect_uris": []string{s.redirectURI()},
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	resp, err := client.Post(meta.RegisterURL, "application/json", strings.NewReader(string(body)))
	if err != nil {
		return srv, err
	}
	defer resp.Body.Close()
	var reg struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reg); err != nil || reg.ClientID == "" {
		return srv, &upstreamHTTPError{op: "oauth register", host: sanitizedHost(issuer), status: resp.StatusCode, err: err}
	}
	srv = oauthServer{Issuer: expectedIssuer, IssRequired: meta.IssSupported, AuthURL: meta.AuthURL, TokenURL: meta.TokenURL, RevokeURL: meta.RevokeURL, ClientID: reg.ClientID, ClientSecret: reg.ClientSecret,
		Scope: strings.Join(scopes, " ")}
	b, _ := json.Marshal(srv)
	if len(b) > 64<<10 {
		return oauthServer{}, &upstreamHTTPError{op: "oauth register", host: sanitizedHost(issuer), status: resp.StatusCode, err: errors.New("registration response too large")}
	}
	s.S.SetKV(key, string(b))
	return srv, nil
}

// authorizationServerWith finds the issuer that protects mcpURL, and the scopes the
// resource supports: from its protected-resource metadata, or the MCP server's own
// origin for servers that predate it.
func (s *Server) authorizationServerWith(client *http.Client, mcpURL string) (string, []string, error) {
	u, err := url.Parse(mcpURL)
	if err != nil || u.Host == "" {
		return "", nil, forUser(errors.New("bad MCP URL"))
	}
	var prm struct {
		AuthorizationServers []string `json:"authorization_servers"`
		Scopes               []string `json:"scopes_supported"`
	}
	candidates := []string{}
	if resp, err := client.Get(mcpURL); err == nil {
		resp.Body.Close()
		if m := resourceMetadata(resp.Header.Get("WWW-Authenticate")); m != "" {
			candidates = append(candidates, m)
		}
	}
	origin := u.Scheme + "://" + u.Host
	candidates = append(candidates, origin+"/.well-known/oauth-protected-resource"+strings.TrimRight(u.Path, "/"),
		origin+"/.well-known/oauth-protected-resource")
	for _, c := range candidates {
		if s.getJSON(client, c, &prm) == nil && len(prm.AuthorizationServers) > 0 {
			return prm.AuthorizationServers[0], prm.Scopes, nil
		}
	}
	return origin, nil, nil
}

func resourceMetadata(h string) string {
	_, rest, ok := strings.Cut(h, `resource_metadata="`)
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(rest, `"`)
	return v
}

// wellKnown builds an RFC 8414 metadata URL, which goes between host and path.
func wellKnown(issuer, name string) string {
	u, err := url.Parse(issuer)
	if err != nil {
		return issuer
	}
	return u.Scheme + "://" + u.Host + "/.well-known/" + name + strings.TrimRight(u.Path, "/")
}

func (s *Server) getJSON(client *http.Client, u string, v any) error {
	resp, err := client.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return &upstreamHTTPError{op: "oauth get", host: sanitizedHost(u), status: resp.StatusCode}
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

func (s *Server) pinPendingOAuthServer(state string, srv oauthServer) error {
	return s.pinPendingOAuthServerTx(s.S.DB, state, srv)
}

func (s *Server) pinPendingOAuthServerTx(q sqlExecer, state string, srv oauthServer) error {
	raw, err := json.Marshal(srv)
	if err != nil {
		return err
	}
	sealed := base64.StdEncoding.EncodeToString(s.S.seal("oauth.pending/"+state, raw))
	_, err = q.Exec(`INSERT INTO kv (k, v) VALUES (?,?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, "oauth.pending."+state, sealed)
	return err
}

type pendingCoworkerBinding struct {
	Born     int64  `json:"born"`
	Instance string `json:"instance,omitempty"`
	// Run is the turn that asked for the sign-in, whose conversation a finished sign-in
	// wakes (handleOAuthCallback); 0 for one started on the dashboard's Access tab.
	Run int64 `json:"run,omitempty"`
}

func pendingCoworkerKey(stateHash string) string {
	return "oauth.pending.cw." + stateHash
}

func coworkerInstanceKey(coworker string) string {
	return "coworker.instance." + coworker
}

var errCoworkerReplaced = errors.New("coworker was deleted or replaced during sign-in")

func (s *Server) pinPendingCoworkerTx(q sqlExecer, stateHash string, b pendingCoworkerBinding) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	sealed := base64.StdEncoding.EncodeToString(s.S.seal("oauth.pending.cw/"+stateHash, raw))
	_, err = q.Exec(`INSERT INTO kv (k, v) VALUES (?,?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, pendingCoworkerKey(stateHash), sealed)
	return err
}

func (s *Server) loadPendingCoworkerBindingTx(tx Tx, stateHash string) (pendingCoworkerBinding, bool, error) {
	key := pendingCoworkerKey(stateHash)
	var encoded string
	err := tx.QueryRow(`DELETE FROM kv WHERE k = ? RETURNING v`, key).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && encoded == "") {
		return pendingCoworkerBinding{}, false, nil
	}
	if err != nil {
		return pendingCoworkerBinding{}, false, err
	}
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return pendingCoworkerBinding{}, false, errCoworkerReplaced
	}
	raw, err := s.S.open("oauth.pending.cw/"+stateHash, sealed)
	if err != nil {
		return pendingCoworkerBinding{}, false, errCoworkerReplaced
	}
	var b pendingCoworkerBinding
	if json.Unmarshal(raw, &b) != nil || (b.Born <= 0 && b.Instance == "") {
		return pendingCoworkerBinding{}, false, errCoworkerReplaced
	}
	return b, true, nil
}

type refreshLockRecord struct {
	LockKey string `json:"lock_key"`
	Lease   int64  `json:"lease,omitempty"`
	ID      int64  `json:"id,omitempty"`
}

func refreshLockKey(cwInst, conn string) string {
	return "oauth.refresh_lock." + cwInst + "." + conn
}

func coworkerInst(q sqlRowQueryer, coworker string) (string, error) {
	var cwInst string
	err := q.QueryRow(`SELECT v FROM kv WHERE k = ?`, coworkerInstanceKey(coworker)).Scan(&cwInst)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return cwInst, err
}

func (s *Server) ensureCoworkerInst(coworker string) (string, error) {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if missing, err := lockCoworkersShare(tx, coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", noCoworker(missing)
		}
		return "", err
	}
	cwInst, err := s.ensureCoworkerInstTx(tx, coworker)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return cwInst, nil
}

// resolveCoworkerByInstLockedTx locates the current coworker ID for cwInst and locks its
// coworkers row FOR SHARE within tx so concurrent renames or deletions cannot swap slugs mid-read.
func (s *Server) resolveCoworkerByInstLockedTx(tx Tx, cwInst string) (string, bool, error) {
	if cwInst == "" {
		return "", false, nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		var instKey string
		findErr := tx.QueryRow(`SELECT k FROM kv WHERE k LIKE 'coworker.instance.%' AND v = ? LIMIT 1`, cwInst).Scan(&instKey)
		if findErr != nil {
			if errors.Is(findErr, sql.ErrNoRows) {
				return "", false, nil
			}
			return "", false, findErr
		}
		if strings.HasPrefix(instKey, "coworker.instance.") {
			cand := strings.TrimPrefix(instKey, "coworker.instance.")
			if _, lErr := lockCoworkersShare(tx, cand); lErr == nil {
				if verified, vErr := coworkerInst(tx, cand); vErr == nil && verified == cwInst {
					return cand, true, nil
				}
			} else if !errors.Is(lErr, sql.ErrNoRows) {
				return "", false, lErr
			}
			continue
		}
		break
	}
	return "", false, nil
}

func (s *Server) resolveCoworkerByInst(q queryBeginner, cwInst string) (string, bool, error) {
	tx, err := q.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	cw, ok, err := s.resolveCoworkerByInstLockedTx(tx, cwInst)
	if err != nil || !ok {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return cw, true, nil
}

func (s *Server) ensureCoworkerInstTx(tx Tx, coworker string) (string, error) {
	instTok, _ := RandomToken()
	if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`, coworkerInstanceKey(coworker), instTok); err != nil {
		return "", err
	}
	return coworkerInst(tx, coworker)
}

func (s *Server) readRefreshLockTx(tx Tx, cwInst, conn string) (refreshLockRecord, bool) {
	if cwInst == "" || conn == "" {
		return refreshLockRecord{}, false
	}
	var raw string
	if tx.QueryRow(`SELECT v FROM kv WHERE k = ?`, refreshLockKey(cwInst, conn)).Scan(&raw) != nil || raw == "" {
		return refreshLockRecord{}, false
	}
	var rec refreshLockRecord
	if json.Unmarshal([]byte(raw), &rec) != nil || rec.LockKey == "" {
		return refreshLockRecord{}, false
	}
	return rec, true
}

func (s *Server) aliasLockHeldTx(tx Tx, alias string) bool {
	var locked bool
	if err := tx.QueryRow(`SELECT pg_try_advisory_xact_lock(hashtext(?))`, alias).Scan(&locked); err != nil {
		return true
	}
	return !locked
}

func (s *Server) loadPendingOAuthServer(state string, consume bool) (oauthServer, bool) {
	key := "oauth.pending." + state
	encoded := s.S.KV(key)
	if consume && encoded != "" {
		s.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, key)
	}
	if encoded == "" {
		return oauthServer{}, false
	}
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return oauthServer{}, false
	}
	raw, err := s.S.open("oauth.pending/"+state, sealed)
	if err != nil {
		return oauthServer{}, false
	}
	var srv oauthServer
	if json.Unmarshal(raw, &srv) != nil || srv.TokenURL == "" {
		return oauthServer{}, false
	}
	return srv, true
}

// startConnect makes a one-time sign-in link for coworker's connection conn. The
// person who opens it signs in as themselves; the grant is recorded as theirs.
func (s *Server) startConnect(coworker string, c Connection, requestedBy string, run int64) (string, error) {
	if err := s.requireRemotePublicURL(requestedBy); err != nil {
		return "", err
	}
	srv, err := s.oauthServerFor(c)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	state, stateHash := RandomToken()
	verifier, _ := RandomToken()
	instTok, _ := RandomToken()
	pinned := []byte{}
	_, isProvider := s.providerOf(c)
	if !isProvider {
		b, _ := json.Marshal(srv)
		pinned = s.S.seal("oauth-pending/"+stateHash, b)
	}
	tx, err := s.S.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var born int64
	if err := tx.QueryRow(`SELECT created_at FROM coworkers WHERE id = ? FOR SHARE`, coworker).Scan(&born); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", noCoworker(coworker)
		}
		return "", err
	}
	_, _ = tx.Exec(`DELETE FROM kv WHERE k IN (SELECT 'oauth.pending.' || state FROM oauth_pending WHERE expires_at < ?)`, now)
	_, _ = tx.Exec(`DELETE FROM kv WHERE k IN (SELECT 'oauth.pending.cw.' || state FROM oauth_pending WHERE expires_at < ?)`, now)
	_, _ = tx.Exec(`DELETE FROM oauth_pending WHERE expires_at < ?`, now)
	if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`, coworkerInstanceKey(coworker), instTok); err != nil {
		return "", err
	}
	var inst string
	if err := tx.QueryRow(`SELECT v FROM kv WHERE k = ?`, coworkerInstanceKey(coworker)).Scan(&inst); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at, server) VALUES (?,?,?,?,?,?,?,?)`,
		stateHash, coworker, c.ID, c.URL, verifier, requestedBy, now+int64((30*time.Minute).Seconds()), pinned); err != nil {
		return "", err
	}
	if err := s.pinPendingCoworkerTx(tx, stateHash, pendingCoworkerBinding{Born: born, Instance: inst, Run: run}); err != nil {
		return "", err
	}
	if !isProvider {
		if err := s.pinPendingOAuthServerTx(tx, stateHash, srv); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return s.Set.PublicURL + "/connect/" + state, nil
}

// knownServer is an MCP server on Tahoma's list. Token is set for a server that
// takes a token instead of a sign-in: it names the coworker secret that goes to the
// server as a bearer token.
type knownServer struct{ URL, Token string }

// knownMCP is Tahoma's list of MCP servers: connect takes just a listed service's
// name, and nobody is asked to confirm its URL. Each one without a Token accepts
// Tahoma's self-registration. The comments say where each URL comes from.
var knownMCP = map[string]knownServer{
	"atlassian": {URL: "https://mcp.atlassian.com/v2/mcp"}, // official MCP registry: com.atlassian/atlassian-mcp-server
	"attio":     {URL: "https://mcp.attio.com/mcp"},        // Attio's own domain; not in the registry
	// A Devin service user's API key (cog_…), which every coworker shares when
	// TAHOMA_SANDBOX_ENV names it, as it does ANTHROPIC_API_KEY. A key, because Devin's
	// OAuth server has no registration endpoint, which Tahoma's sign-in needs.
	"devin": {URL: "https://mcp.devin.ai/mcp", Token: "DEVIN_API_KEY"}, // docs.devin.ai/work-with-devin/devin-mcp; not in the registry
	// The coworker's GITHUB_TOKEN, which its git and gh use already.
	"github":    {URL: "https://api.githubcopilot.com/mcp/", Token: "GITHUB_TOKEN"}, // official MCP registry: io.github.github/github-mcp-server
	"honeycomb": {URL: "https://mcp.honeycomb.io/mcp"},                              // official MCP registry: io.honeycomb/mcp
	"linear":    {URL: "https://mcp.linear.app/mcp"},                                // official MCP registry: app.linear/linear
	"notion":    {URL: "https://mcp.notion.com/mcp"},                                // official MCP registry: com.notion/mcp
	"posthog":   {URL: "https://mcp.posthog.com/mcp"},                               // official MCP registry: io.github.PostHog/mcp
	"sageox":    {URL: "https://sageox.ai/mcp"},                                     // SageOx's own
	"sentry":    {URL: "https://mcp.sentry.dev/mcp"},                                // official MCP registry: io.github.getsentry/sentry-mcp
	// Not an environment-style name, so the key goes to the proxy only, not into the sandbox.
	"vexa": {URL: "https://api.cloud.vexa.ai/mcp", Token: "vexa.key"}, // official MCP registry: ai.vexa/vexa
}

// addTokenConnection adds the listed server srv, which takes a token, to the
// coworker's config as connection name, unless one of that name is there.
func (s *Server) addTokenConnection(coworker, name string, srv knownServer, by string) (Connection, error) {
	c := Connection{ID: name, Kind: "mcp", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer secret:" + srv.Token}}
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return c, coworkerErr(coworker, err)
	}
	cfg, _ := s.S.Config(coworker, cw.Revision)
	if cfg.connectionIndex(name) < 0 {
		cfg.Connections = append(cfg.Connections, c)
		if _, err := s.S.Revise(coworker, by, "connect "+name, cfg); err != nil {
			return c, err
		}
	}
	return c, nil
}

// connectWithKeys is connect for a connection that sends stored keys ("secret:NAME"
// headers): it says whether they are all set, and sends the person who asked a
// private link to paste each one that is not. It never asks for Tahoma's own Slack
// credentials, which the proxy will not send, or for a variable that changes how
// programs run, which request_secret refuses too.
func (s *Server) connectWithKeys(run Run, cw Coworker, c Connection) (string, error) {
	var names, missing []string
	for _, v := range c.Headers {
		if _, n, ok := headerSecret(v); ok {
			names = append(names, n)
			if _, found := s.secretFor(cw.ID, n); !found {
				missing = append(missing, n)
			}
		}
	}
	if len(missing) == 0 {
		if len(names) == 0 {
			return fmt.Sprintf("%s is connected. Its tools are available from the next turn.", c.ID), nil
		}
		return fmt.Sprintf("%s is connected with %s's %s. Its tools are available from the next turn.", c.ID, cw.Name, strings.Join(names, " and ")), nil
	}
	for _, n := range missing {
		if strings.HasPrefix(n, "slack.") || (envName.MatchString(n) && unsafeEnv(n)) {
			return "", forUserf("%s needs %s, which a person sets from the dashboard rather than on a link", c.ID, n)
		}
	}
	for _, n := range missing {
		why := fmt.Sprintf("the key %s's %s connection sends to %s", cw.Name, c.ID, mcpHost(c.URL))
		if err := s.askForSecret(run, cw.ID, n, why); err != nil {
			return "", fmt.Errorf("could not ask for %s: %w", n, err)
		}
	}
	return fmt.Sprintf("Asked the person to paste %s for %s %s. When they save it, a new message tells you, and its tools work from that turn on.", strings.Join(missing, " and "), c.ID, secretPlace(run)), nil
}

// disconnect cuts one coworker off from a connection. A sign-in is revoked
// (revokeGrant). A connection that sends a stored key is removed from the coworker's
// config, from its next turn; the key stays, as it may be shared with other coworkers
// or used by the sandbox's git and gh.
func (s *Server) disconnect(coworker, conn, actor string) (string, error) {
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return "", coworkerErr(coworker, err)
	}
	cfg, _ := s.S.Config(coworker, cw.Revision)
	i := cfg.connectionIndex(conn)
	if i < 0 || cfg.Connections[i].Kind == "oauth" || s.isProvider(cfg.Connections[i]) {
		confirmed, err := s.revokeGrant(coworker, conn, actor)
		switch {
		case errors.Is(err, errGrantBusy):
			return fmt.Sprintf("Removed %s's sign-in to %s from tahoma; upstream revocation will finish when the active renewal completes.", coworker, conn), nil
		case err != nil:
			return "", err
		case confirmed:
			return fmt.Sprintf("Revoked %s's access to %s.", coworker, conn), nil
		case i >= 0 && s.isProvider(cfg.Connections[i]):
			return fmt.Sprintf("Removed %s's sign-in to %s from tahoma, but Google did not confirm the revoke; remove Tahoma's access at https://myaccount.google.com/permissions to be sure.", coworker, conn), nil
		}
		return fmt.Sprintf("Removed %s's sign-in to %s from tahoma, but the service did not confirm the revoke; remove Tahoma's access in the service's own settings to be sure.", coworker, conn), nil
	}
	cfg.Connections = slices.Delete(cfg.Connections, i, i+1)
	if _, err := s.S.Revise(coworker, actor, "disconnect "+conn, cfg); err != nil {
		return "", err
	}
	s.S.Audit(actor, coworker, "revoke", conn)
	return fmt.Sprintf("Removed %s from %s's connections, from its next turn. The key it sent stays stored.", conn, cw.Name), nil
}

// addConnection adds an oauth connection named name, to mcpURL, to the coworker's
// config, once Tahoma has found the URL's sign-in server and registered with it, and
// returns a sign-in link for the person by.
func (s *Server) addConnection(coworker, name, mcpURL, by string, run int64) (string, error) {
	// Adding one makes a revision, which Revise refuses the root; refused here first, it
	// costs no request to the server, which can take seconds or fail.
	if coworker == "tahoma" {
		return "", errRootConfigInCode
	}
	if err := s.requireRemotePublicURL(by); err != nil {
		return "", err
	}
	if err := s.policy.checkURL(context.Background(), mcpURL); err != nil {
		return "", err
	}
	if _, err := s.oauthServerFor(Connection{ID: name, Kind: "oauth", URL: mcpURL}); err != nil {
		return "", err
	}
	// Read after the check, which can take seconds, so a revision saved meanwhile is kept.
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return "", coworkerErr(coworker, err)
	}
	cfg, _ := s.S.Config(coworker, cw.Revision)
	conn := Connection{ID: name, Kind: "oauth", URL: mcpURL}
	if i := cfg.connectionIndex(name); i < 0 {
		cfg.Connections = append(cfg.Connections, conn)
		if _, err := s.S.Revise(coworker, by, "connect "+name, cfg); err != nil {
			return "", err
		}
	} else if c := cfg.Connections[i]; c.Kind != "oauth" || c.URL != mcpURL {
		return "", forUserf("%s is already set to %s", name, sanitizedHost(c.URL))
	}
	return s.startConnect(coworker, conn, by, run)
}

// signInText goes with a sign-in link. It names the MCP server's host, so a wrong one
// can be spotted before signing in.
func signInText(coworker, name, mcpURL, link string) string {
	return fmt.Sprintf("Connect %s to %s at %s (private, one use, 30 minutes): %s", coworker, name, mcpHost(mcpURL), link)
}

// mcpHost is the part of an MCP server's URL a person can recognize.
func mcpHost(mcpURL string) string {
	if u, err := url.Parse(mcpURL); err == nil && u.Host != "" {
		return u.Host
	}
	return mcpURL
}

type connectChoicePayload struct {
	Run  int64  `json:"run,omitempty"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// askToConnect asks the person who started run whether to connect cw to name through
// mcpURL, an MCP server not on Tahoma's list: Connect and Cancel, good for one answer in
// 30 minutes. Tahoma sends nothing to the URL before Connect.
func (s *Server) askToConnect(run Run, cw Coworker, name, mcpURL string) error {
	return s.askApproval(run, pendingConnect, cw.ID, connectChoicePayload{Run: run.ID, Name: name, URL: mcpURL},
		fmt.Sprintf("Connect %s to %s?", cw.Name, name), func(t approvalText) string {
			return fmt.Sprintf("Connect %s to %s through this MCP server?\n%s\nIt is not on Tahoma's list. Press Connect only if %s belongs to %s: "+
				"%s's calls to %s will go there, and you will sign in on the page it names.",
				t.bold(cw.Name), t.bold(name), t.code(mcpURL), t.bold(mcpHost(mcpURL)), t.plain(name), t.plain(cw.Name), t.plain(name))
		})
}

// connectApproval adds the connection on Connect and gives the person its sign-in link: a
// DM from the app the press came to in Slack, a line under the card on the dashboard.
// Cancel wakes the coworker quietly.
var connectApproval = approvalKind{
	yes: "Connect", no: "Cancel", yesID: "connect_mcp", noID: "cancel_mcp", style: "primary",
	apply: func(s *Server, pa pendingAction, a approver) (string, error) {
		var payload connectChoicePayload
		if err := json.Unmarshal(pa.Payload, &payload); err != nil {
			return "", err
		}
		link, err := s.addConnection(pa.Coworker, payload.Name, payload.URL, a.person, payload.Run)
		if err != nil {
			if pub, ok := publicMessage(err); ok {
				return fmt.Sprintf("Could not connect %s to %s: %s", payload.Name, sanitizedHost(payload.URL), pub), nil
			}
			id := s.logInternalError("connect approval failed", err, "coworker", pa.Coworker, "connection", payload.Name)
			return fmt.Sprintf("Could not connect %s to %s; Tahoma's log has why (request %s).", payload.Name, sanitizedHost(payload.URL), id), nil
		}
		name := s.coworkerName(pa.Coworker)
		text := signInText(name, payload.Name, payload.URL, link)
		if a.card {
			if err := s.approvalEvent(payload.Run, map[string]any{"kind": "status", "text": text, "link": link}); err != nil {
				return "", err
			}
			return fmt.Sprintf("Connected %s to %s. Sign in with the link below.", name, payload.Name), nil
		}
		if err := s.slackDM(a.app, a.person, slackEscape(text)); err != nil {
			id := s.logInternalError("sending sign-in link failed", err, "coworker", pa.Coworker, "connection", payload.Name)
			return fmt.Sprintf("Could not send the sign-in link (request %s). Ask again to connect %s.", id, payload.Name), nil
		}
		return fmt.Sprintf("Sent you a DM with the link to sign %s in to %s.", name, payload.Name), nil
	},
	declined: func(s *Server, pa pendingAction, a approver) string {
		var payload connectChoicePayload
		json.Unmarshal(pa.Payload, &payload)
		if run, err := s.S.Run(payload.Run); err == nil {
			s.wakeQuietly(run.Conversation, a.person, fmt.Sprintf("Cancel: %s is not connected to %s.", s.coworkerName(pa.Coworker), payload.Name))
		}
		return fmt.Sprintf("Not connected: nothing was sent to %s.", payload.URL)
	},
	expired: func(s *Server, pa pendingAction) string {
		var payload connectChoicePayload
		json.Unmarshal(pa.Payload, &payload)
		return fmt.Sprintf("This expired. Ask again to connect %s.", payload.Name)
	},
}

// validAuthURL reports whether raw is a non-userinfo HTTPS authorization URL (or a
// loopback HTTP URL in tests), preventing relative or script redirects from OAuth metadata.
func validAuthURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	h := u.Hostname()
	return u.Scheme == "http" && (h == "127.0.0.1" || h == "localhost" || h == "::1")
}

var connectStartPage = template.Must(template.New("connect").Parse(`<!doctype html><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>Connect {{.Coworker}} to {{.Conn}}</title>
` + linkPageStyle + `
<h1>Connect {{.Coworker}} to {{.Conn}}</h1>
<p>Connecting {{.Coworker}} to {{.Conn}}{{if .Host}}, the MCP server at {{.Host}}{{end}}{{if .RequestedBy}}, requested by {{.RequestedBy}}{{end}}.</p>
{{if .SignIn}}<p>Continue takes you to sign in at {{.SignIn}}.</p>
{{end}}{{if .Grants}}<p>Signing in lets {{.Coworker}} {{.Grants}}, and gives its sandbox access tokens for that account.</p>
{{end}}<p>This is a one-use bearer link. Press Continue to sign in.</p>
<form method="post"><button>Continue</button></form>`))

// asciiHost is raw's host, with its port, as a person should read it before signing in: in
// ASCII, so a lookalike letter from another script shows as the punycode the browser goes
// to (gіthub.example, with a Cyrillic і, is xn--gthub-n2e.example). A name that isn't valid
// is shown with its other letters escaped.
func asciiHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	h, err := normalizeHost(u.Hostname())
	if err != nil {
		h = strings.Trim(strconv.QuoteToASCII(u.Hostname()), `"`)
	}
	if p := u.Port(); p != "" {
		return net.JoinHostPort(h, p)
	}
	return h
}

// Each pending link has its own browser nonce so concurrent sign-ins do not
// overwrite one another. __Host- prevents a sibling host from planting it.
func (s *Server) oauthBrowserCookieName(stateHash string) string {
	name := "tahoma_oauth_" + stateHash
	if s.cookieSecure() {
		return "__Host-" + name
	}
	return name
}

// handleConnectStart shows an interstitial naming the coworker, service, and requester
// on GET/HEAD, and redirects to the service's sign-in page on POST.
func (s *Server) handleConnectStart(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	if !allowLinkMethodAndBody(w, r) {
		return
	}
	state := r.PathValue("state")
	stateHash := HashToken(state)
	var coworker, conn, mcpURL, verifier, requestedBy string
	var exp int64
	var pinned []byte
	err := s.S.DB.QueryRow(`SELECT coworker, conn, url, verifier, requested_by, expires_at, server FROM oauth_pending WHERE state = ?`, stateHash).
		Scan(&coworker, &conn, &mcpURL, &verifier, &requestedBy, &exp, &pinned)
	if err != nil || time.Now().Unix() > exp {
		if err == nil {
			s.loadPendingOAuthServer(stateHash, true)
			// Keep the coworker binding until the pending row is removed.
		}
		http.Error(w, "This link is unknown or expired. Ask the coworker for a new one.", http.StatusGone)
		return
	}
	if r.Method != http.MethodPost {
		cwName := s.coworkerName(coworker)
		// Where the person is about to sign in: a provider's grant in words, or the MCP
		// server's host and the sign-in page's, from the server pinned for this link, which
		// is where Continue goes. A link from before pinning names no sign-in host.
		var grants, host, signIn string
		if p, ok := s.providerOf(s.pendingConnection(conn, mcpURL)); ok {
			grants = strings.TrimSuffix(p.Grants, ".")
		} else {
			host = asciiHost(mcpURL)
			var srv oauthServer
			if raw, err := s.S.open("oauth-pending/"+stateHash, pinned); len(pinned) > 0 && err == nil && json.Unmarshal(raw, &srv) == nil {
				signIn = asciiHost(srv.AuthURL)
			} else if srv, ok := s.loadPendingOAuthServer(stateHash, false); ok {
				signIn = asciiHost(srv.AuthURL)
			}
		}
		// Reopening the link must not invalidate an in-flight sign-in.
		cookieName := s.oauthBrowserCookieName(stateHash)
		if cookie, err := r.Cookie(cookieName); err != nil || len(cookie.Value) != 48 {
			nonce, _ := RandomToken()
			s.setOIDCCookie(w, cookieName, nonce, max(1, int(exp-time.Now().Unix())))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		connectStartPage.Execute(w, map[string]any{
			"Coworker":    cwName,
			"Conn":        conn,
			"Host":        host,
			"SignIn":      signIn,
			"Grants":      grants,
			"RequestedBy": requestedBy,
		})
		return
	}
	// Continue must come from the browser that saw the confirmation page, not a
	// cross-origin form. The signed provider state binds that browser's nonce to
	// this link without exposing the nonce to the provider or storing another row.
	cookie, cookieErr := r.Cookie(s.oauthBrowserCookieName(stateHash))
	if cookieErr != nil || len(cookie.Value) != 48 || http.NewCrossOriginProtection().Check(r) != nil {
		http.Error(w, "Open this connection link in this browser and press Continue to sign in.", http.StatusForbidden)
		return
	}
	state += "." + s.S.SignToken("oauth-browser/"+stateHash, cookie.Value)
	c := s.pendingConnection(conn, mcpURL)
	_, isProvider := s.providerOf(c)
	var srv oauthServer
	if !isProvider && len(pinned) > 0 {
		raw, err := s.S.open("oauth-pending/"+stateHash, pinned)
		if err != nil || json.Unmarshal(raw, &srv) != nil {
			http.Error(w, "This link is invalid. Ask the coworker for a new one.", http.StatusGone)
			return
		}
	} else {
		var ok bool
		if !isProvider {
			srv, ok = s.loadPendingOAuthServer(stateHash, false)
		}
		if !ok {
			srv, err = s.oauthServerFor(c)
			if err != nil {
				s.hideError(w, r, http.StatusBadGateway, "Sign-in could not be started. Ask the coworker for a new link.", err)
				return
			}
			// Links created before server pinning get pinned once on first visit without rewriting on replays.
			if !isProvider {
				b, _ := json.Marshal(srv)
				if _, err := s.S.DB.Exec(`UPDATE oauth_pending SET server = ? WHERE state = ? AND octet_length(server) = 0`, s.S.seal("oauth-pending/"+stateHash, b), stateHash); err != nil {
					s.Log.Warn("pinning OAuth sign-in", "conn", conn, "err", err)
					http.Error(w, "Could not prepare this sign-in. Try again.", http.StatusInternalServerError)
					return
				}
				_ = s.pinPendingOAuthServer(stateHash, srv)
			}
		}
	}
	if !validAuthURL(srv.AuthURL) {
		http.Error(w, "invalid authorization endpoint", http.StatusBadGateway)
		return
	}
	if _, err := s.policy.checkSchemeURL(srv.AuthURL); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {srv.ClientID}, "redirect_uri": {s.redirectURI()},
		"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	// A provider has no resource server to name; its own extra parameters go instead.
	if p, ok := s.providerOf(c); ok {
		for k, v := range p.AuthParams {
			q.Set(k, v)
		}
	} else {
		q.Set("resource", mcpURL)
	}
	if srv.Scope != "" {
		q.Set("scope", srv.Scope)
	}
	sep := "?"
	if strings.Contains(srv.AuthURL, "?") {
		sep = "&"
	}
	http.Redirect(w, r, srv.AuthURL+sep+q.Encode(), http.StatusSeeOther)
}

var connectedPage = template.Must(template.New("connected").Parse(`<!doctype html><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>Connected</title>
` + linkPageStyle + `
{{if .Err}}<h1>Not connected</h1><p class="err">{{.Err}}</p>{{else}}<h1 class="ok">Connected</h1>
{{if .Woken}}<p>{{.Woken}} carries on with {{.Conn}} in the conversation where it asked. You can close this tab.</p>
{{else}}<p>{{.Coworker}} can use {{.Conn}} from its next turn. You can close this tab.</p>{{end}}{{end}}`))

// handleOAuthCallback trades the code for tokens and stores the coworker's grant.
func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	data := map[string]any{}
	defer func() { w.Header().Set("Content-Type", "text/html; charset=utf-8"); connectedPage.Execute(w, data) }()
	q, qErr := url.ParseQuery(r.URL.RawQuery)
	if qErr != nil {
		data["Err"] = "Invalid authorization callback query."
		return
	}
	state, browserTag, _ := strings.Cut(q.Get("state"), ".")
	stateHash := HashToken(state)
	cookie, cookieErr := r.Cookie(s.oauthBrowserCookieName(stateHash))
	if cookieErr != nil || len(cookie.Value) != 48 || !s.S.VerifyToken("oauth-browser/"+stateHash, cookie.Value, browserTag) {
		data["Err"] = "This sign-in is not from this browser. Open the connection link and press Continue in this browser."
		return
	}
	// Failures are audited because only the person signing in sees this page.
	if e := q.Get("error"); e != "" {
		data["Err"] = oauthCallbackError("The service said: %s", e)
		// The link is not used up, so the person can try it again. Expired links are never
		// deleted, and reopening one's callback must not record a new failure.
		var coworker, conn, by string
		if s.S.DB.QueryRow(`SELECT coworker, conn, requested_by FROM oauth_pending WHERE state = ? AND expires_at >= ?`, stateHash, time.Now().Unix()).Scan(&coworker, &conn, &by) == nil {
			s.signInFailed(coworker, conn, data["Err"].(string), by)
		}
		return
	}
	var coworker, conn, mcpURL, verifier, by string
	var exp int64
	var pinned []byte
	var bound pendingCoworkerBinding
	var hasBound bool
	var bindErr error
	// Consume the pending row and its coworker instance binding atomically so a
	// concurrent reaper or callback cannot race between them.
	cbTx, txErr := s.S.DB.Begin()
	if txErr != nil {
		data["Err"] = "Could not verify this sign-in. Try again."
		return
	}
	err := cbTx.QueryRow(`DELETE FROM oauth_pending WHERE state = ? RETURNING coworker, conn, url, verifier, requested_by, expires_at, server`, stateHash).
		Scan(&coworker, &conn, &mcpURL, &verifier, &by, &exp, &pinned)
	if err == nil {
		bound, hasBound, bindErr = s.loadPendingCoworkerBindingTx(cbTx, stateHash)
		if cErr := cbTx.Commit(); cErr != nil {
			_ = cbTx.Rollback()
			data["Err"] = "Could not verify this sign-in. Try again."
			return
		}
		s.setOIDCCookie(w, s.oauthBrowserCookieName(stateHash), "", -1)
	} else {
		_ = cbTx.Rollback()
	}
	if err != nil || time.Now().Unix() > exp {
		if err == nil {
			s.loadPendingOAuthServer(stateHash, true)
		}
		data["Err"] = "This sign-in is unknown, used or expired. Ask the coworker for a new link."
		return
	}
	var boundPtr *pendingCoworkerBinding
	if hasBound {
		boundPtr = &bound
	}
	skipSignInFailed := false
	defer func() {
		if e, _ := data["Err"].(string); e != "" && !skipSignInFailed {
			s.signInFailedBound(coworker, conn, e, by, boundPtr)
		}
	}()
	if bindErr != nil {
		skipSignInFailed = true
		s.loadPendingOAuthServer(stateHash, true)
		data["Err"] = "This sign-in is invalid. Ask the coworker for a new link."
		return
	}
	data["Coworker"], data["Conn"] = coworker, conn
	pending := s.pendingConnection(conn, mcpURL)
	p, isProvider := s.providerOf(pending)
	kvSrv, kvPinned := s.loadPendingOAuthServer(stateHash, true)
	var srv oauthServer
	if isProvider {
		srv, err = s.oauthServerFor(pending)
		if err != nil {
			if pub, ok := publicMessage(err); ok {
				data["Err"] = pub
			} else {
				id := s.logInternalError("oauth callback server lookup failed", err, "coworker", coworker, "connection", conn)
				data["Err"] = fmt.Sprintf("Could not contact the sign-in service (request %s); ask the coworker for a new link.", id)
			}
			return
		}
		if p.Kind == "google" {
			srv.Issuer = "https://accounts.google.com"
		}
	} else if len(pinned) > 0 || kvPinned {
		if len(pinned) > 0 {
			raw, err := s.S.open("oauth-pending/"+stateHash, pinned)
			if err != nil || json.Unmarshal(raw, &srv) != nil {
				data["Err"] = "This sign-in is invalid. Ask the coworker for a new link."
				return
			}
		} else {
			srv = kvSrv
		}
		if err := s.connPolicyFor(mcpURL).checkURL(r.Context(), srv.TokenURL); err != nil {
			id := s.logInternalError("oauth callback token policy check failed", err, "coworker", coworker, "connection", conn)
			data["Err"] = fmt.Sprintf("Could not contact the sign-in service (request %s); ask the coworker for a new link.", id)
			return
		}
	} else {
		var ok bool
		srv, ok = s.cachedOAuthServer(r.Context(), mcpURL)
		if !ok {
			data["Err"] = "This sign-in session needs to be restarted. Ask the coworker for a new link."
			return
		}
	}
	if err := verifyCallbackIssuer(srv, q); err != nil {
		data["Err"] = err.Error()
		return
	}
	g := oauthGrant{ClientID: srv.ClientID, ClientSecret: srv.ClientSecret, TokenURL: srv.TokenURL, RevokeURL: srv.RevokeURL, Resource: mcpURL}
	_, byProvider := s.providerGrant(conn, g)
	if err := g.token(s.oauthClientFor(byProvider, mcpURL), url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")},
		"redirect_uri": {s.redirectURI()}, "code_verifier": {verifier}}); err != nil {
		var rf *refusal
		var up *upstreamHTTPError
		var tc *tokenCodeError
		if errors.As(err, &rf) {
			if rf.code != "invalid_grant" && !s.providerOwned(conn, g) {
				s.forgetOAuthServer(s.S.DB, g.Resource, g.ClientID, g.ClientSecret)
			}
			data["Err"] = oauthCallbackError("The service refused the sign-in (%s). Ask the coworker for a new link.", rf.code)
		} else if errors.As(err, &up) && (up.status == 400 || up.status == 401) {
			code := ""
			if errors.As(err, &tc) {
				code = tc.code
			}
			data["Err"] = oauthCallbackError("The service refused the sign-in (%s). Ask the coworker for a new link.", code)
		} else if pub, ok := publicMessage(err); ok {
			data["Err"] = pub
		} else {
			id := s.logInternalError("oauth callback token exchange failed", err, "coworker", coworker, "connection", conn)
			data["Err"] = fmt.Sprintf("Could not finish signing in (request %s); ask the coworker for a new link.", id)
		}
		return
	}
	if byProvider {
		g = oauthGrant{Access: g.Access, Refresh: g.Refresh, Expiry: g.Expiry} // see providerGrant
	}
	// A sign-in a turn asked for wakes that turn's coworker, as the person who asked: the
	// page doesn't know who signed in, only who it was for. The turn is queued with the
	// grant, so the one never goes without the other.
	var wake *NewRun
	if bound.Run != 0 { // 0: started on the Access tab, or before sign-ins named their turn
		if conv, ok := s.askingConversation(bound.Run); ok {
			text := fmt.Sprintf("%s is signed in to %s now.", s.coworkerName(coworker), conn)
			if conv.Coworker == coworker {
				text = fmt.Sprintf("You are signed in to %s now; you can use it from this turn on.", conn)
			}
			w := carryOn(conv, by, text)
			wake = &w
		}
	}
	if err := s.saveGrantBound(coworker, conn, g, by, boundPtr, wake); err != nil {
		if kvErr := s.queueOrphanRevokeTx(s.S.DB, coworker, conn, by, g); kvErr != nil && s.Log != nil {
			s.Log.Warn("failed to queue orphaned oauth token revocation", "coworker", coworker, "connection", conn, "err", kvErr)
		}
		if errors.Is(err, errCoworkerReplaced) || isNotFound(err) {
			skipSignInFailed = true
			data["Err"] = "Could not save the connection because the coworker is no longer available; ask an administrator to start a new connection."
			return
		}
		id := s.logInternalError("save oauth grant failed", err, "coworker", coworker, "connection", conn)
		data["Err"] = fmt.Sprintf("Could not save the connection (request %s); try signing in again.", id)
		return
	}
	s.S.Audit(by, coworker, "connect", conn)
	if wake != nil {
		s.S.touch(wake.Conversation)
		s.Wake()
		data["Woken"] = s.coworkerName(wake.Coworker)
	}
}

// tokenRequestTimeout bounds a token endpoint call even if a caller configured a client
// with no timeout, so a hanging endpoint cannot hold a grant's advisory lock indefinitely.
const tokenRequestTimeout = 20 * time.Second

// token calls the token endpoint and updates g from the answer.
func (g *oauthGrant) token(client *http.Client, form url.Values) error {
	if !validAuthURL(g.TokenURL) {
		return errors.New("token endpoint URL must use https")
	}
	form.Set("client_id", g.ClientID)
	if g.Resource != "" { // a provider's grant is for no resource server
		form.Set("resource", g.Resource)
	}
	if g.ClientSecret != "" {
		form.Set("client_secret", g.ClientSecret)
	}
	ctx, cancel := context.WithTimeout(context.Background(), tokenRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Refuse redirects so a 307/308 cannot resend codes, refresh tokens, or client secrets elsewhere.
	tokenClient := *client
	tokenClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := tokenClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int64  `json:"expires_in"`
		Error     string `json:"error"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	// An OAuth error answer (RFC 6749 §5.2) that says the grant or the client is dead.
	// Anything else, temporarily_unavailable or a gateway's 401 page with no error code
	// among them, is the endpoint failing to answer, and the grant stays.
	// Never copy resp.Status's raw HTTP reason phrase into errors or connection_state.
	if (resp.StatusCode == 400 || resp.StatusCode == 401) && (out.Error == "invalid_grant" || out.Error == "invalid_client" || out.Error == "unauthorized_client") {
		return &refusal{code: out.Error, text: fmt.Sprintf("%s (token endpoint: %d %s)", errRefused, resp.StatusCode, out.Error)}
	}
	if resp.StatusCode != 200 || out.Access == "" {
		up := &upstreamHTTPError{op: "oauth token", host: sanitizedHost(g.TokenURL), status: resp.StatusCode}
		if code := oauthErrorCode(out.Error); code != "" {
			return &tokenCodeError{err: up, code: code}
		}
		return up
	}
	g.Access = out.Access
	if out.Refresh != "" { // a refresh answer may keep the old refresh token
		g.Refresh = out.Refresh
	}
	g.Expiry = 0
	if out.ExpiresIn > 0 {
		g.Expiry = time.Now().Unix() + out.ExpiresIn
	}
	return nil
}

func (s *Server) queueOrphanRevokeTx(q sqlExecer, coworker, conn, actor string, g oauthGrant) error {
	retID := randRevokeID()
	sealKey := retiredSealKey(retID)
	gb, _ := json.Marshal(g)
	retExpiry := int64(-1)
	if g.Expiry > 0 {
		retExpiry = g.Expiry
	}
	actor = sanitizeText(actor)
	if actor == "" {
		actor = "tahoma"
	}
	ts := now()
	rb, _ := json.Marshal(pendingRevoke{
		Coworker:     coworker,
		Conn:         conn,
		Actor:        actor,
		Sealed:       s.S.seal(sealKey, gb),
		SealKey:      sealKey,
		Expiry:       retExpiry,
		FromEnded:    true,
		LocalAudited: true,
		NextAt:       ts,
		CreatedAt:    ts,
	})
	_, err := q.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)`, pendingRevokeKey(retID), string(rb))
	return err
}

func (s *Server) saveGrant(coworker, conn string, g oauthGrant, by string) error {
	return s.saveGrantBound(coworker, conn, g, by, nil, nil)
}

// saveGrantBound stores coworker's grant for conn, signed in by by, if the coworker is still
// the one bound (bound, or nil for any), with wake, when not nil, queued in the same
// transaction.
func (s *Server) saveGrantBound(coworker, conn string, g oauthGrant, by string, bound *pendingCoworkerBinding, wake *NewRun) error {
	b, _ := json.Marshal(g)
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock the coworker row before acquiring the grant lock or writing grants so
	// DeleteCoworker and RenameCoworker (which lock coworkers first) cannot race.
	var cwCreatedAt int64
	if err := tx.QueryRow(`SELECT created_at FROM coworkers WHERE id = ? FOR SHARE`, coworker).Scan(&cwCreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return noCoworker(coworker)
		}
		return err
	}
	if bound != nil {
		if bound.Born > 0 && cwCreatedAt != bound.Born {
			return errCoworkerReplaced
		}
		if bound.Instance != "" {
			var curInst string
			if qErr := tx.QueryRow(`SELECT v FROM kv WHERE k = ?`, coworkerInstanceKey(coworker)).Scan(&curInst); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
				return qErr
			}
			if curInst != bound.Instance {
				return errCoworkerReplaced
			}
		}
	}
	// oauthAccess's lock: a renewal in progress cannot then overwrite or delete this grant.
	lockKey := "grant/" + coworker + "/" + conn
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, lockKey); err != nil {
		return err
	}
	// If the coworker was renamed while a renewal was at the token endpoint, wait on
	// any pre-rename advisory lock even if a revoke already removed the grants row so
	// saveGrant still serializes with that renewal before storing a replacement grant.
	cwInst, err := coworkerInst(tx, coworker)
	if err != nil {
		return err
	}
	aliasLocks := make([]string, 0, 2)
	if rec, ok := s.readRefreshLockTx(tx, cwInst, conn); ok && rec.LockKey != lockKey {
		aliasLocks = append(aliasLocks, rec.LockKey)
	}
	rows, pErr := tx.Query(`
		SELECT v FROM kv
		WHERE k LIKE 'oauth.revoke.%'
		  AND left(ltrim(v), 1) = '{'
		  AND coalesce((v::jsonb->>'pending')::boolean, false)
		  AND coalesce(v::jsonb->>'coworker', '') = ?
		  AND coalesce(v::jsonb->>'conn', '') = ?
		  AND coalesce(v::jsonb->>'lock_key', '') <> ''
		ORDER BY k`, coworker, conn)
	if pErr != nil {
		return pErr
	}
	for rows.Next() {
		var raw string
		rows.Scan(&raw)
		var p pendingRevoke
		if json.Unmarshal([]byte(raw), &p) == nil && p.Pending && p.LockKey != "" && p.LockKey != lockKey && !slices.Contains(aliasLocks, p.LockKey) {
			aliasLocks = append(aliasLocks, p.LockKey)
		}
	}
	rows.Close()
	if rErr := rows.Err(); rErr != nil {
		return rErr
	}
	for _, aliasLock := range aliasLocks {
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, aliasLock); err != nil {
			return err
		}
	}
	if cwInst != "" {
		_, _ = tx.Exec(`DELETE FROM kv WHERE k = ?`, refreshLockKey(cwInst, conn))
	}
	sealed := s.S.seal("grant/"+coworker+"/"+conn, b)
	// Clearing the lease makes a renewal still at the token endpoint drop its answer.
	if _, err := tx.Exec(`INSERT INTO grants (coworker, conn, tokens, granted_by, granted_at) VALUES (?,?,?,?,?)
		ON CONFLICT (coworker, conn) DO UPDATE SET tokens = excluded.tokens, granted_by = excluded.granted_by, granted_at = excluded.granted_at, refreshing_until = 0`,
		coworker, conn, sealed, by, now()); err != nil {
		return err
	}
	var prevRevoke []byte
	if err := tx.QueryRow(`SELECT revoke_tokens FROM connection_state WHERE coworker = ? AND conn = ? AND octet_length(revoke_tokens) > 0`, coworker, conn).Scan(&prevRevoke); err == nil && len(prevRevoke) > 0 {
		retID := randRevokeID()
		sealKey := retiredSealKey(retID)
		retSealed := prevRevoke
		var storedSealKey string
		retExpiry := int64(-1) // -1 marks unknown expiry so reap skips decrypting every tick
		if plain, openErr := s.S.open("grant/"+coworker+"/"+conn, prevRevoke); openErr == nil {
			retSealed = s.S.seal(sealKey, plain)
			storedSealKey = sealKey
			var oldGrant oauthGrant
			if json.Unmarshal(plain, &oldGrant) == nil && oldGrant.Expiry > 0 {
				retExpiry = oldGrant.Expiry
			}
		}
		ts := now()
		rb, _ := json.Marshal(pendingRevoke{
			Coworker:  coworker,
			Conn:      conn,
			Actor:     "tahoma",
			Sealed:    retSealed,
			SealKey:   storedSealKey,
			Expiry:    retExpiry,
			FromEnded: true,
			CreatedAt: ts,
		})
		if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)`, retiredRevokeKey(retID), string(rb)); err != nil {
			return err
		}
		if err := s.enqueueOverflowRetiredTx(tx, coworker, conn, ts); err != nil {
			return err
		}
	}
	if err := setSignIn(tx, coworker, conn, stateConnected, "", by, nil, nil); err != nil {
		return err
	}
	if wake != nil {
		if _, err := enqueue(tx, *wake); err != nil {
			return err
		}
	}
	return tx.Commit()
}

var errNotConnected = errors.New("not connected")

// oauthCallbackError maps recognized RFC 6749 §5.2 OAuth error codes to a fixed
// explanation so raw HTTP status text or unvalidated provider/query strings never reach
// the HTML page or shared audit trail.
func oauthCallbackError(format, code string) string {
	switch code {
	case "invalid_request", "invalid_client", "invalid_grant", "unauthorized_client",
		"unsupported_grant_type", "invalid_scope", "access_denied",
		"temporarily_unavailable", "server_error":
		return fmt.Sprintf(format, code)
	}
	return "The service refused the sign-in. Ask the coworker for a new link."
}

// errRefused is the token endpoint answering no, rather than failing to answer:
// asking again will not change the answer.
var errRefused = errors.New("the service refused the sign-in")

// refusal is errRefused with the OAuth error code the endpoint gave, which tells a
// sign-in that is over (invalid_grant) from a client that is wrong (invalid_client).
type refusal struct{ code, text string }

func (e *refusal) Error() string { return e.text }
func (e *refusal) Unwrap() error { return errRefused }

// providerGrant says whether the grant stored for conn is a provider's, and which
// provider. A provider's client is Tahoma's own, from its settings, so its grant holds
// only the tokens: a rotated client secret then needs no new sign-ins, and no secret is
// kept in the database. It is recognised by the connection id being a provider's and
// by having no Resource, which every oauth grant has (it is the MCP server's URL).
func (s *Server) providerGrant(conn string, g oauthGrant) (oauthProvider, bool) {
	p, ok := s.providersMap()[conn]
	return p, ok && g.Resource == ""
}

// refreshProvider renews g, a provider's grant, with Tahoma's current client. The
// client is used for the request only, so it is not left in g, which is stored again.
func (s *Server) refreshProvider(p oauthProvider, g *oauthGrant) error {
	srv, err := s.providerServer(p)
	if err != nil {
		return err
	}
	use := *g
	use.ClientID, use.ClientSecret, use.TokenURL = srv.ClientID, srv.ClientSecret, srv.TokenURL
	err = use.token(s.oauthClient(true), url.Values{"grant_type": {"refresh_token"}, "refresh_token": {g.Refresh}})
	g.Access, g.Refresh, g.Expiry = use.Access, use.Refresh, use.Expiry
	var rf *refusal
	if errors.As(err, &rf) && rf.code != "invalid_grant" {
		// Tahoma's client is what was refused, not the person's sign-in.
		return fmt.Errorf("Tahoma's %s client was refused (%s): check GOOGLE_OAUTH_CLIENT_ID and GOOGLE_OAUTH_CLIENT_SECRET", p.Kind, rf.code)
	}
	return err
}

// oauthAccess is oauthToken for a caller that needs only the token, and a minute of life.
func (s *Server) oauthAccess(coworker string, c Connection, refused string) (string, error) {
	access, _, err := s.oauthToken(coworker, c, refused, time.Minute)
	return access, err
}

type resourceMismatchError struct {
	coworker string
	conn     string
	wantHost string
	gotHost  string
}

func (e *resourceMismatchError) Error() string {
	return fmt.Sprintf("%s's %s sign-in is for %s, not %s; connect again", e.coworker, e.conn, e.wantHost, e.gotHost)
}

type tokenCodeError struct {
	err  error
	code string
}

func (e *tokenCodeError) Error() string { return fmt.Sprintf("%s: %s", e.err, e.code) }
func (e *tokenCodeError) Unwrap() error { return e.err }

// refreshLease is how long a renewal may hold the grant: past the HTTP client's timeout,
// so a lease only runs out on a process that died. leaseWait is how long a second caller
// waits for that renewal's answer.
const (
	refreshLease = 30 * time.Second
	leaseWait    = 5 * time.Second
)

// grantEndedExpr matches a grants row g whose connection_state cs marks it ended.
// When cs.ended_hash is present it is authoritative against clock skew between replicas
// while identifying a replacement sign-in by an older Tahoma even in the same second;
// timestamps are only compared if cs.ended_hash is empty.
const grantEndedExpr = `(coalesce(cs.ended_at, 0) > 0 AND ((cs.ended_hash <> '' AND encode(sha256(g.tokens), 'hex') = cs.ended_hash) OR (cs.ended_hash = '' AND g.granted_at <= cs.ended_at)))`

func tokenHash(sealed []byte) string {
	if len(sealed) == 0 {
		return ""
	}
	sum := sha256.Sum256(sealed)
	return hex.EncodeToString(sum[:])
}

// oauthErrorCode returns s when it is a known OAuth 2.0 error code (RFC 6749), so
// credential-shaped or arbitrary strings from a misconfigured token endpoint never reach
// callers or sandboxes.
func oauthErrorCode(s string) string {
	switch s {
	case "invalid_request", "invalid_client", "invalid_grant", "unauthorized_client",
		"unsupported_grant_type", "invalid_scope", "server_error", "temporarily_unavailable",
		"access_denied", "unsupported_response_type", "slow_down", "authorization_pending",
		"interaction_required", "login_required", "consent_required":
		return s
	}
	return ""
}

// sanitizeText removes NUL bytes and replaces unexpected control characters so
// external text cannot make PostgreSQL reject a state or audit write.
func sanitizeText(s string) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
	return strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, s)
}

type queryBeginner interface {
	sqlQueryer
	Begin() (Tx, error)
}

// sqlConn adapts a *sql.Conn to rebind ? placeholders and share helpers with DB.
type sqlConn struct{ *sql.Conn }

func (c sqlConn) Exec(q string, a ...any) (sql.Result, error) {
	return c.ExecContext(context.Background(), rebind(q), a...)
}
func (c sqlConn) QueryRow(q string, a ...any) *sql.Row {
	return c.QueryRowContext(context.Background(), rebind(q), a...)
}
func (c sqlConn) Begin() (Tx, error) {
	tx, err := c.BeginTx(context.Background(), nil)
	return Tx{tx}, err
}

func needsRefresh(g oauthGrant, refused string, minLife time.Duration) bool {
	return (refused != "" && g.Access == refused) || (g.Expiry != 0 && time.Now().Unix() > g.Expiry-int64(minLife.Seconds()))
}

func (s *Server) readGrantWithInst(q sqlQueryer, expectedInst, key, coworker, conn string) (g oauthGrant, sealed []byte, cwInst string, err error) {
	var usable bool
	err = q.QueryRow(`SELECT g.tokens, g.refreshing_until >= 0 AND NOT `+grantEndedExpr+`, coalesce(inst.v, '')
		FROM grants g
		LEFT JOIN connection_state cs ON cs.coworker = g.coworker AND cs.conn = g.conn
		LEFT JOIN kv inst ON inst.k = ?
		WHERE g.coworker = ? AND g.conn = ?`, coworkerInstanceKey(coworker), coworker, conn).Scan(&sealed, &usable, &cwInst)
	if errors.Is(err, sql.ErrNoRows) {
		return oauthGrant{}, nil, "", errNotConnected
	}
	if err != nil {
		return oauthGrant{}, nil, "", err
	}
	if !usable || (expectedInst != "" && cwInst != expectedInst) {
		return oauthGrant{}, nil, "", errNotConnected
	}
	raw, err := s.S.open(key, sealed)
	if err != nil {
		return oauthGrant{}, nil, "", err
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		return oauthGrant{}, nil, "", err
	}
	return g, sealed, cwInst, nil
}

func (s *Server) loadGrantWithInstForConn(q sqlQueryer, expectedInst, key, coworker string, c Connection) (oauthGrant, []byte, string, error) {
	g, sealed, cwInst, err := s.readGrantWithInst(q, expectedInst, key, coworker, c.ID)
	if err != nil {
		return oauthGrant{}, nil, "", err
	}
	if g.Resource != c.URL {
		return oauthGrant{}, nil, "", &resourceMismatchError{
			coworker: coworker,
			conn:     c.ID,
			wantHost: sanitizedHost(g.Resource),
			gotHost:  sanitizedHost(c.URL),
		}
	}
	return g, sealed, cwInst, nil
}

// loadBoundGrantForConn resolves boundInst to its current slug while holding coworkers FOR SHARE
// and reads the grant under that verified instance, preventing slug reuse from crossing coworkers.
func (s *Server) loadBoundGrantForConn(q queryBeginner, boundInst string, c Connection) (curCW string, g oauthGrant, sealed []byte, err error) {
	tx, err := q.Begin()
	if err != nil {
		return "", oauthGrant{}, nil, err
	}
	defer tx.Rollback()
	curCW, ok, err := s.resolveCoworkerByInstLockedTx(tx, boundInst)
	if err != nil {
		return "", oauthGrant{}, nil, err
	}
	if !ok {
		return "", oauthGrant{}, nil, errNotConnected
	}
	key := "grant/" + curCW + "/" + c.ID
	g, sealed, _, err = s.loadGrantWithInstForConn(tx, boundInst, key, curCW, c)
	if err != nil {
		return "", oauthGrant{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", oauthGrant{}, nil, err
	}
	return curCW, g, sealed, nil
}

func errRenewalBusy(conn string) error {
	return fmt.Errorf("refreshing %s: another renewal is still at the token endpoint", conn)
}

// oauthToken returns a current access token, and when it expires (unix seconds, 0 if
// the service gave none), for the coworker's connection c. refused is a token the
// service has just answered 401 to; while it is still the stored one, it is renewed
// whatever its expiry says, and so is one with less than minLife left.
//
// A renewal holds a non-blocking session advisory lock (pg_try_advisory_lock) across
// the token endpoint call: it uses the same advisory lock key as older binaries so a
// rolling deploy cannot double-spend a rotating refresh token, while keeping no open
// database transaction across the HTTP call and letting concurrent callers fail after
// leaseWait instead of blocking behind a stalled endpoint. Only the endpoint saying the
// grant (invalid_grant) or a registered client (invalid_client) is dead ends the sign-in;
// any other failure keeps the grant and is an error the caller can retry. A grant is only
// given out for the server it was granted for, so changing c.URL cannot send it elsewhere.
type refreshCall struct {
	done    chan struct{}
	waiters atomic.Int32
	err     error
	inst    string
}

func (s *Server) startRefreshCallForInst(key, inst string) (*refreshCall, bool, string) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if s.refreshing == nil {
		s.refreshing = map[string]*refreshCall{}
	}
	if existing := s.refreshing[key]; existing != nil {
		if existing.inst == "" || inst == "" || existing.inst == inst {
			existing.waiters.Add(1)
			return existing, false, key
		}
		// Another coworker now owns the slug while an old instance's call is still active;
		// isolate the replacement coworker on its own instance-scoped key.
		key = key + "\x00inst:" + inst
		if alt := s.refreshing[key]; alt != nil {
			alt.waiters.Add(1)
			return alt, false, key
		}
	}
	call := &refreshCall{done: make(chan struct{}), inst: inst}
	s.refreshing[key] = call
	return call, true, key
}

func (s *Server) finishRefreshCall(key string, call *refreshCall, err error) {
	call.err = err
	s.refreshMu.Lock()
	if s.refreshing[key] == call {
		delete(s.refreshing, key)
	}
	s.refreshMu.Unlock()
	close(call.done)
}

func (s *Server) oauthToken(coworker string, c Connection, refused string, minLife time.Duration) (access string, expiry int64, err error) {
	conn := c.ID
	key := "grant/" + coworker + "/" + conn
	var boundInst string
	var haveBound bool
	waitUntil := time.Now().Add(leaseWait)
	for {
		var g oauthGrant
		var sealed []byte
		if haveBound {
			var curCW string
			curCW, g, sealed, err = s.loadBoundGrantForConn(s.S.DB, boundInst, c)
			if err != nil {
				return "", 0, err
			}
			coworker = curCW
			key = "grant/" + coworker + "/" + conn
		} else {
			var cwInst string
			g, sealed, cwInst, err = s.loadGrantWithInstForConn(s.S.DB, "", key, coworker, c)
			if err != nil {
				return "", 0, err
			}
			if cwInst != "" {
				boundInst = cwInst
				haveBound = true
			}
		}
		if !needsRefresh(g, refused, minLife) {
			return g.Access, g.Expiry, nil
		}
		if g.Refresh == "" { // nothing to renew it with; the grant stays for the dashboard to show
			ended, err := s.signInEnded(coworker, conn, "the sign-in expired and has no refresh token", 0, sealed)
			if err != nil {
				return "", 0, err
			}
			if !ended {
				continue
			}
			return "", 0, errNotConnected
		}

		callKey := key + "\x00" + c.URL
		call, leader, usedKey := s.startRefreshCallForInst(callKey, boundInst)
		if !leader {
			rem := time.Until(waitUntil)
			if rem <= 0 {
				return "", 0, errRenewalBusy(conn)
			}
			timer := time.NewTimer(rem)
			select {
			case <-call.done:
				timer.Stop()
			case <-timer.C:
				return "", 0, errRenewalBusy(conn)
			}
			if call.err != nil {
				return "", 0, call.err
			}
			// Reload via boundInst on the next loop iteration rather than trusting the
			// initial slug or caching tokens in memory.
			continue
		}

		access, expiry, endedWhy, endedCW, auditedInTx, refreshErr := s.acquireAndRefreshBound(boundInst, key, coworker, c, refused, minLife, waitUntil)
		s.finishRefreshCall(usedKey, call, refreshErr)
		if endedWhy != "" {
			auditCW := endedCW
			if auditCW == "" {
				auditCW = coworker
			}
			detail := conn + ": " + sanitizeText(endedWhy)
			if auditedInTx {
				s.S.logAudit("tahoma", auditCW, "revoke", detail, true)
			} else {
				s.S.Audit("tahoma", auditCW, "revoke", detail)
			}
		}
		return access, expiry, refreshErr
	}
}

func (s *Server) acquireAndRefreshBound(expectedInst, key, coworker string, c Connection, refused string, minLife time.Duration, waitUntil time.Time) (access string, expiry int64, endedWhy, endedCW string, auditedInTx bool, err error) {
	conn := c.ID
	for {
		rem := time.Until(waitUntil)
		if rem <= 0 {
			return "", 0, "", "", false, errRenewalBusy(conn)
		}
		ctx, cancel := context.WithTimeout(context.Background(), rem)
		dbConn, locked, err := s.tryRefreshLock(ctx, key)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return "", 0, "", "", false, errRenewalBusy(conn)
			}
			return "", 0, "", "", false, err
		}
		if !locked {
			if time.Now().After(waitUntil) {
				return "", 0, "", "", false, errRenewalBusy(conn)
			}
			sleep := min(200*time.Millisecond, time.Until(waitUntil))
			if sleep > 0 {
				time.Sleep(sleep)
			}
			continue
		}
		access, expiry, endedWhy, endedCW, auditedInTx, err := s.refreshWithBoundLock(expectedInst, dbConn, key, coworker, c, refused, minLife)
		if errors.Is(err, errCoworkerMoved) && expectedInst != "" {
			if time.Now().After(waitUntil) {
				return "", 0, "", "", false, errRenewalBusy(conn)
			}
			curCW, ok, rErr := s.resolveCoworkerByInst(s.S.DB, expectedInst)
			if rErr != nil {
				return "", 0, "", "", false, rErr
			}
			if !ok {
				return "", 0, "", "", false, errNotConnected
			}
			coworker = curCW
			key = "grant/" + coworker + "/" + conn
			continue
		}
		if errors.Is(err, errAliasRefreshBusy) {
			if time.Now().After(waitUntil) {
				return "", 0, "", "", false, errRenewalBusy(conn)
			}
			sleep := min(200*time.Millisecond, time.Until(waitUntil))
			if sleep > 0 {
				time.Sleep(sleep)
			}
			continue
		}
		return access, expiry, endedWhy, endedCW, auditedInTx, err
	}
}

func discardConn(dbConn *sql.Conn) {
	_ = dbConn.Raw(func(dc any) error {
		if c, ok := dc.(*stdlib.Conn); ok {
			_ = c.Conn().Close(context.Background())
		}
		return nil
	})
	dbConn.Close()
}

func (s *Server) tryRefreshLock(ctx context.Context, key string) (*sql.Conn, bool, error) {
	dbConn, err := s.S.DB.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	var locked bool
	if err := dbConn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, key).Scan(&locked); err != nil {
		// Discard the underlying connection: a context timeout after lock acquisition
		// on the server could otherwise return a still-locked session to the pool.
		discardConn(dbConn)
		return nil, false, err
	}
	if !locked {
		dbConn.Close()
		return nil, false, nil
	}
	return dbConn, true, nil
}

func releaseRefreshLock(dbConn *sql.Conn, key string) {
	var unlocked bool
	err := dbConn.QueryRowContext(context.Background(), `SELECT pg_advisory_unlock(hashtext($1))`, key).Scan(&unlocked)
	if err != nil || !unlocked {
		// Never return a connection to the pool while its session advisory lock may still be held.
		discardConn(dbConn)
		return
	}
	dbConn.Close()
}

var (
	errAliasRefreshBusy = errors.New("pre-rename renewal lock busy")
	errCoworkerMoved    = errors.New("coworker instance moved or deleted before renewal lock")
)

func (s *Server) refreshWithBoundLock(expectedInst string, dbConn *sql.Conn, key, coworker string, c Connection, refused string, minLife time.Duration) (access string, expiry int64, endedWhy, endedCW string, auditedInTx bool, err error) {
	defer releaseRefreshLock(dbConn, key)
	conn := c.ID
	q := sqlConn{dbConn}
	// Probe any pre-rename refresh lock alias using a transaction-scoped advisory lock
	// so session-level alias locks can never leak into the connection pool.
	probeTx, err := q.Begin()
	if err != nil {
		return "", 0, "", "", false, err
	}
	cwInst, cwErr := coworkerInst(probeTx, coworker)
	if cwErr != nil {
		_ = probeTx.Rollback()
		return "", 0, "", "", false, cwErr
	}
	if expectedInst != "" && cwInst != expectedInst {
		_ = probeTx.Rollback()
		return "", 0, "", "", false, errCoworkerMoved
	}
	if cwInst != "" {
		if rec, ok := s.readRefreshLockTx(probeTx, cwInst, conn); ok && rec.LockKey != key {
			if s.aliasLockHeldTx(probeTx, rec.LockKey) {
				_ = probeTx.Rollback()
				return "", 0, "", "", false, errAliasRefreshBusy
			}
		}
	}
	_ = probeTx.Rollback()

	g, sealed, loadedInst, err := s.loadGrantWithInstForConn(q, "", key, coworker, c)
	if err != nil {
		if expectedInst != "" && errors.Is(err, errNotConnected) {
			return "", 0, "", "", false, errCoworkerMoved
		}
		return "", 0, "", "", false, err
	}
	if expectedInst != "" && loadedInst != expectedInst {
		return "", 0, "", "", false, errCoworkerMoved
	}
	if !needsRefresh(g, refused, minLife) {
		return g.Access, g.Expiry, "", "", false, nil
	}
	if g.Refresh == "" {
		why := "the sign-in expired and has no refresh token"
		ended, err := s.signInEndedOn(q, coworker, conn, why, 0, sealed)
		if err != nil {
			return "", 0, "", "", false, err
		}
		if ended {
			return "", 0, why, coworker, false, errNotConnected
		}
		return "", 0, "", "", false, errNotConnected
	}
	lease := time.Now().Add(refreshLease).UnixNano()
	if s.testBeforeRefreshLease != nil {
		s.testBeforeRefreshLease()
	}
	leaseTx, err := q.Begin()
	if err != nil {
		return "", 0, "", "", false, err
	}
	defer leaseTx.Rollback()
	if _, err := lockCoworkersShare(leaseTx, coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if expectedInst != "" {
				return "", 0, "", "", false, errCoworkerMoved
			}
			return "", 0, "", "", false, errNotConnected
		}
		return "", 0, "", "", false, err
	}
	if expectedInst != "" {
		cwInst, err = coworkerInst(leaseTx, coworker)
		if err != nil {
			return "", 0, "", "", false, err
		}
		if cwInst != expectedInst {
			return "", 0, "", "", false, errCoworkerMoved
		}
	} else {
		cwInst, err = s.ensureCoworkerInstTx(leaseTx, coworker)
		if err != nil {
			return "", 0, "", "", false, err
		}
	}
	if rec, ok := s.readRefreshLockTx(leaseTx, cwInst, conn); ok && rec.LockKey != key {
		if s.aliasLockHeldTx(leaseTx, rec.LockKey) {
			return "", 0, "", "", false, errAliasRefreshBusy
		}
	}
	res, err := leaseTx.Exec(`UPDATE grants SET refreshing_until = ? WHERE coworker = ? AND conn = ? AND tokens = ? AND refreshing_until >= 0`, lease, coworker, conn, sealed)
	if err != nil {
		return "", 0, "", "", false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var rfUntil int64
		if leaseTx.QueryRow(`SELECT refreshing_until FROM grants WHERE coworker = ? AND conn = ?`, coworker, conn).Scan(&rfUntil) != nil || rfUntil < 0 {
			return "", 0, "", "", false, errNotConnected
		}
		return "", 0, "", "", false, errors.New("the sign-in changed while preparing renewal")
	}
	refreshID := randRevokeID()
	rb, _ := json.Marshal(refreshLockRecord{
		LockKey: key,
		Lease:   lease,
		ID:      refreshID,
	})
	if _, err := leaseTx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, refreshLockKey(cwInst, conn), string(rb)); err != nil {
		return "", 0, "", "", false, err
	}
	if err := leaseTx.Commit(); err != nil {
		return "", 0, "", "", false, err
	}
	if p, ok := s.providerGrant(conn, g); ok {
		err = s.refreshProvider(p, &g)
	} else {
		err = g.token(s.oauthClientFor(false, c.URL), url.Values{"grant_type": {"refresh_token"}, "refresh_token": {g.Refresh}})
	}
	var rf *refusal
	if errors.As(err, &rf) && rf.code != "invalid_grant" && !s.providerOwned(conn, g) {
		// Forget a dynamically registered client only if the cached registration still matches
		// the failing grant's client_id and client_secret so newer registrations stay intact.
		s.forgetOAuthServer(q, g.Resource, g.ClientID, g.ClientSecret)
	}
	if s.testBeforeRefreshFinalize != nil {
		s.testBeforeRefreshFinalize()
	}
	return s.finalizeRefreshWithBoundLock(q, cwInst, refreshID, key, coworker, conn, lease, g, err, rf)
}

// finalizeRefreshWithBoundLock locks the grant row with FOR UPDATE so checking whether an
// asynchronous revoke marked refreshing_until < 0 and writing the updated grant or queued
// revoke job execute atomically with respect to markGrantRevoked.
func (s *Server) finalizeRefreshWithBoundLock(q queryBeginner, cwInst string, refreshID int64, key, coworker, conn string, lease int64, g oauthGrant, refreshErr error, rf *refusal) (access string, expiry int64, endedWhy, endedCW string, auditedInTx bool, err error) {
	origLockKey := key
	tx, err := q.Begin()
	if err != nil {
		return "", 0, "", "", false, err
	}
	defer tx.Rollback()
	// Resolve the active coworker by immutable instance ID rather than wall-clock
	// refreshing_until so concurrent refreshes with identical timestamps never cross coworkers,
	// and a concurrent rename + old-slug recreation routes to the renamed owner.
	foundCW := ""
	if cwInst != "" {
		cand, ok, rErr := s.resolveCoworkerByInstLockedTx(tx, cwInst)
		if rErr != nil {
			return "", 0, "", "", false, rErr
		}
		if ok {
			foundCW = cand
		}
		_, _ = tx.Exec(`DELETE FROM kv WHERE k = ? AND left(ltrim(v), 1) = '{' AND (coalesce((v::jsonb->>'id')::bigint, 0) = ? OR (coalesce((v::jsonb->>'id')::bigint, 0) = 0 AND coalesce((v::jsonb->>'lease')::bigint, 0) = ?))`,
			refreshLockKey(cwInst, conn), refreshID, lease)
	} else {
		// Fallback for tests calling finalizeRefreshWithBoundLock directly without cwInst.
		if _, lErr := lockCoworkersShare(tx, coworker); lErr == nil {
			foundCW = coworker
		} else if !errors.Is(lErr, sql.ErrNoRows) {
			return "", 0, "", "", false, lErr
		}
	}
	if foundCW == "" {
		matched, qErr := s.queuePendingRevokeByLeaseMatchedTx(tx, lease, origLockKey, conn, g)
		if qErr != nil {
			return "", 0, "", "", false, qErr
		}
		if !matched && refreshErr == nil {
			if qErr := s.queueOrphanRevokeTx(tx, coworker, conn, "tahoma", g); qErr != nil {
				return "", 0, "", "", false, qErr
			}
		}
		if cErr := tx.Commit(); cErr != nil {
			return "", 0, "", "", false, cErr
		}
		return "", 0, "", "", false, errNotConnected
	}
	coworker = foundCW
	sealKey := "grant/" + foundCW + "/" + conn
	var rfUntil int64
	rowErr := tx.QueryRow(`SELECT refreshing_until FROM grants WHERE coworker = ? AND conn = ? FOR UPDATE`, coworker, conn).Scan(&rfUntil)
	if errors.Is(rowErr, sql.ErrNoRows) {
		if qErr := s.queuePendingRevokeByLeaseTx(tx, lease, origLockKey, conn, g); qErr != nil {
			return "", 0, "", "", false, qErr
		}
		if cErr := tx.Commit(); cErr != nil {
			return "", 0, "", "", false, cErr
		}
		return "", 0, "", "", false, errNotConnected
	}
	if rowErr != nil {
		return "", 0, "", "", false, rowErr
	}
	if rfUntil < 0 {
		if qErr := s.queuePendingRevokeTx(tx, -rfUntil, coworker, conn, g); qErr != nil {
			return "", 0, "", "", false, qErr
		}
		if cErr := tx.Commit(); cErr != nil {
			return "", 0, "", "", false, cErr
		}
		return "", 0, "", "", false, errNotConnected
	}
	if rfUntil != lease {
		matched, qErr := s.queuePendingRevokeByLeaseMatchedTx(tx, lease, origLockKey, conn, g)
		if qErr != nil {
			return "", 0, "", "", false, qErr
		}
		if matched {
			if cErr := tx.Commit(); cErr != nil {
				return "", 0, "", "", false, cErr
			}
			return "", 0, "", "", false, errNotConnected
		}
		return "", 0, "", "", false, fmt.Errorf("refreshing %s: the sign-in changed while it was being renewed", conn)
	}
	if errors.Is(refreshErr, errRefused) {
		why := "the sign-in stopped working and could not be renewed"
		if rf != nil {
			why += ": " + rf.code
		}
		ended, endErr := s.signInEndedTx(tx, coworker, conn, why, lease, nil)
		if endErr != nil {
			_ = tx.Rollback()
			q.Exec(`UPDATE grants SET refreshing_until = 0 WHERE coworker = ? AND conn = ? AND refreshing_until = ?`, coworker, conn, lease)
			return "", 0, "", "", false, fmt.Errorf("ending %s: %w", conn, endErr)
		}
		wroteAudit := false
		if ended {
			if _, aErr := s.S.auditExec(tx, "tahoma", coworker, "revoke", conn+": "+sanitizeText(why)); aErr == nil {
				wroteAudit = true
			}
		}
		if cErr := tx.Commit(); cErr != nil {
			q.Exec(`UPDATE grants SET refreshing_until = 0 WHERE coworker = ? AND conn = ? AND refreshing_until = ?`, coworker, conn, lease)
			return "", 0, "", "", false, fmt.Errorf("ending %s: %w", conn, cErr)
		}
		if ended {
			return "", 0, why, coworker, wroteAudit, errNotConnected
		}
		return "", 0, "", "", false, errNotConnected
	}
	if refreshErr != nil {
		if _, err := tx.Exec(`UPDATE grants SET refreshing_until = 0 WHERE coworker = ? AND conn = ? AND refreshing_until = ?`, coworker, conn, lease); err != nil {
			return "", 0, "", "", false, fmt.Errorf("refreshing %s: %w", conn, err)
		}
		if err := tx.Commit(); err != nil {
			return "", 0, "", "", false, fmt.Errorf("refreshing %s: %w", conn, err)
		}
		return "", 0, "", "", false, fmt.Errorf("refreshing %s: %w", conn, refreshErr)
	}
	b, _ := json.Marshal(g)
	res, err := tx.Exec(`UPDATE grants SET tokens = ?, refreshing_until = 0 WHERE coworker = ? AND conn = ? AND refreshing_until = ?`,
		s.S.seal(sealKey, b), coworker, conn, lease)
	if err != nil {
		return "", 0, "", "", false, fmt.Errorf("refreshing %s: %w", conn, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", 0, "", "", false, fmt.Errorf("refreshing %s: the sign-in changed while it was being renewed", conn)
	}
	if err := tx.Commit(); err != nil {
		return "", 0, "", "", false, fmt.Errorf("refreshing %s: %w", conn, err)
	}
	return g.Access, g.Expiry, "", "", false, nil
}

func (s *Server) forgetOAuthServer(q queryBeginner, mcpURL, clientID, clientSecret string) {
	if mcpURL == "" || clientID == "" {
		return
	}
	key := "oauth.server." + mcpURL
	tx, err := q.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	var raw string
	if err := tx.QueryRow(`SELECT v FROM kv WHERE k = ? FOR UPDATE`, key).Scan(&raw); err != nil {
		return
	}
	var srv oauthServer
	if json.Unmarshal([]byte(raw), &srv) == nil && srv.ClientID == clientID && srv.ClientSecret == clientSecret {
		if _, err := tx.Exec(`DELETE FROM kv WHERE k = ?`, key); err == nil {
			tx.Commit()
		}
	}
}

func (s *Server) runSignInEnded(q queryBeginner, lockGrant bool, coworker, conn, why string, lease int64, sealed []byte) (bool, error) {
	tx, err := q.Begin()
	if err != nil {
		s.Log.Warn("ending a sign-in", "coworker", coworker, "conn", conn, "err", err)
		return false, err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		s.Log.Warn("ending a sign-in", "coworker", coworker, "conn", conn, "err", err)
		return false, err
	}
	if lockGrant {
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "grant/"+coworker+"/"+conn); err != nil {
			s.Log.Warn("ending a sign-in", "coworker", coworker, "conn", conn, "err", err)
			return false, err
		}
	}
	ended, err := s.signInEndedTx(tx, coworker, conn, why, lease, sealed)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		s.Log.Warn("ending a sign-in", "coworker", coworker, "conn", conn, "err", err)
		return false, err
	}
	return ended, nil
}

// signInEnded records that the coworker's sign-in can no longer be used, so the next
// prompt lists it as not signed in. With a renewal's lease, the service said the grant is
// dead and it is deleted; without one, the grant whose tokens are sealed is kept. Either
// way a sign-in made meanwhile, which replaced the grant, stays.
func (s *Server) signInEnded(coworker, conn, why string, lease int64, sealed []byte) (bool, error) {
	ended, err := s.runSignInEnded(s.S.DB, true, coworker, conn, why, lease, sealed)
	if err == nil && ended {
		s.S.Audit("tahoma", coworker, "revoke", conn+": "+sanitizeText(why))
	}
	return ended, err
}

// signInEndedOn runs signInEnded on a connection that already holds the grant's advisory lock.
func (s *Server) signInEndedOn(q queryBeginner, coworker, conn, why string, lease int64, sealed []byte) (bool, error) {
	return s.runSignInEnded(q, false, coworker, conn, why, lease, sealed)
}

func (s *Server) signInEndedTx(tx Tx, coworker, conn, why string, lease int64, sealed []byte) (bool, error) {
	var endedTokens, revokeTokens []byte
	if lease != 0 {
		err := tx.QueryRow(`DELETE FROM grants WHERE coworker = ? AND conn = ? AND refreshing_until = ? RETURNING tokens`, coworker, conn, lease).Scan(&endedTokens)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			s.Log.Warn("ending a sign-in", "coworker", coworker, "conn", conn, "err", err)
			return false, err
		}
		revokeTokens = endedTokens
	} else {
		var cur []byte
		err := tx.QueryRow(`SELECT tokens FROM grants WHERE coworker = ? AND conn = ? AND tokens = ? FOR UPDATE`, coworker, conn, sealed).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			s.Log.Warn("ending a sign-in", "coworker", coworker, "conn", conn, "err", err)
			return false, err
		}
		var alreadyEnded bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM connection_state WHERE coworker = ? AND conn = ? AND ended_at > 0 AND ended_hash = ?)`,
			coworker, conn, tokenHash(cur)).Scan(&alreadyEnded); err != nil {
			s.Log.Warn("ending a sign-in", "coworker", coworker, "conn", conn, "err", err)
			return false, err
		}
		if alreadyEnded {
			return false, nil
		}
		endedTokens = cur
	}
	if err := setSignIn(tx, coworker, conn, stateNeedsSignIn, why, "tahoma", endedTokens, revokeTokens); err != nil {
		s.Log.Warn("ending a sign-in", "coworker", coworker, "conn", conn, "err", err)
		return false, err
	}
	return true, nil
}

// signInFailed records, and audits, a sign-in attempt that failed.
func (s *Server) signInFailed(coworker, conn, why, by string) {
	s.signInFailedBound(coworker, conn, why, by, nil)
}

func (s *Server) signInFailedBound(coworker, conn, why, by string, bound *pendingCoworkerBinding) {
	why = sanitizeText(why)
	by = sanitizeText(by)
	tx, err := s.S.DB.Begin()
	if err != nil {
		s.Log.Warn("recording a failed sign-in", "coworker", coworker, "conn", conn, "err", err)
		return
	}
	defer tx.Rollback()
	var cwCreatedAt int64
	if err := tx.QueryRow(`SELECT created_at FROM coworkers WHERE id = ? FOR SHARE`, coworker).Scan(&cwCreatedAt); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.Log.Warn("recording a failed sign-in", "coworker", coworker, "conn", conn, "err", err)
		}
		return
	}
	if bound != nil {
		if bound.Born > 0 && cwCreatedAt != bound.Born {
			return
		}
		if bound.Instance != "" {
			var curInst string
			if qErr := tx.QueryRow(`SELECT v FROM kv WHERE k = ?`, coworkerInstanceKey(coworker)).Scan(&curInst); qErr != nil || curInst != bound.Instance {
				return
			}
		}
	}
	if err := setSignIn(tx, coworker, conn, stateFailed, why, by, nil, nil); err != nil {
		s.Log.Warn("recording a failed sign-in", "coworker", coworker, "conn", conn, "err", err)
		return
	}
	if err := tx.Commit(); err != nil {
		s.Log.Warn("recording a failed sign-in", "coworker", coworker, "conn", conn, "err", err)
		return
	}
	s.S.Audit(by, coworker, "connect failed", conn+": "+why)
}

// touchGrant records a use of the grant, at most once a minute.
func (s *Server) touchGrant(coworker, conn string) {
	t := now()
	s.S.DB.Exec(`UPDATE grants SET last_used = ? WHERE coworker = ? AND conn = ? AND last_used < ?`, t, coworker, conn, t-60)
}

// The sign-in states (connection_state.status) and the moves between them. No row is
// the start: never signed in, or a grant from before the table.
const (
	stateConnected   = "connected"
	stateNeedsSignIn = "needs_signin" // the sign-in ended; the coworker asks again
	stateFailed      = "failed"       // the last sign-in attempt failed
)

const (
	maxRevokeAttempts = 5
	maxRetiredPerConn = 4
)

type pendingRevoke struct {
	Coworker     string   `json:"coworker"`
	Conn         string   `json:"conn"`
	Actor        string   `json:"actor"`
	Sealed       []byte   `json:"sealed,omitempty"`
	ExtraSealed  [][]byte `json:"extra_sealed,omitempty"`
	SealKey      string   `json:"seal_key,omitempty"`
	LockKey      string   `json:"lock_key,omitempty"`
	Lease        int64    `json:"lease,omitempty"`
	Expiry       int64    `json:"expiry,omitempty"`
	FromEnded    bool     `json:"from_ended,omitempty"`
	LocalAudited bool     `json:"local_audited,omitempty"`
	Pending      bool     `json:"pending,omitempty"`
	Attempts     int      `json:"attempts,omitempty"`
	NextAt       int64    `json:"next_at,omitempty"`
	LeaseUntil   int64    `json:"lease_until,omitempty"`
	CreatedAt    int64    `json:"created_at"`
}

func pendingRevokeKey(id int64) string {
	return "oauth.revoke." + strconv.FormatInt(id, 10)
}

func pendingSealKey(id int64) string {
	return "oauth.revoke/" + strconv.FormatInt(id, 10)
}

func retiredRevokeKey(id int64) string {
	return "oauth.retired." + strconv.FormatInt(id, 10)
}

func retiredSealKey(id int64) string {
	return "oauth.retired/" + strconv.FormatInt(id, 10)
}

func randRevokeID() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := int64(binary.BigEndian.Uint64(b[:]) & ((1 << 63) - 1))
	if v == 0 {
		v = 1
	}
	return v
}

var errGrantBusy = errors.New("another renewal is still at the token endpoint; try again")

func (s *Server) revokeLockWait() time.Duration {
	if s != nil && s.revokeWait > 0 {
		return s.revokeWait
	}
	return leaseWait
}

func (s *Server) revokeBusyTimeout() time.Duration {
	if s != nil && s.revokeBusyWait > 0 {
		return s.revokeBusyWait
	}
	return tokenRequestTimeout + leaseWait
}

// setSignIn moves the coworker's sign-in to status using a single atomic upsert so
// concurrent signInEnded and signInFailed calls cannot erase each other's markers.
func setSignIn(q sqlQueryer, coworker, conn, status, why, actor string, endedTokens, revokeTokens []byte) error {
	if !slices.Contains([]string{stateConnected, stateNeedsSignIn, stateFailed}, status) {
		return fmt.Errorf("unknown sign-in state %q", status)
	}
	why = sanitizeText(why)
	actor = sanitizeText(actor)
	endedAt := int64(0)
	endedHash := ""
	deletedHash := ""
	if status == stateNeedsSignIn {
		endedAt = now()
		endedHash = tokenHash(endedTokens)
		deletedHash = endedHash
	}
	if revokeTokens == nil {
		revokeTokens = []byte{}
	}
	_, err := q.Exec(`INSERT INTO connection_state (coworker, conn, status, last_error, actor, updated_at, ended_at, ended_hash, grant_hash, revoke_tokens)
		VALUES (?,?,?,?,?,?,?,?, coalesce((SELECT encode(sha256(tokens), 'hex') FROM grants WHERE coworker = ? AND conn = ?), ?), ?)
		ON CONFLICT (coworker, conn) DO UPDATE SET
			status = excluded.status,
			last_error = excluded.last_error,
			actor = excluded.actor,
			updated_at = excluded.updated_at,
			ended_at = CASE
				WHEN excluded.status = ? THEN
					CASE WHEN connection_state.ended_at > 0 AND (excluded.grant_hash = '' OR excluded.grant_hash = connection_state.ended_hash)
					THEN connection_state.ended_at ELSE 0 END
				ELSE excluded.ended_at
			END,
			ended_hash = CASE
				WHEN excluded.status = ? THEN
					CASE WHEN connection_state.ended_at > 0 AND (excluded.grant_hash = '' OR excluded.grant_hash = connection_state.ended_hash)
					THEN connection_state.ended_hash ELSE '' END
				ELSE excluded.ended_hash
			END,
			grant_hash = excluded.grant_hash,
			revoke_tokens = CASE
				WHEN excluded.status = ? THEN
					CASE WHEN connection_state.ended_at > 0 AND (excluded.grant_hash = '' OR excluded.grant_hash = connection_state.ended_hash)
					THEN connection_state.revoke_tokens ELSE ''::bytea END
				ELSE excluded.revoke_tokens
			END`,
		coworker, conn, status, why, actor, now(), endedAt, endedHash, coworker, conn, deletedHash, revokeTokens, stateFailed, stateFailed, stateFailed)
	return err
}

// revokeGrant deletes the coworker's grant and asks the service to invalidate it,
// so a copy of the token stops working too. Deleting comes first: whatever the
// service answers, Tahoma no longer uses the grant. confirmed is false when the
// service's revoke endpoint could not be reached or refused the token (the refresh
// token's, or the access token's when there is none); that is logged and audited.
// Revoking a refresh token invalidates its access tokens, so only it counts.
// markGrantRevoked removes the active grant row right away so even older replicas
// immediately see it disconnected, and saves the pre-refresh tokens under an independent
// revocation job keyed by revID. When refreshing_until > 0, refreshWithBoundLock updates that
// job with any rotated tokens before unlocking.
func (s *Server) markGrantRevoked(coworker, conn, actor string, revID int64) (int64, bool) {
	id, err := s.markGrantRevokedErr(coworker, conn, actor, revID)
	return id, err == nil && id > 0
}

func (s *Server) markGrantRevokedErr(coworker, conn, actor string, revID int64) (int64, error) {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, newNoGrantError(coworker, conn)
		}
		return 0, err
	}
	cwInst, cwErr := coworkerInst(tx, coworker)
	if cwErr != nil {
		return 0, cwErr
	}
	var oldSealed []byte
	var rfUntil int64
	err = tx.QueryRow(`DELETE FROM grants WHERE coworker = ? AND conn = ? RETURNING tokens, refreshing_until`, coworker, conn).Scan(&oldSealed, &rfUntil)
	if errors.Is(err, sql.ErrNoRows) {
		rows, qErr := tx.Query(`SELECT k, v FROM kv WHERE k LIKE 'oauth.revoke.%'`)
		if qErr != nil {
			return 0, qErr
		}
		var existingID int64
		for rows.Next() {
			var k, v string
			rows.Scan(&k, &v)
			var p pendingRevoke
			if json.Unmarshal([]byte(v), &p) == nil && p.Pending && p.Coworker == coworker && p.Conn == conn {
				existingID, _ = strconv.ParseInt(strings.TrimPrefix(k, "oauth.revoke."), 10, 64)
				break
			}
		}
		rows.Close()
		if rErr := rows.Err(); rErr != nil {
			return 0, rErr
		}
		if existingID > 0 {
			if cErr := tx.Commit(); cErr != nil {
				return 0, cErr
			}
			return existingID, nil
		}
		return 0, newNoGrantError(coworker, conn)
	}
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM connection_state WHERE coworker = ? AND conn = ? AND status <> ?`, coworker, conn, stateFailed); err != nil {
		return 0, err
	}
	sealKey := pendingSealKey(revID)
	jobSealed := oldSealed
	storedSealKey := ""
	if plain, openErr := s.S.open("grant/"+coworker+"/"+conn, oldSealed); openErr == nil {
		jobSealed = s.S.seal(sealKey, plain)
		storedSealKey = sealKey
	}
	cleanActor := sanitizeText(actor)
	ts := now()
	lockKey := "grant/" + coworker + "/" + conn
	if rfUntil > 0 && cwInst != "" {
		if rec, ok := s.readRefreshLockTx(tx, cwInst, conn); ok {
			lockKey = rec.LockKey
		}
	}
	p := pendingRevoke{
		Coworker:     coworker,
		Conn:         conn,
		Actor:        cleanActor,
		Sealed:       jobSealed,
		SealKey:      storedSealKey,
		LockKey:      lockKey,
		Lease:        rfUntil,
		LocalAudited: true,
		Pending:      rfUntil > 0,
		CreatedAt:    ts,
		NextAt:       ts,
	}
	b, _ := json.Marshal(p)
	res, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`, pendingRevokeKey(revID), string(b))
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, fmt.Errorf("could not record revocation job %d", revID)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.S.Audit(cleanActor, coworker, "revoke", conn)
	return revID, nil
}

type noGrantError struct {
	err error
}

func (e noGrantError) Error() string { return e.err.Error() }
func (e noGrantError) Unwrap() error { return e.err }

func newNoGrantError(coworker, conn string) error {
	return noGrantError{err: forUserf("%s has no %s connection", coworker, conn)}
}

func (s *Server) rotatePendingRevokeGrant(p *pendingRevoke, revID int64, plain []byte) {
	storedSealKey := p.SealKey
	if storedSealKey == "" && revID > 0 {
		storedSealKey = pendingSealKey(revID)
	}
	targetKey := storedSealKey
	if targetKey == "" {
		targetKey = "grant/" + p.Coworker + "/" + p.Conn
	}
	oldKey := p.SealKey
	if oldKey == "" {
		oldKey = "grant/" + p.Coworker + "/" + p.Conn
	}
	if oldKey != targetKey {
		for i, ex := range p.ExtraSealed {
			if raw, err := s.S.open(oldKey, ex); err == nil {
				p.ExtraSealed[i] = s.S.seal(targetKey, raw)
			}
		}
	}
	if len(p.Sealed) > 0 {
		prev := p.Sealed
		if oldKey != targetKey {
			if raw, err := s.S.open(oldKey, prev); err == nil {
				prev = s.S.seal(targetKey, raw)
			} else {
				prev = nil
			}
		}
		if len(prev) > 0 {
			p.ExtraSealed = append(p.ExtraSealed, prev)
		}
	}
	p.SealKey = storedSealKey
	p.Sealed = s.S.seal(targetKey, plain)
}

func markPendingRevokeRunnable(p *pendingRevoke) {
	ts := now()
	p.Pending = false
	p.FromEnded = true
	p.CreatedAt = ts
	p.NextAt = ts
}

func (s *Server) queuePendingRevokeByLeaseTx(tx Tx, lease int64, key, conn string, g oauthGrant) error {
	_, err := s.queuePendingRevokeByLeaseMatchedTx(tx, lease, key, conn, g)
	return err
}

func (s *Server) queuePendingRevokeByLeaseMatchedTx(tx Tx, lease int64, key, conn string, g oauthGrant) (bool, error) {
	if lease <= 0 {
		return false, nil
	}
	rows, err := tx.Query(`
		SELECT k, v FROM kv
		WHERE k LIKE 'oauth.revoke.%'
		  AND left(ltrim(v), 1) = '{'
		  AND coalesce((v::jsonb->>'pending')::boolean, false)
		  AND coalesce((v::jsonb->>'lease')::bigint, 0) = ?
		  AND coalesce(v::jsonb->>'conn', '') = ?
		  AND (coalesce(v::jsonb->>'lock_key', '') = '' OR v::jsonb->>'lock_key' = ?)
		ORDER BY k FOR UPDATE`, lease, conn, key)
	if err != nil {
		return false, err
	}
	var matchKey string
	var match pendingRevoke
	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		var p pendingRevoke
		if json.Unmarshal([]byte(v), &p) == nil && p.Pending && p.Lease == lease && p.Conn == conn && (p.LockKey == "" || p.LockKey == key) {
			matchKey, match = k, p
			break
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if matchKey == "" {
		return false, nil
	}
	revID, _ := strconv.ParseInt(strings.TrimPrefix(matchKey, "oauth.revoke."), 10, 64)
	b, _ := json.Marshal(g)
	s.rotatePendingRevokeGrant(&match, revID, b)
	markPendingRevokeRunnable(&match)
	vb, _ := json.Marshal(match)
	_, err = tx.Exec(`UPDATE kv SET v = ? WHERE k = ?`, string(vb), matchKey)
	return err == nil, err
}

// queuePendingRevokeTx deletes the locally-revoked grant and stores its newest sealed
// credentials under an independent job key so subsequent reconnects neither overwrite nor
// get deleted by this pending upstream revocation.
func (s *Server) queuePendingRevokeTx(tx Tx, revID int64, coworker, conn string, g oauthGrant) error {
	if _, err := tx.Exec(`DELETE FROM grants WHERE coworker = ? AND conn = ? AND refreshing_until = ?`, coworker, conn, -revID); err != nil {
		return err
	}
	_, _ = tx.Exec(`DELETE FROM connection_state WHERE coworker = ? AND conn = ? AND status <> ?`, coworker, conn, stateFailed)
	kvKey := pendingRevokeKey(revID)
	var p pendingRevoke
	var raw string
	if tx.QueryRow(`SELECT v FROM kv WHERE k = ? FOR UPDATE`, kvKey).Scan(&raw) == nil {
		_ = json.Unmarshal([]byte(raw), &p)
	}
	if p.Coworker == "" {
		p.Coworker, p.Conn, p.Actor = coworker, conn, "tahoma"
	}
	b, _ := json.Marshal(g)
	s.rotatePendingRevokeGrant(&p, revID, b)
	markPendingRevokeRunnable(&p)
	vb, _ := json.Marshal(p)
	if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, kvKey, string(vb)); err != nil {
		return err
	}
	return nil
}

type deletedGrant struct {
	owner          string
	sealKey        string
	sealed         []byte
	extraSealed    [][]byte
	fromEnded      bool
	localAudited   bool
	alreadyHandled bool
	done           bool
	pendingKey     string
	pendingRaw     string
	pendingJob     pendingRevoke
}

func (s *Server) deleteRevocableGrant(lockKey, coworker, conn string, revID int64) (deletedGrant, error) {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return deletedGrant{}, err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if revID == 0 {
				return deletedGrant{}, newNoGrantError(coworker, conn)
			}
		} else {
			return deletedGrant{}, err
		}
	}
	var locked bool
	if err := tx.QueryRow(`SELECT pg_try_advisory_xact_lock(hashtext(?))`, lockKey).Scan(&locked); err != nil {
		return deletedGrant{}, err
	}
	if !locked {
		return deletedGrant{}, nil // defer rolls back immediately, releasing the DB connection before sleeping
	}
	if revID > 0 {
		var raw string
		k := pendingRevokeKey(revID)
		err = tx.QueryRow(`SELECT v FROM kv WHERE k = ?`, k).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return deletedGrant{}, err
		}
		if err == nil {
			var p pendingRevoke
			if json.Unmarshal([]byte(raw), &p) == nil && (len(p.Sealed) > 0 || len(p.ExtraSealed) > 0) {
				if p.Pending && p.LockKey != "" && p.LockKey != lockKey {
					if s.testBeforeAliasProbe != nil {
						s.testBeforeAliasProbe()
					}
					if s.aliasLockHeldTx(tx, p.LockKey) {
						return deletedGrant{}, nil
					}
					// tx now holds p.LockKey: re-read kv in case a pre-rename renewal
					// finalized and unlocked p.LockKey between the initial read and lock probe.
					var freshRaw string
					rErr := tx.QueryRow(`SELECT v FROM kv WHERE k = ?`, k).Scan(&freshRaw)
					if rErr != nil {
						if !errors.Is(rErr, sql.ErrNoRows) {
							return deletedGrant{}, rErr
						}
						raw = ""
					} else {
						var freshP pendingRevoke
						if json.Unmarshal([]byte(freshRaw), &freshP) == nil && (len(freshP.Sealed) > 0 || len(freshP.ExtraSealed) > 0) {
							if freshP.Pending && freshP.LockKey != "" && freshP.LockKey != lockKey && freshP.LockKey != p.LockKey && s.aliasLockHeldTx(tx, freshP.LockKey) {
								return deletedGrant{}, nil
							}
							raw, p = freshRaw, freshP
						} else {
							raw = ""
						}
					}
				}
				if raw != "" {
					if err := tx.Commit(); err != nil {
						return deletedGrant{}, err
					}
					ownerName := p.Coworker
					if ownerName == "" {
						ownerName = coworker
					}
					return deletedGrant{
						owner:        ownerName,
						localAudited: p.LocalAudited,
						done:         true,
						pendingKey:   k,
						pendingRaw:   raw,
						pendingJob:   p,
					}, nil
				}
			}
		}
		// Fallback if grants still carries -revID.
		var sealed []byte
		err = tx.QueryRow(`DELETE FROM grants WHERE coworker = ? AND conn = ? AND refreshing_until = ? RETURNING tokens`, coworker, conn, -revID).Scan(&sealed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return deletedGrant{}, err
		}
		if err == nil {
			if _, err := tx.Exec(`DELETE FROM connection_state WHERE coworker = ? AND conn = ? AND status <> ?`, coworker, conn, stateFailed); err != nil {
				return deletedGrant{}, err
			}
			if err := tx.Commit(); err != nil {
				return deletedGrant{}, err
			}
			return deletedGrant{owner: coworker, sealed: sealed, done: true}, nil
		}
		// Never delete a replacement grant created after our revocation; fall through only to ended revoke_tokens.
		err = tx.QueryRow(`DELETE FROM connection_state WHERE coworker = ? AND conn = ? AND octet_length(revoke_tokens) > 0 RETURNING revoke_tokens`, coworker, conn).Scan(&sealed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return deletedGrant{}, err
		}
		if err == nil {
			if err := tx.Commit(); err != nil {
				return deletedGrant{}, err
			}
			return deletedGrant{owner: coworker, sealed: sealed, fromEnded: true, done: true}, nil
		}
		return deletedGrant{owner: coworker, alreadyHandled: true, done: true}, nil
	}
	var rfUntil int64
	if err := tx.QueryRow(`SELECT refreshing_until FROM grants WHERE coworker = ? AND conn = ? FOR UPDATE`, coworker, conn).Scan(&rfUntil); err == nil && rfUntil > 0 {
		if cwInst, cwErr := coworkerInst(tx, coworker); cwErr == nil && cwInst != "" {
			if rec, ok := s.readRefreshLockTx(tx, cwInst, conn); ok && rec.LockKey != lockKey && s.aliasLockHeldTx(tx, rec.LockKey) {
				return deletedGrant{}, nil
			}
		}
	}
	var sealed []byte
	fromEnded := false
	err = tx.QueryRow(`DELETE FROM grants WHERE coworker = ? AND conn = ? RETURNING tokens`, coworker, conn).Scan(&sealed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return deletedGrant{}, err
	}
	if err == nil {
		if _, err := tx.Exec(`DELETE FROM connection_state WHERE coworker = ? AND conn = ?`, coworker, conn); err != nil {
			return deletedGrant{}, err
		}
	} else {
		err = tx.QueryRow(`DELETE FROM connection_state WHERE coworker = ? AND conn = ? AND octet_length(revoke_tokens) > 0 RETURNING revoke_tokens`, coworker, conn).Scan(&sealed)
		if errors.Is(err, sql.ErrNoRows) {
			return deletedGrant{}, newNoGrantError(coworker, conn)
		}
		if err != nil {
			return deletedGrant{}, err
		}
		fromEnded = true
	}
	if err := tx.Commit(); err != nil {
		return deletedGrant{}, err
	}
	return deletedGrant{owner: coworker, sealed: sealed, fromEnded: fromEnded, done: true}, nil
}

func (s *Server) grantHasRefreshLease(coworker, conn string) bool {
	var rfUntil int64
	if s.S.DB.QueryRow(`SELECT refreshing_until FROM grants WHERE coworker = ? AND conn = ?`, coworker, conn).Scan(&rfUntil) == nil {
		return rfUntil > 0
	}
	rows, err := s.S.DB.Query(`SELECT v FROM kv WHERE k LIKE 'oauth.revoke.%'`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		rows.Scan(&v)
		var p pendingRevoke
		if json.Unmarshal([]byte(v), &p) == nil && p.Pending && p.Coworker == coworker && p.Conn == conn {
			return true
		}
	}
	return false
}

func (s *Server) finishDeletedGrant(coworker, conn, actor string, dg deletedGrant) bool {
	confirmed := true
	owner := dg.owner
	if owner == "" {
		owner = coworker
	}
	if dg.pendingKey != "" {
		rawV, p := dg.pendingRaw, dg.pendingJob
		if p.Pending {
			promotedV, promotedP, ok := s.promotePendingRevoke(dg.pendingKey, rawV, p)
			if !ok {
				confirmed = false
			} else {
				rawV, p = promotedV, promotedP
			}
		}
		if !p.Pending {
			confirmed, _ = s.claimAndRevokePending(dg.pendingKey, rawV, p)
		}
	} else if !dg.alreadyHandled {
		confirmed = s.finishRevoke(owner, conn, actor, dg.sealKey, dg.sealed, dg.extraSealed, dg.fromEnded, !dg.localAudited)
	}
	retConfirmed, hasRetired, retErr := s.revokeRetiredForConn(owner, conn, actor)
	if retErr != nil {
		confirmed = false
	} else if hasRetired {
		confirmed = confirmed && retConfirmed
	}
	return confirmed
}

func (s *Server) checkRetiredOnNoGrant(coworker, conn, actor string, err error) (confirmed, ok bool, retErr error) {
	var noGrant noGrantError
	if errors.As(err, &noGrant) {
		return s.revokeRetiredForConn(coworker, conn, actor)
	}
	return false, false, nil
}

func (s *Server) revokeGrantLoop(coworker, conn, actor string, waitLimit, poll time.Duration, forceMarkOnTimeout bool) (confirmed bool, err error) {
	lockKey := "grant/" + coworker + "/" + conn
	deadline := time.Now().Add(waitLimit)
	var revID int64
	deleteOrRetired := func(id int64) (dg deletedGrant, retired, handled bool, err error) {
		dg, err = s.deleteRevocableGrant(lockKey, coworker, conn, id)
		if err != nil {
			retired, handled, retErr := s.checkRetiredOnNoGrant(coworker, conn, actor, err)
			if retErr != nil {
				return deletedGrant{}, false, false, retErr
			}
			if handled {
				return deletedGrant{}, retired, true, nil
			}
			return deletedGrant{}, false, false, err
		}
		return dg, false, false, nil
	}
	for {
		dg, retired, handled, err := deleteOrRetired(revID)
		if err != nil {
			return false, err
		}
		if handled {
			return retired, nil
		}
		if dg.done {
			return s.finishDeletedGrant(coworker, conn, actor, dg), nil
		}
		if revID == 0 && s.grantHasRefreshLease(coworker, conn) {
			if adopted, ok := s.markGrantRevoked(coworker, conn, actor, randRevokeID()); ok {
				revID = adopted
			}
		}
		if s.testRevokeWait != nil {
			s.testRevokeWait()
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			if forceMarkOnTimeout && revID == 0 {
				// Pre-upgrade replica still holds lock: remove grants before returning so it is unusable locally.
				if _, markErr := s.markGrantRevokedErr(coworker, conn, actor, randRevokeID()); markErr != nil {
					var noGrant noGrantError
					if errors.As(markErr, &noGrant) {
						dg2, retired2, handled2, delErr := deleteOrRetired(0)
						if delErr != nil {
							return false, delErr
						}
						if handled2 {
							return retired2, nil
						}
						if dg2.done {
							return s.finishDeletedGrant(coworker, conn, actor, dg2), nil
						}
					}
					return false, markErr
				}
			}
			return false, fmt.Errorf("revoking %s: %w", conn, errGrantBusy)
		}
		time.Sleep(min(poll, rem))
	}
}

func (s *Server) revokeGrantWithLimit(coworker, conn, actor string, waitLimit time.Duration) (confirmed bool, err error) {
	return s.revokeGrantLoop(coworker, conn, actor, waitLimit, 50*time.Millisecond, true)
}

func (s *Server) revokeGrant(coworker, conn, actor string) (confirmed bool, err error) {
	return s.revokeGrantWithLimit(coworker, conn, actor, s.revokeLockWait())
}

func (s *Server) revokeConnPastBusy(coworker, conn, actor string) error {
	_, err := s.revokeGrantLoop(coworker, conn, actor, s.revokeBusyTimeout(), 25*time.Millisecond, false)
	return err
}

func (s *Server) auditUnconfirmedRevoke(coworker, conn string) {
	s.Log.Warn("the service did not confirm a revoke", "coworker", coworker, "connection", conn)
	s.S.Audit("tahoma", coworker, "revoke", conn+": the service did not confirm the revoke")
}

func (s *Server) finishRevoke(coworker, conn, actor, sealKey string, sealed []byte, extraSealed [][]byte, fromEnded, recordActor bool) bool {
	if recordActor {
		s.S.Audit(actor, coworker, "revoke", conn)
	}
	confirmed := s.sendRevokeRequests(coworker, conn, sealKey, sealed, extraSealed, fromEnded)
	if !confirmed {
		s.auditUnconfirmedRevoke(coworker, conn)
	}
	return confirmed
}

type kvPair struct{ k, v string }

func forEachKVPair(rows *sql.Rows, fn func(kvPair)) error {
	defer rows.Close()
	for rows.Next() {
		var x kvPair
		rows.Scan(&x.k, &x.v)
		fn(x)
	}
	return rows.Err()
}

func scanKVPairs(rows *sql.Rows) ([]kvPair, error) {
	var items []kvPair
	err := forEachKVPair(rows, func(x kvPair) { items = append(items, x) })
	return items, err
}

func (s *Server) enqueueOverflowRetiredTx(tx Tx, coworker, conn string, nowTs int64) error {
	rows, err := tx.Query(`
		SELECT k, v FROM kv
		WHERE k LIKE 'oauth.retired.%'
		  AND left(ltrim(v), 1) = '{'
		  AND coalesce(v::jsonb->>'coworker', '') = ?
		  AND coalesce(v::jsonb->>'conn', '') = ?
		ORDER BY coalesce((v::jsonb->>'created_at')::bigint, 0) DESC, k DESC
		OFFSET ?`, coworker, conn, maxRetiredPerConn)
	if err != nil {
		return err
	}
	type item struct {
		k string
		p pendingRevoke
	}
	var overflow []item
	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		var p pendingRevoke
		if json.Unmarshal([]byte(v), &p) == nil && p.Coworker == coworker && p.Conn == conn {
			overflow = append(overflow, item{k: k, p: p})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range overflow {
		if _, err := tx.Exec(`DELETE FROM kv WHERE k = ?`, x.k); err != nil {
			return err
		}
		x.p.NextAt = nowTs
		x.p.Pending = false
		if x.p.Actor == "" {
			x.p.Actor = "tahoma"
		}
		nb, _ := json.Marshal(x.p)
		if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)`, pendingRevokeKey(randRevokeID()), string(nb)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) sendRevokeRequests(coworker, conn, sealKey string, sealed []byte, extraSealed [][]byte, fromEnded bool) bool {
	if sealKey == "" {
		sealKey = "grant/" + coworker + "/" + conn
	}
	blobs := make([][]byte, 0, 1+len(extraSealed))
	if len(sealed) > 0 {
		blobs = append(blobs, sealed)
	}
	blobs = append(blobs, extraSealed...)
	type revokeTarget struct {
		g          oauthGrant
		byProvider bool
	}
	var targets []revokeTarget
	for _, sb := range blobs {
		if len(sb) == 0 {
			continue
		}
		raw, err := s.S.open(sealKey, sb)
		var g oauthGrant
		if err != nil || json.Unmarshal(raw, &g) != nil {
			continue
		}
		p, byProvider := s.providerGrant(conn, g)
		if byProvider {
			g.RevokeURL = p.RevokeURL
			if srv, err := s.providerServer(p); err == nil { // without the pair the token alone is sent
				g.ClientID, g.ClientSecret = srv.ClientID, srv.ClientSecret
			}
		}
		if g.RevokeURL == "" {
			continue
		}
		if !validAuthURL(g.RevokeURL) {
			s.Log.Warn("ignoring invalid revocation URL", "coworker", coworker, "connection", conn)
			return false
		}
		targets = append(targets, revokeTarget{g: g, byProvider: byProvider})
	}
	if len(targets) == 0 {
		return true // nothing to send, as before
	}
	type sentKey struct {
		revokeURL, clientID, token string
	}
	seen := make(map[sentKey]bool)
	confirmed := true
	for i, tgt := range targets {
		g := tgt.g
		revokeClient := *s.oauthClientFor(tgt.byProvider, g.Resource)
		revokeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		for _, t := range []string{g.Refresh, g.Access} {
			if t == "" {
				continue
			}
			k := sentKey{revokeURL: g.RevokeURL, clientID: g.ClientID, token: t}
			if seen[k] {
				continue
			}
			seen[k] = true
			form := url.Values{"token": {t}, "client_id": {g.ClientID}}
			if g.ClientSecret != "" {
				form.Set("client_secret", g.ClientSecret)
			}
			ok := false
			ctx, cancel := context.WithTimeout(context.Background(), tokenRequestTimeout)
			if req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, g.RevokeURL, strings.NewReader(form.Encode())); reqErr == nil {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				if resp, doErr := revokeClient.Do(req); doErr == nil {
					resp.Body.Close()
					ok = resp.StatusCode/100 == 2
				}
			}
			cancel()
			if fromEnded || i > 0 {
				confirmed = confirmed && ok
			} else if t == g.Refresh || g.Refresh == "" {
				confirmed = ok
			}
		}
	}
	return confirmed
}

func (s *Server) revokeRetiredForConn(coworker, conn, actor string) (confirmed, found bool, err error) {
	const batchLimit = 50
	confirmed = true
	after := ""
	for {
		rows, err := s.S.DB.Query(`
			SELECT k, v FROM kv
			WHERE (k LIKE 'oauth.retired.%' OR k LIKE 'oauth.revoke.%')
			  AND k > ?
			  AND left(ltrim(v), 1) = '{'
			  AND coalesce(v::jsonb->>'coworker', '') = ?
			  AND coalesce(v::jsonb->>'conn', '') = ?
			ORDER BY k LIMIT ?`, after, coworker, conn, batchLimit)
		if err != nil {
			s.Log.Warn("querying retired revocations failed", "coworker", coworker, "connection", conn, "err", err)
			return false, found, err
		}
		items, rowsErr := scanKVPairs(rows)
		if rowsErr != nil {
			s.Log.Warn("reading retired revocations failed", "coworker", coworker, "connection", conn, "err", rowsErr)
			return false, found, rowsErr
		}
		if len(items) == 0 {
			break
		}
		after = items[len(items)-1].k
		for _, x := range items {
			var p pendingRevoke
			if json.Unmarshal([]byte(x.v), &p) != nil || p.Coworker != coworker || p.Conn != conn {
				continue
			}
			if strings.HasPrefix(x.k, "oauth.retired.") {
				var raw string
				if s.S.DB.QueryRow(`DELETE FROM kv WHERE k = ? AND v = ? RETURNING v`, x.k, x.v).Scan(&raw) != nil {
					continue
				}
				found = true
				if !s.finishRevoke(p.Coworker, p.Conn, actor, p.SealKey, p.Sealed, p.ExtraSealed, p.FromEnded, true) {
					confirmed = false
				}
				continue
			}
			if p.Pending {
				promotedV, promotedP, ok := s.promotePendingRevoke(x.k, x.v, p)
				if !ok {
					found = true
					confirmed = false
					continue
				}
				x.v, p = promotedV, promotedP
			}
			found = true
			if c, _ := s.claimAndRevokePending(x.k, x.v, p); !c {
				confirmed = false
			}
		}
		if len(items) < batchLimit {
			break
		}
	}
	return confirmed, found, nil
}

// sweepExpiredRevokeTokens clears retained ended/retired credentials only once their
// access token expiry is known to have passed (refresh tokens on those records have
// already been rejected terminally), avoiding premature deletion while tokens are live.
// It uses keyset cursors across batches so earlier unknown/future-expiry records cannot
// starve later expired credentials.
func (s *Server) sweepExpiredRevokeTokens(t time.Time) {
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()

	nowUnix := t.Unix()
	const batchLimit = 50
	const maxPerTick = 500

	for scanned, work := 0, 0; work < batchLimit && scanned < maxPerTick; {
		rows, err := s.S.DB.Query(
			`SELECT coworker, conn, revoke_tokens FROM connection_state WHERE octet_length(revoke_tokens) > 0 AND (coworker, conn) > (?, ?) ORDER BY coworker, conn LIMIT ?`,
			s.stateSweepCoworker, s.stateSweepConn, batchLimit,
		)
		if err != nil {
			break
		}
		type csRow struct {
			coworker, conn string
			toks           []byte
		}
		var list []csRow
		for rows.Next() {
			var r csRow
			rows.Scan(&r.coworker, &r.conn, &r.toks)
			list = append(list, r)
		}
		rows.Close()
		if len(list) == 0 {
			s.stateSweepCoworker, s.stateSweepConn = "", ""
			break
		}
		for _, r := range list {
			scanned++
			work++
			raw, openErr := s.S.open("grant/"+r.coworker+"/"+r.conn, r.toks)
			var g oauthGrant
			if openErr == nil && json.Unmarshal(raw, &g) == nil && g.Expiry > 0 && g.Expiry < nowUnix {
				s.S.DB.Exec(`UPDATE connection_state SET revoke_tokens = ''::bytea WHERE coworker = ? AND conn = ? AND revoke_tokens = ?`, r.coworker, r.conn, r.toks)
			}
		}
		if len(list) < batchLimit {
			s.stateSweepCoworker, s.stateSweepConn = "", ""
			break
		}
		last := list[len(list)-1]
		s.stateSweepCoworker, s.stateSweepConn = last.coworker, last.conn
	}

	for scanned, work := 0, 0; work < batchLimit && scanned < maxPerTick; {
		rows, err := s.S.DB.Query(
			`SELECT k, v FROM kv WHERE k LIKE 'oauth.retired.%' AND k > ? ORDER BY k LIMIT ?`,
			s.retiredSweepAfter, batchLimit,
		)
		if err != nil {
			break
		}
		items, _ := scanKVPairs(rows)
		if len(items) == 0 {
			s.retiredSweepAfter = ""
			break
		}
		for _, x := range items {
			scanned++
			var p pendingRevoke
			if json.Unmarshal([]byte(x.v), &p) != nil {
				continue
			}
			if p.Expiry < 0 {
				continue // unknown expiry recorded at retirement; skip decryption
			}
			if p.Expiry > 0 {
				if p.Expiry < nowUnix {
					work++
					s.S.DB.Exec(`DELETE FROM kv WHERE k = ? AND v = ?`, x.k, x.v)
				}
				continue
			}
			work++
			sealKey := p.SealKey
			if sealKey == "" {
				sealKey = "grant/" + p.Coworker + "/" + p.Conn
			}
			raw, openErr := s.S.open(sealKey, p.Sealed)
			var g oauthGrant
			if openErr == nil && json.Unmarshal(raw, &g) == nil && g.Expiry > 0 && g.Expiry < nowUnix {
				s.S.DB.Exec(`DELETE FROM kv WHERE k = ? AND v = ?`, x.k, x.v)
			}
		}
		if len(items) < batchLimit {
			s.retiredSweepAfter = ""
			break
		}
		s.retiredSweepAfter = items[len(items)-1].k
	}
}

func (s *Server) promotePendingRevoke(k, rawV string, p pendingRevoke) (string, pendingRevoke, bool) {
	revID, err := strconv.ParseInt(strings.TrimPrefix(k, "oauth.revoke."), 10, 64)
	if err != nil || revID <= 0 {
		s.S.DB.Exec(`DELETE FROM kv WHERE k = ? AND v = ?`, k, rawV)
		return "", pendingRevoke{}, false
	}
	tx, err := s.S.DB.Begin()
	if err != nil {
		return "", pendingRevoke{}, false
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, p.Coworker); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", pendingRevoke{}, false
	}
	lockKey := p.LockKey
	if lockKey == "" {
		lockKey = "grant/" + p.Coworker + "/" + p.Conn
	}
	var locked bool
	if err := tx.QueryRow(`SELECT pg_try_advisory_xact_lock(hashtext(?))`, lockKey).Scan(&locked); err != nil || !locked {
		return "", pendingRevoke{}, false // renewal is still live on another process
	}
	var sealed []byte
	err = tx.QueryRow(`DELETE FROM grants WHERE coworker = ? AND conn = ? AND refreshing_until = ? RETURNING tokens`, p.Coworker, p.Conn, -revID).Scan(&sealed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", pendingRevoke{}, false
	}
	if err == nil {
		_, _ = tx.Exec(`DELETE FROM connection_state WHERE coworker = ? AND conn = ? AND status <> ?`, p.Coworker, p.Conn, stateFailed)
		if plain, openErr := s.S.open("grant/"+p.Coworker+"/"+p.Conn, sealed); openErr == nil {
			s.rotatePendingRevokeGrant(&p, revID, plain)
		} else {
			if len(p.Sealed) > 0 && p.SealKey != "" {
				if oldRaw, err := s.S.open(p.SealKey, p.Sealed); err == nil {
					p.ExtraSealed = append(p.ExtraSealed, s.S.seal("grant/"+p.Coworker+"/"+p.Conn, oldRaw))
				}
			} else if len(p.Sealed) > 0 {
				p.ExtraSealed = append(p.ExtraSealed, p.Sealed)
			}
			if p.SealKey != "" {
				for i, ex := range p.ExtraSealed {
					if i == len(p.ExtraSealed)-1 && len(p.Sealed) > 0 {
						continue
					}
					if raw, err := s.S.open(p.SealKey, ex); err == nil {
						p.ExtraSealed[i] = s.S.seal("grant/"+p.Coworker+"/"+p.Conn, raw)
					}
				}
			}
			p.Sealed = sealed
			p.SealKey = ""
		}
	} else if len(p.Sealed) == 0 && len(p.ExtraSealed) == 0 {
		// Orphaned placeholder with no tokens left anywhere.
		tx.Exec(`DELETE FROM kv WHERE k = ? AND v = ?`, k, rawV)
		tx.Commit()
		return "", pendingRevoke{}, false
	}
	// Start retention from when the abandoned placeholder becomes runnable, not placeholder creation.
	markPendingRevokeRunnable(&p)
	nb, _ := json.Marshal(p)
	newV := string(nb)
	res, err := tx.Exec(`UPDATE kv SET v = ? WHERE k = ? AND v = ?`, newV, k, rawV)
	if err != nil {
		return "", pendingRevoke{}, false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var curV string
		if sErr := tx.QueryRow(`SELECT v FROM kv WHERE k = ?`, k).Scan(&curV); sErr == nil {
			var curP pendingRevoke
			if json.Unmarshal([]byte(curV), &curP) == nil && !curP.Pending && (len(curP.Sealed) > 0 || len(curP.ExtraSealed) > 0) {
				if err := tx.Commit(); err == nil {
					return curV, curP, true
				}
			}
		}
		return "", pendingRevoke{}, false
	}
	if err := tx.Commit(); err != nil {
		return "", pendingRevoke{}, false
	}
	return newV, p, true
}

const revokeClaimLease = 2*tokenRequestTimeout + 10*time.Second

// claimAndRevokePending attempts one upstream revoke under an atomic kv lease, deleting
// the job only when confirmed or exhausted and otherwise scheduling bounded backoff.
func (s *Server) claimAndRevokePending(k, rawV string, p pendingRevoke) (confirmed, attempted bool) {
	nowTs := now()
	if p.Pending || p.LeaseUntil > nowTs || p.NextAt > nowTs {
		return false, false
	}
	claimed := p
	claimed.LeaseUntil = nowTs + int64(revokeClaimLease.Seconds())
	claimed.Attempts++
	cb, _ := json.Marshal(claimed)
	claimedJSON := string(cb)
	res, err := s.S.DB.Exec(`UPDATE kv SET v = ? WHERE k = ? AND v = ?`, claimedJSON, k, rawV)
	if err != nil {
		return false, false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, false
	}
	if s.sendRevokeRequests(p.Coworker, p.Conn, p.SealKey, p.Sealed, p.ExtraSealed, p.FromEnded) {
		if !p.LocalAudited {
			s.S.Audit(p.Actor, p.Coworker, "revoke", p.Conn)
		}
		s.S.DB.Exec(`DELETE FROM kv WHERE k = ? AND v = ?`, k, claimedJSON)
		return true, true
	}
	if claimed.Attempts >= maxRevokeAttempts {
		s.auditUnconfirmedRevoke(p.Coworker, p.Conn)
		s.S.DB.Exec(`DELETE FROM kv WHERE k = ? AND v = ?`, k, claimedJSON)
		return false, true
	}
	retry := claimed
	retry.LeaseUntil = 0
	if s.revokeRetryDelay < 0 {
		retry.NextAt = now()
	} else {
		base := 15 * time.Second
		if s.revokeRetryDelay > 0 {
			base = s.revokeRetryDelay
		}
		backoff := min(5*time.Minute, base<<uint(claimed.Attempts-1))
		retry.NextAt = now() + int64(backoff.Seconds())
	}
	rb, _ := json.Marshal(retry)
	s.S.DB.Exec(`UPDATE kv SET v = ? WHERE k = ? AND v = ?`, string(rb), k, claimedJSON)
	return false, true
}

func (s *Server) reapPendingRevokes() {
	const (
		maxBatch   = 25
		maxWorkers = 8
		maxPerConn = 2
	)
	s.sweepMu.Lock()
	promoteAfter := s.promoteSweepAfter
	s.sweepMu.Unlock()
	fetchPending := func(after string) ([]kvPair, error) {
		pendRows, err := s.S.DB.Query(`
			SELECT k, v FROM kv
			WHERE k LIKE 'oauth.revoke.%'
			  AND k > ?
			  AND left(ltrim(v), 1) = '{'
			  AND coalesce((v::jsonb->>'pending')::boolean, false)
			ORDER BY k LIMIT ?`, after, maxBatch)
		if err != nil {
			return nil, err
		}
		return scanKVPairs(pendRows)
	}
	if pend, err := fetchPending(promoteAfter); err != nil {
		s.Log.Warn("querying pending revocations failed", "err", err)
	} else {
		if len(pend) == 0 && promoteAfter != "" {
			pend, err = fetchPending("")
			if err != nil {
				s.Log.Warn("querying pending revocations failed", "err", err)
			}
		}
		if err == nil {
			for _, x := range pend {
				var p pendingRevoke
				if json.Unmarshal([]byte(x.v), &p) == nil && p.Pending {
					s.promotePendingRevoke(x.k, x.v, p)
				}
			}
			nextAfter := ""
			if len(pend) == maxBatch {
				nextAfter = pend[len(pend)-1].k
			}
			s.sweepMu.Lock()
			s.promoteSweepAfter = nextAfter
			s.sweepMu.Unlock()
		}
	}

	nowTs := now()
	keyRows, err := s.S.DB.Query(`
		SELECT k FROM (
			SELECT k,
			       ROW_NUMBER() OVER (PARTITION BY coalesce(v::jsonb->>'coworker', ''), coalesce(v::jsonb->>'conn', '') ORDER BY k) AS rn
			FROM kv
			WHERE k LIKE 'oauth.revoke.%'
			  AND left(ltrim(v), 1) = '{'
			  AND coalesce(v::jsonb->>'coworker', '') <> ''
			  AND NOT coalesce((v::jsonb->>'pending')::boolean, false)
			  AND coalesce((v::jsonb->>'lease_until')::bigint, 0) <= ?
			  AND coalesce((v::jsonb->>'next_at')::bigint, 0) <= ?
		) sub
		ORDER BY rn, k
		LIMIT ?`, nowTs, nowTs, maxBatch)
	if err != nil {
		s.Log.Warn("selecting ready revocations failed", "err", err)
		return
	}
	var keys []string
	for keyRows.Next() {
		var k string
		keyRows.Scan(&k)
		keys = append(keys, k)
	}
	keyRows.Close()
	if len(keys) == 0 {
		return
	}

	rows, err := s.S.DB.Query(`SELECT k, v FROM kv WHERE k = ANY(?) ORDER BY k`, keys)
	if err != nil {
		s.Log.Warn("loading ready revocations failed", "err", err)
		return
	}
	type kvRow struct {
		k, v string
		p    pendingRevoke
	}
	type revokeQueueKey struct{ coworker, conn string }
	byConn := make(map[revokeQueueKey][]kvRow)
	var conns []revokeQueueKey
	totalReady := 0
	for rows.Next() {
		var x kvRow
		rows.Scan(&x.k, &x.v)
		if json.Unmarshal([]byte(x.v), &x.p) != nil || x.p.Coworker == "" || x.p.Pending || x.p.LeaseUntil > nowTs || x.p.NextAt > nowTs {
			continue
		}
		qk := revokeQueueKey{x.p.Coworker, x.p.Conn}
		if _, exists := byConn[qk]; !exists {
			conns = append(conns, qk)
		}
		byConn[qk] = append(byConn[qk], x)
		totalReady++
	}
	rows.Close()
	if totalReady == 0 {
		return
	}

	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	inflight := make(map[revokeQueueKey]int, len(conns))
	failedConn := make(map[revokeQueueKey]bool)
	started := 0
	rr := 0

	nextJob := func() (kvRow, bool) {
		mu.Lock()
		defer mu.Unlock()
		for started < maxBatch {
			for i := 0; i < len(conns); i++ {
				idx := (rr + i) % len(conns)
				qk := conns[idx]
				q := byConn[qk]
				if len(q) == 0 || failedConn[qk] || inflight[qk] >= maxPerConn {
					continue
				}
				job := q[0]
				byConn[qk] = q[1:]
				inflight[qk]++
				started++
				rr = (idx + 1) % len(conns)
				return job, true
			}
			waitable := false
			for _, qk := range conns {
				if len(byConn[qk]) > 0 && !failedConn[qk] && inflight[qk] > 0 {
					waitable = true
					break
				}
			}
			if !waitable {
				break
			}
			cond.Wait()
		}
		cond.Broadcast()
		return kvRow{}, false
	}

	workers := min(totalReady, maxWorkers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				job, ok := nextJob()
				if !ok {
					return
				}
				confirmed, attempted := s.claimAndRevokePending(job.k, job.v, job.p)
				qk := revokeQueueKey{job.p.Coworker, job.p.Conn}
				mu.Lock()
				inflight[qk]--
				if attempted && !confirmed {
					failedConn[qk] = true
				}
				cond.Broadcast()
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

type pendingRevokeOutcome struct {
	conn     string
	retrying bool
}

func (s *Server) retryPendingRevokesForCoworker(coworker string) ([]pendingRevokeOutcome, error) {
	rows, err := s.S.DB.Query(`SELECT k, v FROM kv WHERE k LIKE 'oauth.revoke.%' ORDER BY k`)
	if err != nil {
		return nil, err
	}
	items, err := scanKVPairs(rows)
	if err != nil {
		return nil, err
	}
	byConn := map[string]int{}
	var outcomes []pendingRevokeOutcome
	record := func(conn string, retrying bool) {
		if idx, exists := byConn[conn]; exists {
			if retrying {
				outcomes[idx].retrying = true
			}
			return
		}
		byConn[conn] = len(outcomes)
		outcomes = append(outcomes, pendingRevokeOutcome{conn: conn, retrying: retrying})
	}
	jobQueued := func(k string) bool {
		var still bool
		return s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM kv WHERE k = ?)`, k).Scan(&still) == nil && still
	}
	for _, x := range items {
		var p pendingRevoke
		if json.Unmarshal([]byte(x.v), &p) != nil || p.Coworker != coworker {
			continue
		}
		if p.Pending {
			promotedV, promotedP, ok := s.promotePendingRevoke(x.k, x.v, p)
			if !ok {
				if jobQueued(x.k) {
					record(p.Conn, true)
				}
				continue
			}
			x.v, p = promotedV, promotedP
		}
		confirmed, attempted := s.claimAndRevokePending(x.k, x.v, p)
		if confirmed {
			continue
		}
		if jobQueued(x.k) {
			record(p.Conn, true)
		} else if attempted {
			record(p.Conn, false)
		}
	}
	return outcomes, nil
}

func (s *Server) revocableConns(coworker string) ([]string, error) {
	rows, err := s.S.DB.Query(`SELECT conn FROM grants WHERE coworker = ?
		UNION
		SELECT conn FROM connection_state WHERE coworker = ? AND octet_length(revoke_tokens) > 0
		ORDER BY 1`, coworker, coworker)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for rows.Next() {
		var c string
		rows.Scan(&c)
		seen[c] = true
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	retRows, err := s.S.DB.Query(`SELECT k, v FROM kv WHERE k LIKE 'oauth.retired.%' OR k LIKE 'oauth.revoke.%'`)
	if err != nil {
		return nil, err
	}
	defer retRows.Close()
	for retRows.Next() {
		var k, v string
		retRows.Scan(&k, &v)
		var p pendingRevoke
		if json.Unmarshal([]byte(v), &p) == nil && p.Coworker == coworker && !seen[p.Conn] && (p.Pending || strings.HasPrefix(k, "oauth.retired.")) {
			seen[p.Conn] = true
			out = append(out, p.Conn)
		}
	}
	slices.Sort(out)
	return out, retRows.Err()
}

type Grant struct {
	Conn, GrantedBy     string
	GrantedAt, LastUsed int64
	Ended               bool   `json:",omitempty"`
	EndedError          string `json:",omitempty"`
	EndedAt             int64  `json:",omitempty"`
}

func (s *Server) Grants(coworker string) []Grant {
	rows, err := s.S.DB.Query(`SELECT g.conn, g.granted_by, g.granted_at, g.last_used, `+grantEndedExpr+`,
		coalesce(cs.last_error, ''), coalesce(cs.updated_at, 0)
		FROM grants g
		LEFT JOIN connection_state cs ON cs.coworker = g.coworker AND cs.conn = g.conn
		WHERE g.coworker = ? AND g.refreshing_until >= 0 ORDER BY g.conn`, coworker)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var endedErr string
		var endedAt int64
		rows.Scan(&g.Conn, &g.GrantedBy, &g.GrantedAt, &g.LastUsed, &g.Ended, &endedErr, &endedAt)
		if g.Ended {
			g.EndedError, g.EndedAt = endedErr, endedAt
		}
		out = append(out, g)
	}
	return out
}

// SignIn is where a connection that needs a sign-in, and has none, stands: the newest
// link not used up, and the last sign-in if that one failed or ended.
type SignIn struct {
	Conn             string
	Status           string `json:",omitempty"` // "needs_signin", "failed", or ""
	LinkFor          string // who that link was made for
	LinkEnds         int64  // when that link stops working; 0 if there is none
	Failed, FailedBy string // why the last sign-in failed or ended, and whose it was
	FailedAt         int64
	Revocable        bool `json:",omitempty"`
}

func (s *Server) signIn(coworker, conn string) SignIn {
	in := SignIn{Conn: conn}
	// Nothing deletes an expired link, so this finds the newest even after it stops working.
	s.S.DB.QueryRow(`SELECT requested_by, expires_at FROM oauth_pending WHERE coworker = ? AND conn = ? ORDER BY expires_at DESC LIMIT 1`, coworker, conn).
		Scan(&in.LinkFor, &in.LinkEnds)
	// An error is left out once a sign-in that worked, or a revoke, comes after it.
	// An older Tahoma, during a deploy, signs in without recording it: its grant
	// replaces the sealed tokens, so its hash differs from grant_hash and ended_hash.
	s.S.DB.QueryRow(`SELECT cs.status, cs.last_error, cs.actor, cs.updated_at, octet_length(cs.revoke_tokens) > 0 FROM connection_state cs
		WHERE cs.coworker = ? AND cs.conn = ? AND cs.status IN (?, ?)
		  AND NOT EXISTS (SELECT 1 FROM grants g WHERE g.coworker = cs.coworker AND g.conn = cs.conn
			AND g.refreshing_until >= 0 AND NOT `+grantEndedExpr+`
			AND ((cs.grant_hash <> '' AND encode(sha256(g.tokens), 'hex') <> cs.grant_hash) OR (cs.grant_hash = '' AND (encode(sha256(g.tokens), 'hex') <> '' OR g.granted_at > cs.updated_at))))`,
		coworker, conn, stateFailed, stateNeedsSignIn).
		Scan(&in.Status, &in.Failed, &in.FailedBy, &in.FailedAt, &in.Revocable)
	return in
}

func (s *Server) connected(coworker, conn string) bool {
	var ok bool
	s.S.DB.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM grants g
		LEFT JOIN connection_state cs ON cs.coworker = g.coworker AND cs.conn = g.conn
		WHERE g.coworker = ? AND g.conn = ? AND g.refreshing_until >= 0 AND NOT `+grantEndedExpr+`
	)`, coworker, conn).Scan(&ok)
	return ok
}

// mcpToolName is the tool a JSON-RPC MCP request calls, or "" for anything else
// (initialize, tools/list, notifications), which is not logged.
func mcpToolName(body []byte) string {
	var req struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &req) != nil || req.Method != "tools/call" {
		return ""
	}
	return req.Params.Name
}

func (s *Server) providerOwned(conn string, g oauthGrant) bool {
	_, ok := s.providerGrant(conn, g)
	return ok
}

func verifyCallbackIssuer(srv oauthServer, q url.Values) error {
	issVals := q["iss"]
	if len(issVals) > 1 {
		return errors.New("ambiguous authorization response iss parameter")
	}
	if srv.IssRequired && len(issVals) == 0 {
		return errors.New("authorization response omitted required iss parameter")
	}
	if len(issVals) == 1 && (srv.Issuer == "" || issVals[0] != srv.Issuer) {
		return errors.New("authorization response issuer does not match expected server")
	}
	return nil
}
