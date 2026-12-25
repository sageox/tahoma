package tahoma

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sageox/tahoma/internal/albauth"
	"golang.org/x/oauth2"
)

func authReasonErr(reason string, err error) error {
	return albauth.ReasonError{Reason: reason, Err: err}
}

const (
	oidcSessionCookie     = "tahoma_session"
	oidcHostSessionCookie = "__Host-tahoma_session"
	oidcStateCookie       = "tahoma_oidc_state"
	oidcHostStateCookie   = "__Host-tahoma_oidc_state"
	oidcLoggedOutPath     = "/auth/logged-out"

	oidcSessionTTL           = 8 * time.Hour
	oidcStateTTL             = 10 * time.Minute
	oidcCacheTTL             = time.Hour
	oidcJWKSRefreshCooldown  = 30 * time.Second
	oidcFailureBackoff       = 15 * time.Second
	oidcMaxFailureBackoff    = 5 * time.Minute
	oidcHTTPTimeout          = 10 * time.Second
	oidcClockSkew            = 60 * time.Second
	oidcSessionRevokeRefresh = 5 * time.Second
	oidcRevokeClockSkew      = 5 * time.Minute
	oidcMaxUsedStates        = 16384
	oidcMaxRevokedSessions   = 16384
	oidcMaxNextPathLen       = 512
)

type oidcMetadata struct {
	Issuer           string   `json:"issuer"`
	AuthURL          string   `json:"authorization_endpoint"`
	TokenURL         string   `json:"token_endpoint"`
	JWKSURI          string   `json:"jwks_uri"`
	TokenAuthMethods []string `json:"token_endpoint_auth_methods_supported"`
}

type oidcJWK struct {
	Kid string
	Alg string
	RSA *rsa.PublicKey
	EC  *ecdsa.PublicKey
}

func (k oidcJWK) supportsAlg(alg string) bool {
	if k.Alg != "" && k.Alg != alg {
		return false
	}
	switch alg {
	case "RS256":
		return k.RSA != nil
	case "ES256":
		return k.EC != nil
	default:
		return false
	}
}

type oidcCall[T any] struct {
	done chan struct{}
	val  T
	err  error
}

type oidcRevokedSnapshot struct {
	entries map[string]int64
	partial bool
}

type oidcCachedValue[T any] struct {
	key        string
	val        T
	at         time.Time
	attempt    time.Time
	retryAfter time.Time
	err        error
	call       *oidcCall[T]
}

func (c *oidcCachedValue[T]) get(
	ctx context.Context,
	mu *sync.Mutex,
	nowFn func() time.Time,
	key string,
	ttl time.Duration,
	forceRefresh bool,
	cooldown time.Duration,
	backoffMsg, panicLabel string,
	onErr func(error) error,
	fetch func(context.Context) (T, time.Duration, error),
) (T, error) {
	var zero T
	now := nowFn()
	mu.Lock()
	if c.key != key {
		c.key = key
		c.val = zero
		c.at = time.Time{}
		c.retryAfter = time.Time{}
		c.err = nil
	}
	if !c.at.IsZero() && now.Sub(c.at) < ttl {
		if !forceRefresh || (cooldown > 0 && !c.attempt.IsZero() && now.Sub(c.attempt) < cooldown) {
			val := c.val
			mu.Unlock()
			return val, nil
		}
	}
	if !c.retryAfter.IsZero() && now.Before(c.retryAfter) {
		err := c.err
		if err == nil {
			err = errors.New(backoffMsg)
		}
		mu.Unlock()
		return zero, err
	}
	if c.call != nil {
		call := c.call
		mu.Unlock()
		select {
		case <-call.done:
			return call.val, call.err
		case <-ctx.Done():
			return zero, ctx.Err()
		}
	}
	call := &oidcCall[T]{done: make(chan struct{})}
	c.call = call
	c.attempt = now
	mu.Unlock()

	go func() {
		var val T
		var backoff time.Duration
		var err error
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("%s panic: %v", panicLabel, p)
				backoff = oidcFailureBackoff
			}
			if err != nil && onErr != nil {
				err = onErr(err)
			}
			mu.Lock()
			if err == nil {
				c.key = key
				c.val = val
				c.at = nowFn()
				c.retryAfter = time.Time{}
				c.err = nil
			} else if c.key == key {
				if backoff <= 0 {
					backoff = oidcFailureBackoff
				}
				c.retryAfter = nowFn().Add(backoff)
				c.err = err
			}
			c.attempt = nowFn()
			if c.call == call {
				c.call = nil
			}
			call.val, call.err = val, err
			close(call.done)
			mu.Unlock()
		}()
		fctx, cancel := context.WithTimeout(context.Background(), oidcHTTPTimeout)
		defer cancel()
		val, backoff, err = fetch(fctx)
	}()

	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

type oidcAuthState struct {
	mu sync.Mutex

	meta oidcCachedValue[oidcMetadata]
	jwks oidcCachedValue[[]oidcJWK]

	usedStates     map[string]int64
	revoked        map[string]int64
	revokedSync    time.Time
	revokedPartial bool
	revokedCall    *oidcCall[oidcRevokedSnapshot]
	maxRevoked     int
	activeSeq      uint64
	activeCancels  map[string]map[uint64]context.CancelFunc

	callbackLimiter installLimiter
	exchangeGate    inflightGate
	httpClients     [2]*http.Client
}

type oidcSessionPayload struct {
	ID      string `json:"id"`
	Email   string `json:"email"`
	Name    string `json:"name,omitempty"`
	Picture string `json:"picture,omitempty"`
	Issuer  string `json:"iss,omitempty"`
	Subject string `json:"sub,omitempty"`
	Exp     int64  `json:"exp"`
}

type oidcStatePayload struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Next     string `json:"next"`
	Exp      int64  `json:"exp"`
}

// cookieSealingKey derives a dedicated AES-256-GCM key from Store's secret key via HKDF
// so cookie sealing never shares the exact DB secret-sealing key directly.
func (s *Server) cookieSealingKey() ([]byte, error) {
	if s == nil || s.S == nil || len(s.S.key) == 0 {
		return nil, errors.New("session key unavailable")
	}
	return hkdf.Key(sha256.New, s.S.key, []byte("tahoma-cookie-salt-v1"), "tahoma-session-cookie-v1", 32)
}

func (s *Server) cookieAAD(prefix string) string {
	return prefix + s.Set.PublicURL + "\x00" + s.Deployment + "\x00" + s.Set.OIDCIssuer + "\x00" + s.Set.OIDCClientID
}

func (s *Server) sessionCookieAAD() string { return s.cookieAAD("tahoma-session-v1:") }
func (s *Server) stateCookieAAD() string   { return s.cookieAAD("tahoma-oidc-state-v1:") }

func (s *Server) cookieGCM() (cipher.AEAD, error) {
	key, err := s.cookieSealingKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s *Server) sealCookiePayload(aad string, v any) (string, error) {
	gcm, err := s.cookieGCM()
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	sealed := gcm.Seal(nonce, nonce, plain, []byte(aad))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (s *Server) openCookiePayload(aad, raw string, dst any) error {
	if raw == "" || len(raw) > 8<<10 {
		return errors.New("invalid cookie size")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return err
	}
	gcm, err := s.cookieGCM()
	if err != nil {
		return err
	}
	if len(sealed) < gcm.NonceSize() {
		return errors.New("cookie payload too short")
	}
	plain, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], []byte(aad))
	if err != nil {
		return err
	}
	return json.Unmarshal(plain, dst)
}

func (s *Server) cookieSecure() bool {
	u, err := url.Parse(s.Set.PublicURL)
	return err == nil && u.Scheme == "https"
}

func (s *Server) oidcSessionCookieName() string {
	if s.cookieSecure() {
		return oidcHostSessionCookie
	}
	return oidcSessionCookie
}

func (s *Server) oidcStateCookieName() string {
	if s.cookieSecure() {
		return oidcHostStateCookie
	}
	return oidcStateCookie
}

func (s *Server) setOIDCCookie(w http.ResponseWriter, name, value string, maxAge int) {
	c := &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	}
	if maxAge < 0 {
		c.Expires = time.Unix(0, 0)
	}
	http.SetCookie(w, c)
}

func (s *Server) setOIDCSessionCookie(w http.ResponseWriter, value string) {
	s.setOIDCCookie(w, s.oidcSessionCookieName(), value, int(oidcSessionTTL.Seconds()))
}

func (s *Server) clearOIDCSessionCookie(w http.ResponseWriter) {
	s.setOIDCCookie(w, s.oidcSessionCookieName(), "", -1)
}

func (s *Server) setOIDCStateCookie(w http.ResponseWriter, value string) {
	s.setOIDCCookie(w, s.oidcStateCookieName(), value, int(oidcStateTTL.Seconds()))
}

func (s *Server) clearOIDCStateCookie(w http.ResponseWriter) {
	s.setOIDCCookie(w, s.oidcStateCookieName(), "", -1)
}

func (s *Server) allowedDomain(domain string) bool {
	return domain != "" && slices.ContainsFunc(s.Set.AllowedDomains, func(d string) bool {
		return strings.EqualFold(d, domain)
	})
}

func (s *Server) allowedEmailDomain(email string) bool {
	_, domain, ok := strings.Cut(strings.ToLower(email), "@")
	return ok && s.allowedDomain(domain)
}

func pruneExpiredUnixMap(m map[string]int64, nowUnix int64, maxEntries int) (evicted bool) {
	for k, exp := range m {
		if exp < nowUnix {
			delete(m, k)
		}
	}
	if len(m) >= maxEntries {
		for k := range m {
			delete(m, k)
			evicted = true
			if len(m) < maxEntries {
				break
			}
		}
	}
	return evicted
}

func (s *Server) isOIDCStateUsedInMemory(state string) bool {
	nowUnix := s.nowUnix()
	s.oidc.mu.Lock()
	defer s.oidc.mu.Unlock()
	exp, ok := s.oidc.usedStates[state]
	return ok && exp >= nowUnix
}

func (s *Server) recordUsedOIDCStateLocked(state string, exp, nowUnix int64) {
	if s.oidc.usedStates == nil {
		s.oidc.usedStates = map[string]int64{}
	}
	pruneExpiredUnixMap(s.oidc.usedStates, nowUnix, oidcMaxUsedStates)
	s.oidc.usedStates[state] = exp
}

func (s *Server) consumeOIDCState(ctx context.Context, state string, exp int64) (consumed bool, err error) {
	nowUnix := s.nowUnix()
	key := "oidc.used." + HashToken(state)

	if s.S != nil && s.S.DB.DB != nil {
		s.oidc.mu.Lock()
		if s.oidc.usedStates != nil {
			pruneExpiredUnixMap(s.oidc.usedStates, nowUnix, oidcMaxUsedStates)
			if uexp, used := s.oidc.usedStates[state]; used && uexp >= nowUnix {
				s.oidc.mu.Unlock()
				return false, nil
			}
		}
		s.oidc.mu.Unlock()

		dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		res, derr := s.S.DB.ExecContext(dbCtx, `INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`, key, strconv.FormatInt(exp, 10))
		if derr != nil {
			return false, derr
		}
		n, rerr := res.RowsAffected()
		if rerr != nil {
			return false, rerr
		}
		s.oidc.mu.Lock()
		s.recordUsedOIDCStateLocked(state, exp, nowUnix)
		s.oidc.mu.Unlock()
		return n > 0, nil
	}

	s.oidc.mu.Lock()
	defer s.oidc.mu.Unlock()
	if s.oidc.usedStates != nil {
		pruneExpiredUnixMap(s.oidc.usedStates, nowUnix, oidcMaxUsedStates)
		if uexp, used := s.oidc.usedStates[state]; used && uexp >= nowUnix {
			return false, nil
		}
	}
	s.recordUsedOIDCStateLocked(state, exp, nowUnix)
	return true, nil
}

func (s *Server) oidcRevokeSyncInterval() time.Duration {
	if s != nil && s.Set.PollEvery > 0 && s.Set.PollEvery < oidcSessionRevokeRefresh {
		return s.Set.PollEvery
	}
	return oidcSessionRevokeRefresh
}

func (s *Server) registerOIDCConnectionCancel(sessionID string, cancel context.CancelFunc) func() {
	s.oidc.mu.Lock()
	if s.oidc.activeCancels == nil {
		s.oidc.activeCancels = map[string]map[uint64]context.CancelFunc{}
	}
	s.oidc.activeSeq++
	seq := s.oidc.activeSeq
	bySeq := s.oidc.activeCancels[sessionID]
	if bySeq == nil {
		bySeq = map[uint64]context.CancelFunc{}
		s.oidc.activeCancels[sessionID] = bySeq
	}
	bySeq[seq] = cancel
	s.oidc.mu.Unlock()
	return func() {
		s.oidc.mu.Lock()
		if m := s.oidc.activeCancels[sessionID]; m != nil {
			delete(m, seq)
			if len(m) == 0 {
				delete(s.oidc.activeCancels, sessionID)
			}
		}
		s.oidc.mu.Unlock()
	}
}

func (s *Server) cancelOIDCConnectionsLocked(id string) []context.CancelFunc {
	m := s.oidc.activeCancels[id]
	if len(m) == 0 {
		return nil
	}
	delete(s.oidc.activeCancels, id)
	out := make([]context.CancelFunc, 0, len(m))
	for _, fn := range m {
		out = append(out, fn)
	}
	return out
}

func (s *Server) revokeOIDCSession(ctx context.Context, id string, exp int64) error {
	if id == "" {
		return nil
	}
	nowUnix := s.nowUnix()
	s.oidc.mu.Lock()
	if existing, ok := s.oidc.revoked[id]; ok && existing >= nowUnix {
		cancels := s.cancelOIDCConnectionsLocked(id)
		s.oidc.mu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		return nil
	}
	s.oidc.mu.Unlock()

	if s.S != nil && s.S.DB.DB != nil {
		dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := s.S.DB.ExecContext(dbCtx, `INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`, "oidc.revoked."+id, strconv.FormatInt(exp, 10)); err != nil {
			return err
		}
	}

	s.oidc.mu.Lock()
	if s.oidc.revoked == nil {
		s.oidc.revoked = map[string]int64{}
	}
	if pruneExpiredUnixMap(s.oidc.revoked, nowUnix, oidcMaxRevokedSessions) {
		s.oidc.revokedPartial = true
	}
	s.oidc.revoked[id] = exp
	cancels := s.cancelOIDCConnectionsLocked(id)
	s.oidc.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	return nil
}

func (s *Server) syncRevokedOIDCSessions(ctx context.Context, now time.Time) (oidcRevokedSnapshot, error) {
	syncInterval := s.oidcRevokeSyncInterval()
	s.oidc.mu.Lock()
	maxRevoked := s.oidc.maxRevoked
	if maxRevoked <= 0 {
		maxRevoked = oidcMaxRevokedSessions
	}
	if !s.oidc.revokedSync.IsZero() && now.Sub(s.oidc.revokedSync) < syncInterval {
		snap := oidcRevokedSnapshot{entries: s.oidc.revoked, partial: s.oidc.revokedPartial}
		s.oidc.mu.Unlock()
		return snap, nil
	}
	if s.oidc.revokedCall != nil {
		call := s.oidc.revokedCall
		s.oidc.mu.Unlock()
		select {
		case <-call.done:
			return call.val, call.err
		case <-ctx.Done():
			return oidcRevokedSnapshot{}, ctx.Err()
		}
	}
	call := &oidcCall[oidcRevokedSnapshot]{done: make(chan struct{})}
	s.oidc.revokedCall = call
	s.oidc.mu.Unlock()

	go func() {
		var snap oidcRevokedSnapshot
		var err error
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("oidc revocation sync panic: %v", p)
			}
			s.oidc.mu.Lock()
			if err == nil {
				nowUnix := s.nowUnix()
				merged := make(map[string]int64, len(snap.entries))
				for sid, exp := range s.oidc.revoked {
					if exp >= nowUnix {
						merged[sid] = exp
					}
				}
				for sid, exp := range snap.entries {
					if exp >= nowUnix {
						merged[sid] = exp
					}
				}
				partial := snap.partial
				if pruneExpiredUnixMap(merged, nowUnix, maxRevoked+1) {
					partial = true
				}
				s.oidc.revoked = merged
				s.oidc.revokedPartial = partial
				s.oidc.revokedSync = s.now()
				snap = oidcRevokedSnapshot{entries: merged, partial: partial}
			}
			if s.oidc.revokedCall == call {
				s.oidc.revokedCall = nil
			}
			call.val, call.err = snap, err
			close(call.done)
			s.oidc.mu.Unlock()
		}()

		dbCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		nowUnix := s.nowUnix()
		rows, qerr := s.S.DB.QueryContext(dbCtx,
			`SELECT k, v FROM kv WHERE k LIKE 'oidc.revoked.%' AND CASE WHEN v ~ '^[0-9]{1,18}$' THEN v::bigint ELSE -1 END >= ? LIMIT ?`,
			nowUnix, maxRevoked+1)
		if qerr != nil {
			err = qerr
			return
		}
		defer rows.Close()
		loaded := map[string]int64{}
		for rows.Next() {
			var k, v string
			if serr := rows.Scan(&k, &v); serr != nil {
				err = serr
				return
			}
			if exp, perr := strconv.ParseInt(v, 10, 64); perr == nil && exp >= nowUnix {
				loaded[strings.TrimPrefix(k, "oidc.revoked.")] = exp
			}
		}
		if rerr := rows.Err(); rerr != nil {
			err = rerr
			return
		}
		partial := pruneExpiredUnixMap(loaded, nowUnix, maxRevoked+1)
		snap = oidcRevokedSnapshot{entries: loaded, partial: partial}
	}()

	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		return oidcRevokedSnapshot{}, ctx.Err()
	}
}

func (s *Server) isOIDCSessionRevoked(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return true, nil
	}
	now := s.now()
	nowUnix := now.Unix()

	s.oidc.mu.Lock()
	if exp, ok := s.oidc.revoked[id]; ok {
		if exp < nowUnix {
			delete(s.oidc.revoked, id)
		} else {
			s.oidc.mu.Unlock()
			return true, nil
		}
	}
	hasDB := s.S != nil && s.S.DB.DB != nil
	needSync := hasDB && (s.oidc.revokedSync.IsZero() || now.Sub(s.oidc.revokedSync) >= s.oidcRevokeSyncInterval())
	partial := s.oidc.revokedPartial
	s.oidc.mu.Unlock()

	if !hasDB {
		return false, nil
	}

	if needSync {
		snap, err := s.syncRevokedOIDCSessions(ctx, now)
		if err != nil {
			return false, err
		}
		s.oidc.mu.Lock()
		exp, ok := s.oidc.revoked[id]
		partial = snap.partial || s.oidc.revokedPartial
		s.oidc.mu.Unlock()
		if ok && exp >= nowUnix {
			return true, nil
		}
	}

	if partial {
		dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var v string
		err := s.S.DB.QueryRowContext(dbCtx, `SELECT v FROM kv WHERE k = ?`, "oidc.revoked."+id).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if exp, perr := strconv.ParseInt(v, 10, 64); perr == nil && exp >= nowUnix {
			return true, nil
		}
	}
	return false, nil
}

// oidcSessionUser verifies the sealed session cookie and enforces active OIDC mode,
// non-revocation (fail-closed on DB errors), and TAHOMA_ALLOWED_EMAIL_DOMAINS on every request.
func (s *Server) oidcSessionUser(r *http.Request) (webUser, error) {
	u, _, _, err := s.oidcSessionUserWithMeta(r)
	return u, err
}

func (s *Server) oidcSessionUserWithMeta(r *http.Request) (webUser, string, int64, error) {
	if s.Set.AuthMode() != "oidc" {
		return webUser{}, "", 0, authReasonErr("oidc_unconfigured", errors.New("OIDC sign-in is not configured"))
	}
	c, err := r.Cookie(s.oidcSessionCookieName())
	if err != nil || c.Value == "" {
		return webUser{}, "", 0, authReasonErr("missing_session", errors.New("no signed-in user"))
	}
	var p oidcSessionPayload
	if err := s.openCookiePayload(s.sessionCookieAAD(), c.Value, &p); err != nil {
		return webUser{}, "", 0, authReasonErr("bad_session", err)
	}
	if p.ID == "" {
		return webUser{}, "", 0, authReasonErr("missing_session_id", errors.New("session missing id"))
	}
	if p.Email == "" || s.nowUnix() > p.Exp {
		return webUser{}, "", 0, authReasonErr("expired_session", errors.New("session expired or missing email"))
	}
	if !s.allowedEmailDomain(p.Email) {
		return webUser{}, "", 0, authReasonErr("domain_not_allowed", fmt.Errorf("%s is not in TAHOMA_ALLOWED_EMAIL_DOMAINS", p.Email))
	}
	revoked, err := s.isOIDCSessionRevoked(r.Context(), p.ID)
	if err != nil {
		return webUser{}, "", 0, authReasonErr("revocation_check_failed", err)
	}
	if revoked {
		return webUser{}, "", 0, authReasonErr("revoked_session", errors.New("session was signed out"))
	}
	return webUser{Email: p.Email, Name: p.Name, Picture: p.Picture, Issuer: p.Issuer, Subject: p.Subject}, p.ID, p.Exp, nil
}

type oidcSessionMetaKey struct{}

type oidcSessionMeta struct {
	id  string
	exp int64
}

func withOIDCSessionMeta(r *http.Request, id string, exp int64) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), oidcSessionMetaKey{}, oidcSessionMeta{id: id, exp: exp}))
}

func oidcSessionMetaFrom(ctx context.Context) (oidcSessionMeta, bool) {
	m, ok := ctx.Value(oidcSessionMetaKey{}).(oidcSessionMeta)
	return m, ok
}

func (s *Server) oidcSessionActive(ctx context.Context, id string, exp int64) bool {
	if s.Set.AuthMode() != "oidc" {
		return true
	}
	if id == "" || exp <= s.nowUnix() {
		return false
	}
	revoked, err := s.isOIDCSessionRevoked(ctx, id)
	return err == nil && !revoked
}

func isLongLivedDashboardRequest(r *http.Request) bool {
	if isWebSocketUpgrade(r) {
		return true
	}
	return r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/") && (strings.HasSuffix(r.URL.Path, "/stream") || strings.HasSuffix(r.URL.Path, "/terminal") || r.URL.Path == "/api/goals/events")
}

// sanitizeNextPath accepts only safe relative dashboard paths to prevent open redirects
// and bounds length so sealed state cookies remain small.
func sanitizeNextPath(raw string) string {
	if raw == "" || len(raw) > oidcMaxNextPathLen || !strings.HasPrefix(raw, "/") {
		return "/"
	}
	if strings.HasPrefix(raw, "//") || strings.Contains(raw, "\\") || hasControlChar(raw) {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.IsAbs() {
		return "/"
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, "\\") {
		return "/"
	}
	if u.Path == "/auth" || strings.HasPrefix(u.Path, "/auth/") {
		return "/"
	}
	return raw
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// validOIDCEndpointURL requires https (or http only when the configured OIDC issuer itself
// is a loopback host for tests), non-empty ASCII host, no userinfo, and refuses
// link-local/multicast/unspecified literal IPs.
func validOIDCEndpointURL(raw string, allowLoopback bool) bool {
	if raw == "" || len(raw) > 2048 || strings.Contains(raw, " ") || hasControlChar(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	host := u.Hostname()
	if host == "" || strings.Contains(host, "%") || !isASCII(host) {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
			return false
		}
		if ip.IsLoopback() && !allowLoopback {
			return false
		}
	}
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") && !allowLoopback {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return allowLoopback && isLoopbackHost(host)
	default:
		return false
	}
}

type oidcEndpointRoundTripper struct {
	base          http.RoundTripper
	allowLoopback bool
}

func (t oidcEndpointRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if !validOIDCEndpointURL(r.URL.String(), t.allowLoopback) {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errors.New("refusing OIDC request to invalid endpoint")
	}
	return t.base.RoundTrip(r)
}

func (s *Server) oidcHTTPClient(allowLoopback bool) *http.Client {
	build := func() *http.Client {
		policy := s.policy
		policy.loopback = allowLoopback
		guarded := policy.clientWith(s.Set.HTTPClient)
		timeout := oidcHTTPTimeout
		if guarded.Timeout > 0 && guarded.Timeout < timeout {
			timeout = guarded.Timeout
		}
		guarded.Timeout = timeout
		guarded.Transport = oidcEndpointRoundTripper{base: guarded.Transport, allowLoopback: allowLoopback}
		guarded.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("refusing OIDC redirect")
		}
		return guarded
	}
	if s == nil {
		return build()
	}
	lbIdx := 0
	if allowLoopback {
		lbIdx = 1
	}
	s.oidc.mu.Lock()
	defer s.oidc.mu.Unlock()
	if c := s.oidc.httpClients[lbIdx]; c != nil {
		return c
	}
	c := build()
	s.oidc.httpClients[lbIdx] = c
	return c
}

func oidcRetryBackoff(resp *http.Response, now time.Time, def time.Duration) time.Duration {
	if resp == nil {
		return def
	}
	raw := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if raw == "" {
		return def
	}
	var wait time.Duration
	if secs, err := strconv.Atoi(raw); err == nil {
		wait = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(raw); err == nil {
		wait = t.Sub(now)
	}
	if wait < def {
		return def
	}
	if wait > oidcMaxFailureBackoff {
		return oidcMaxFailureBackoff
	}
	return wait
}

type oidcLoggedError struct{ err error }

func (e *oidcLoggedError) Error() string { return e.err.Error() }
func (e *oidcLoggedError) Unwrap() error { return e.err }

func (s *Server) respondOIDCMetadataError(w http.ResponseWriter, r *http.Request, err error) {
	var logged *oidcLoggedError
	if !errors.As(err, &logged) {
		s.logOIDCRequestError(r, http.StatusBadGateway, err)
	}
	s.writeOIDCErrorPage(w, r, http.StatusBadGateway, "Sign-in unavailable", "Sign-in is temporarily unavailable. Please try again in a moment.", true)
}

func (s *Server) oidcMetadata(ctx context.Context) (oidcMetadata, error) {
	issuer := s.Set.OIDCIssuer
	if issuer == "" {
		return oidcMetadata{}, errors.New("OIDC issuer is not configured")
	}
	allowLoopback := isLoopbackURL(issuer)
	if !validOIDCEndpointURL(issuer, allowLoopback) {
		return oidcMetadata{}, errors.New("invalid OIDC issuer URL")
	}
	return s.oidc.meta.get(
		ctx, &s.oidc.mu, s.now, issuer, oidcCacheTTL, false, 0,
		"OIDC discovery temporarily backed off", "oidc discovery",
		func(err error) error {
			attrs := append([]any{"issuer", sanitizedHost(issuer)}, logErrorAttrs(err)...)
			s.logger().Error("oidc discovery failed", attrs...)
			return &oidcLoggedError{err: err}
		},
		func(fctx context.Context) (oidcMetadata, time.Duration, error) {
			return s.fetchOIDCMetadata(fctx, issuer, allowLoopback)
		},
	)
}

func (s *Server) fetchOIDCMetadata(ctx context.Context, issuer string, allowLoopback bool) (oidcMetadata, time.Duration, error) {
	discoveryURL := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL, nil)
	if err != nil {
		return oidcMetadata{}, oidcFailureBackoff, err
	}
	resp, err := s.oidcHTTPClient(allowLoopback).Do(req)
	if err != nil {
		return oidcMetadata{}, oidcFailureBackoff, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return oidcMetadata{}, oidcRetryBackoff(resp, s.now(), oidcFailureBackoff), &upstreamHTTPError{op: "oidc discovery", host: sanitizedHost(discoveryURL), status: resp.StatusCode}
	}
	var meta oidcMetadata
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta); err != nil {
		return oidcMetadata{}, oidcFailureBackoff, &upstreamHTTPError{op: "oidc discovery decode", host: sanitizedHost(discoveryURL), status: resp.StatusCode, err: err}
	}
	if meta.Issuer == "" || meta.Issuer != issuer {
		return oidcMetadata{}, oidcFailureBackoff, errors.New("OIDC discovery issuer mismatch")
	}
	if !validOIDCEndpointURL(meta.AuthURL, allowLoopback) {
		return oidcMetadata{}, oidcFailureBackoff, errors.New("OIDC discovery returned invalid authorization_endpoint")
	}
	if !validOIDCEndpointURL(meta.TokenURL, allowLoopback) {
		return oidcMetadata{}, oidcFailureBackoff, errors.New("OIDC discovery returned invalid token_endpoint")
	}
	if !validOIDCEndpointURL(meta.JWKSURI, allowLoopback) {
		return oidcMetadata{}, oidcFailureBackoff, errors.New("OIDC discovery returned invalid jwks_uri")
	}
	return meta, 0, nil
}

func (s *Server) oidcJWKS(ctx context.Context, jwksURI string, allowLoopback, forceRefresh bool) ([]oidcJWK, error) {
	return s.oidc.jwks.get(
		ctx, &s.oidc.mu, s.now, jwksURI, oidcCacheTTL, forceRefresh, oidcJWKSRefreshCooldown,
		"OIDC JWKS lookup temporarily backed off", "oidc jwks", nil,
		func(fctx context.Context) ([]oidcJWK, time.Duration, error) {
			return s.fetchOIDCJWKS(fctx, jwksURI, allowLoopback)
		},
	)
}

func (s *Server) fetchOIDCJWKS(ctx context.Context, jwksURI string, allowLoopback bool) ([]oidcJWK, time.Duration, error) {
	if !validOIDCEndpointURL(jwksURI, allowLoopback) {
		return nil, oidcFailureBackoff, errors.New("invalid jwks_uri")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURI, nil)
	if err != nil {
		return nil, oidcFailureBackoff, err
	}
	resp, err := s.oidcHTTPClient(allowLoopback).Do(req)
	if err != nil {
		return nil, oidcFailureBackoff, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, oidcRetryBackoff(resp, s.now(), oidcFailureBackoff), &upstreamHTTPError{op: "oidc jwks", host: sanitizedHost(jwksURI), status: resp.StatusCode}
	}
	var doc struct {
		Keys []struct {
			Kty    string   `json:"kty"`
			Use    string   `json:"use"`
			KeyOps []string `json:"key_ops"`
			Alg    string   `json:"alg"`
			Kid    string   `json:"kid"`
			N      string   `json:"n"`
			E      string   `json:"e"`
			Crv    string   `json:"crv"`
			X      string   `json:"x"`
			Y      string   `json:"y"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return nil, oidcFailureBackoff, &upstreamHTTPError{op: "oidc jwks decode", host: sanitizedHost(jwksURI), status: resp.StatusCode, err: err}
	}
	var out []oidcJWK
	for _, k := range doc.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if len(k.KeyOps) > 0 && !slices.Contains(k.KeyOps, "verify") {
			continue
		}
		switch k.Kty {
		case "RSA":
			nb, errN := base64.RawURLEncoding.DecodeString(k.N)
			eb, errE := base64.RawURLEncoding.DecodeString(k.E)
			if errN != nil || errE != nil || len(nb) == 0 || len(eb) == 0 {
				continue
			}
			n := new(big.Int).SetBytes(nb)
			eBig := new(big.Int).SetBytes(eb)
			if n.BitLen() < 2048 || !eBig.IsInt64() {
				continue
			}
			e := eBig.Int64()
			if e < 3 || e > 1<<31-1 || e%2 == 0 {
				continue
			}
			out = append(out, oidcJWK{Kid: k.Kid, Alg: k.Alg, RSA: &rsa.PublicKey{N: n, E: int(e)}})
		case "EC":
			if k.Crv != "P-256" {
				continue
			}
			xb, errX := base64.RawURLEncoding.DecodeString(k.X)
			yb, errY := base64.RawURLEncoding.DecodeString(k.Y)
			if errX != nil || errY != nil || len(xb) == 0 || len(xb) > 32 || len(yb) == 0 || len(yb) > 32 {
				continue
			}
			uncompressed := make([]byte, 65)
			uncompressed[0] = 4
			copy(uncompressed[1+32-len(xb):33], xb)
			copy(uncompressed[33+32-len(yb):65], yb)
			if _, err := ecdh.P256().NewPublicKey(uncompressed); err != nil {
				continue
			}
			out = append(out, oidcJWK{
				Kid: k.Kid,
				Alg: k.Alg,
				EC:  &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(xb), Y: new(big.Int).SetBytes(yb)},
			})
		}
	}
	if len(out) == 0 {
		return nil, oidcFailureBackoff, errors.New("OIDC JWKS contained no usable signing keys")
	}
	return out, 0, nil
}

type oidcAudience []string

func (a *oidcAudience) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		if single != "" {
			*a = []string{single}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

func exactJSONFields(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("expected JSON object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kTok.(string)
		if !ok {
			return nil, errors.New("expected JSON key")
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate JSON key %q", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		out[key] = val
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, extra := dec.Token(); extra != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return out, nil
}

func unmarshalExactJSONField(fields map[string]json.RawMessage, key string, dst any) error {
	raw, ok := fields[key]
	if !ok {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func (s *Server) verifyIDToken(ctx context.Context, meta oidcMetadata, raw, expectedNonce string) (webUser, error) {
	if raw == "" || len(raw) > 32<<10 {
		return webUser{}, authReasonErr("bad_id_token", errors.New("missing or oversized id_token"))
	}
	parts := strings.SplitN(raw, ".", 4)
	if len(parts) != 3 {
		return webUser{}, authReasonErr("bad_id_token", errors.New("malformed id_token"))
	}
	headBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return webUser{}, authReasonErr("bad_id_token", err)
	}
	headFields, err := exactJSONFields(headBytes)
	if err != nil {
		return webUser{}, authReasonErr("bad_id_token", err)
	}
	var head struct {
		Alg  string
		Kid  string
		Typ  string
		Crit []string
	}
	for _, f := range []struct {
		key string
		dst any
	}{
		{"alg", &head.Alg},
		{"kid", &head.Kid},
		{"typ", &head.Typ},
		{"crit", &head.Crit},
	} {
		if err := unmarshalExactJSONField(headFields, f.key, f.dst); err != nil {
			return webUser{}, authReasonErr("bad_id_token", err)
		}
	}
	if len(head.Crit) > 0 {
		return webUser{}, authReasonErr("unsupported_crit", errors.New("unsupported critical header in id_token"))
	}
	if head.Typ != "" && !strings.EqualFold(head.Typ, "JWT") {
		return webUser{}, authReasonErr("bad_id_token_typ", errors.New("unexpected id_token typ"))
	}
	if head.Alg != "RS256" && head.Alg != "ES256" {
		return webUser{}, authReasonErr("unsupported_alg", fmt.Errorf("unsupported id_token alg %q", head.Alg))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return webUser{}, authReasonErr("bad_signature", err)
	}

	allowLoopback := isLoopbackURL(meta.Issuer)
	keys, err := s.oidcJWKS(ctx, meta.JWKSURI, allowLoopback, false)
	if err != nil {
		return webUser{}, authReasonErr("jwks_lookup_failed", err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	hasMatch, verified := verifyOIDCKeySignature(keys, head.Alg, head.Kid, sum[:], sig)
	if !verified {
		refreshed, rerr := s.oidcJWKS(ctx, meta.JWKSURI, allowLoopback, true)
		if rerr != nil {
			if !hasMatch {
				return webUser{}, authReasonErr("jwks_lookup_failed", rerr)
			}
		} else {
			hasMatch, verified = verifyOIDCKeySignature(refreshed, head.Alg, head.Kid, sum[:], sig)
		}
	}
	if !hasMatch {
		return webUser{}, authReasonErr("unknown_kid", errors.New("no matching OIDC signing key"))
	}
	if !verified {
		return webUser{}, authReasonErr("bad_signature", errors.New("invalid id_token signature"))
	}

	claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return webUser{}, authReasonErr("bad_claims", err)
	}
	claimFields, err := exactJSONFields(claimBytes)
	if err != nil {
		return webUser{}, authReasonErr("bad_claims", err)
	}
	var claims struct {
		Iss           string
		Sub           string
		Aud           oidcAudience
		Azp           string
		Exp           *int64
		Nbf           *int64
		Nonce         string
		Email         string
		EmailVerified bool
		HD            string
		Name          string
		Picture       string
	}
	for _, f := range []struct {
		key string
		dst any
	}{
		{"iss", &claims.Iss},
		{"sub", &claims.Sub},
		{"aud", &claims.Aud},
		{"azp", &claims.Azp},
		{"exp", &claims.Exp},
		{"nbf", &claims.Nbf},
		{"nonce", &claims.Nonce},
		{"email", &claims.Email},
		{"email_verified", &claims.EmailVerified},
		{"hd", &claims.HD},
		{"name", &claims.Name},
		{"picture", &claims.Picture},
	} {
		if err := unmarshalExactJSONField(claimFields, f.key, f.dst); err != nil {
			return webUser{}, authReasonErr("bad_claims", err)
		}
	}
	if claims.Iss != meta.Issuer {
		return webUser{}, authReasonErr("wrong_issuer", errors.New("id_token issuer mismatch"))
	}
	if claims.Sub == "" {
		return webUser{}, authReasonErr("missing_sub", errors.New("id_token missing sub"))
	}
	if len(claims.Aud) != 1 || claims.Aud[0] != s.Set.OIDCClientID {
		return webUser{}, authReasonErr("wrong_audience", errors.New("id_token audience mismatch"))
	}
	if claims.Azp != "" && claims.Azp != s.Set.OIDCClientID {
		return webUser{}, authReasonErr("wrong_azp", errors.New("id_token azp mismatch"))
	}
	now := s.nowUnix()
	skew := int64(oidcClockSkew.Seconds())
	if claims.Exp == nil || now > *claims.Exp+skew {
		return webUser{}, authReasonErr("expired_id_token", errors.New("id_token expired or missing exp"))
	}
	if claims.Nbf != nil && now+skew < *claims.Nbf {
		return webUser{}, authReasonErr("not_yet_valid", errors.New("id_token nbf is in the future"))
	}
	if expectedNonce == "" || claims.Nonce == "" || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(expectedNonce)) != 1 {
		return webUser{}, authReasonErr("wrong_nonce", errors.New("id_token nonce mismatch"))
	}
	if !claims.EmailVerified {
		return webUser{}, authReasonErr("unverified_email", errors.New("id_token email is not verified"))
	}
	if err := validateEmailAddress(claims.Email); err != nil {
		return webUser{}, authReasonErr("bad_email", err)
	}
	if !s.allowedEmailDomain(claims.Email) {
		return webUser{}, authReasonErr("domain_not_allowed", fmt.Errorf("%s is not in TAHOMA_ALLOWED_EMAIL_DOMAINS", claims.Email))
	}
	if isGoogleOIDCIssuer(meta.Issuer) {
		hd := strings.ToLower(strings.TrimSpace(claims.HD))
		if !s.allowedDomain(hd) {
			return webUser{}, authReasonErr("workspace_domain_not_allowed", errors.New("Google ID token missing an allowed Workspace hd claim"))
		}
	}
	return webUser{
		Email:   claims.Email,
		Name:    sanitizeDisplayName(claims.Name),
		Picture: sanitizePictureURL(claims.Picture),
		Issuer:  strings.TrimRight(strings.TrimSpace(claims.Iss), "/"),
		Subject: strings.TrimSpace(claims.Sub),
	}, nil
}

func isGoogleOIDCIssuer(issuer string) bool {
	trimmed := strings.TrimSpace(issuer)
	if strings.EqualFold(trimmed, "accounts.google.com") {
		return true
	}
	u, err := url.Parse(trimmed)
	return err == nil && strings.EqualFold(u.Hostname(), "accounts.google.com")
}

func verifyOIDCKeySignature(keys []oidcJWK, alg, kid string, digest, sig []byte) (hasMatch, verified bool) {
	matched := matchingOIDCKeys(keys, alg, kid)
	if len(matched) == 0 {
		return false, false
	}
	for _, k := range matched {
		if verifyJWSSignature(alg, k, digest, sig) {
			return true, true
		}
	}
	return true, false
}

func matchingOIDCKeys(keys []oidcJWK, alg, kid string) []oidcJWK {
	var out []oidcJWK
	for _, k := range keys {
		if !k.supportsAlg(alg) {
			continue
		}
		if kid != "" && k.Kid != kid {
			continue
		}
		out = append(out, k)
	}
	// If the token omits kid, accept only when there is a single unambiguous signing key.
	if kid == "" && len(out) > 1 {
		return nil
	}
	return out
}

func verifyJWSSignature(alg string, key oidcJWK, digest, sig []byte) bool {
	switch alg {
	case "RS256":
		return key.RSA != nil && rsa.VerifyPKCS1v15(key.RSA, crypto.SHA256, digest, sig) == nil
	case "ES256":
		if key.EC == nil || len(sig) != 64 {
			return false
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(key.EC, digest, r, s)
	default:
		return false
	}
}

func sanitizeDisplayName(name string) string {
	name = strings.TrimSpace(name)
	if len(name) > 200 {
		name = strings.ToValidUTF8(name[:200], "")
	}
	return name
}

func sanitizePictureURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 512 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname())) {
		return ""
	}
	return raw
}

func oidcTokenAuthStyle(methods []string) oauth2.AuthStyle {
	if len(methods) == 0 {
		return oauth2.AuthStyleInHeader
	}
	hasPost := false
	for _, m := range methods {
		switch m {
		case "client_secret_basic":
			return oauth2.AuthStyleInHeader
		case "client_secret_post":
			hasPost = true
		}
	}
	if hasPost {
		return oauth2.AuthStyleInParams
	}
	return oauth2.AuthStyleInHeader
}

func (s *Server) oidcOAuthConfig(meta oidcMetadata) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     s.Set.OIDCClientID,
		ClientSecret: s.Set.OIDCClientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:   meta.AuthURL,
			TokenURL:  meta.TokenURL,
			AuthStyle: oidcTokenAuthStyle(meta.TokenAuthMethods),
		},
		RedirectURL: s.Set.PublicURL + "/auth/callback",
		Scopes:      []string{"openid", "email", "profile"},
	}
}

// canonicalLoopbackLoginURL redirects local loopback alias requests (e.g. localhost vs
// 127.0.0.1 on the same port or across local dev proxy ports) onto TAHOMA_PUBLIC_URL
// before setting the OIDC state cookie so the callback lands on the same host that holds
// the state cookie.
func (s *Server) canonicalLoopbackLoginURL(r *http.Request, next string) (string, bool) {
	if s.Set.PublicURL == "" || !isLoopbackURL(s.Set.PublicURL) {
		return "", false
	}
	if r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-For") != "" ||
		r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("X-Forwarded-Proto") != "" {
		return "", false
	}
	pub, err := url.Parse(s.Set.PublicURL)
	if err != nil || pub.Hostname() == "" {
		return "", false
	}
	reqHost := requestHost(r.Host)
	if reqHost == "" || !isLoopbackHost(reqHost) {
		return "", false
	}
	if _, p, splitErr := net.SplitHostPort(r.Host); splitErr == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", false
		}
	} else if strings.Contains(r.Host, ":") && !strings.HasSuffix(r.Host, "]") {
		return "", false
	}
	pubHost := pub.Hostname()
	reqIP, pubIP := net.ParseIP(reqHost), net.ParseIP(pubHost)
	if strings.EqualFold(reqHost, pubHost) || (reqIP != nil && pubIP != nil && reqIP.Equal(pubIP)) {
		return "", false
	}
	target := url.URL{
		Scheme: pub.Scheme,
		Host:   pub.Host,
		Path:   "/auth/login",
	}
	if next != "" && next != "/" {
		q := url.Values{}
		q.Set("next", next)
		target.RawQuery = q.Encode()
	}
	return target.String(), true
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	if s.Set.AuthMode() != "oidc" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	mode, dest := r.Header.Get("Sec-Fetch-Mode"), r.Header.Get("Sec-Fetch-Dest")
	if (mode != "" && mode != "navigate") || (dest != "" && dest != "document") {
		http.Error(w, "sign-in requires a top-level navigation", http.StatusForbidden)
		return
	}
	next := sanitizeNextPath(r.URL.Query().Get("next"))
	if target, ok := s.canonicalLoopbackLoginURL(r, next); ok {
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	meta, err := s.oidcMetadata(r.Context())
	if err != nil {
		s.respondOIDCMetadataError(w, r, err)
		return
	}
	state, _ := RandomToken()
	nonce, _ := RandomToken()
	verifier := oauth2.GenerateVerifier()
	sealed, err := s.sealCookiePayload(s.stateCookieAAD(), oidcStatePayload{
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
		Next:     next,
		Exp:      s.now().Add(oidcStateTTL).Unix(),
	})
	if err != nil {
		s.logOIDCRequestError(r, http.StatusInternalServerError, err)
		s.writeOIDCErrorPage(w, r, http.StatusInternalServerError, "Sign-in unavailable", "Sign-in is temporarily unavailable. Please try again in a moment.", true)
		return
	}
	s.setOIDCStateCookie(w, sealed)
	cfg := s.oidcOAuthConfig(meta)
	authURL := cfg.AuthCodeURL(
		state,
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("nonce", nonce),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	if s.Set.AuthMode() != "oidc" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if len(r.URL.RawQuery) > 8<<10 {
		s.writeOIDCErrorPage(w, r, http.StatusBadRequest, "Invalid sign-in response", "The sign-in callback URL was invalid. Please try signing in again.", true)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeOIDCErrorPage(w, r, http.StatusBadRequest, "Invalid sign-in response", "The sign-in callback URL was invalid. Please try signing in again.", true)
		return
	}

	c, err := r.Cookie(s.oidcStateCookieName())
	if err != nil || c.Value == "" {
		s.countAuthRefusal(authReasonErr("missing_state", errors.New("missing OIDC state cookie")))
		s.writeOIDCErrorPage(w, r, http.StatusBadRequest, "Sign-in session expired", "Your sign-in session expired, was already used, or started on a different local address. Please try signing in again.", true)
		return
	}
	var st oidcStatePayload
	if err := s.openCookiePayload(s.stateCookieAAD(), c.Value, &st); err != nil || s.nowUnix() > st.Exp {
		s.countAuthRefusal(authReasonErr("invalid_state", errors.New("invalid or expired OIDC state cookie")))
		s.writeOIDCErrorPage(w, r, http.StatusBadRequest, "Sign-in session expired", "Your sign-in session expired or is invalid. Please try signing in again.", true)
		return
	}
	qState := q.Get("state")
	if qState == "" || st.State == "" || subtle.ConstantTimeCompare([]byte(qState), []byte(st.State)) != 1 {
		s.countAuthRefusal(authReasonErr("state_mismatch", errors.New("OIDC state mismatch")))
		s.writeOIDCErrorPage(w, r, http.StatusBadRequest, "Sign-in session expired", "Your sign-in session is invalid or no longer matches this browser window. Please try signing in again.", true)
		return
	}
	// Clear the state cookie only after confirming the callback matches the browser's
	// pending sign-in flow so unsolicited cross-site requests cannot abort an active login.
	s.clearOIDCStateCookie(w)

	errCode := q.Get("error")
	code := q.Get("code")
	if errCode == "" && code == "" {
		s.countAuthRefusal(authReasonErr("missing_code", errors.New("missing authorization code")))
		s.writeOIDCErrorPage(w, r, http.StatusBadRequest, "Sign-in incomplete", "The identity provider did not return an authorization code. Please try signing in again.", true)
		return
	}
	if s.isOIDCStateUsedInMemory(st.State) {
		s.countAuthRefusal(authReasonErr("replayed_state", errors.New("OIDC state already used")))
		s.writeOIDCErrorPage(w, r, http.StatusBadRequest, "Sign-in session already used", "This sign-in link has already been used. Please start sign-in again.", true)
		return
	}
	if !s.oidc.callbackLimiter.allow(s.installClientKey(r), 60, 300, s.now()) {
		s.countAuthRefusal(authReasonErr("rate_limited", errors.New("too many callback attempts")))
		w.Header().Set("Retry-After", "60")
		s.writeOIDCErrorPage(w, r, http.StatusTooManyRequests, "Too many sign-in attempts", "Too many sign-in attempts from this network. Wait a minute and try again.", false)
		return
	}
	releaseGate, gateOK := s.oidc.exchangeGate.acquire(16)
	if !gateOK {
		s.countAuthRefusal(authReasonErr("concurrency_limited", errors.New("too many concurrent token exchanges")))
		w.Header().Set("Retry-After", "5")
		s.writeOIDCErrorPage(w, r, http.StatusServiceUnavailable, "Sign-in busy", "Too many concurrent sign-in attempts. Wait a moment and try again.", true)
		return
	}
	defer releaseGate()

	consumed, err := s.consumeOIDCState(r.Context(), st.State, st.Exp)
	if err != nil {
		if r.Context().Err() == nil {
			s.logOIDCRequestError(r, http.StatusServiceUnavailable, err)
		}
		s.writeOIDCErrorPage(w, r, http.StatusServiceUnavailable, "Sign-in unavailable", "Could not complete sign-in. Please try again.", true)
		return
	}
	if !consumed {
		s.countAuthRefusal(authReasonErr("replayed_state", errors.New("OIDC state already used")))
		s.writeOIDCErrorPage(w, r, http.StatusBadRequest, "Sign-in session already used", "This sign-in link has already been used. Please start sign-in again.", true)
		return
	}
	if errCode != "" {
		s.countAuthRefusal(authReasonErr("idp_refused", errors.New("identity provider refused sign-in")))
		s.writeOIDCErrorPage(w, r, http.StatusUnauthorized, "Sign-in canceled", "Sign-in was canceled or declined by your identity provider.", true)
		return
	}

	meta, err := s.oidcMetadata(r.Context())
	if err != nil {
		s.respondOIDCMetadataError(w, r, err)
		return
	}

	exCtx, cancel := context.WithTimeout(r.Context(), oidcHTTPTimeout)
	defer cancel()
	exCtx = context.WithValue(exCtx, oauth2.HTTPClient, s.oidcHTTPClient(isLoopbackURL(meta.Issuer)))
	tok, err := s.oidcOAuthConfig(meta).Exchange(exCtx, code, oauth2.VerifierOption(st.Verifier))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			status := 0
			if re.Response != nil {
				status = re.Response.StatusCode
			}
			safeErr := &upstreamHTTPError{op: "oidc token", host: sanitizedHost(meta.TokenURL), status: status}
			if status == http.StatusBadRequest || status == http.StatusUnauthorized {
				s.countAuthRefusal(authReasonErr("token_exchange_refused", safeErr))
				s.writeOIDCErrorPage(w, r, http.StatusUnauthorized, "Sign-in failed", "Your identity provider could not complete sign-in. Please try again.", true)
				return
			}
			s.logOIDCRequestError(r, http.StatusBadGateway, safeErr)
			s.writeOIDCErrorPage(w, r, http.StatusBadGateway, "Sign-in unavailable", "Could not complete sign-in with your identity provider. Please try again.", true)
			return
		}
		s.logOIDCRequestError(r, http.StatusBadGateway, &upstreamHTTPError{op: "oidc token", host: sanitizedHost(meta.TokenURL)})
		s.writeOIDCErrorPage(w, r, http.StatusBadGateway, "Sign-in unavailable", "Could not reach your identity provider to complete sign-in. Please try again.", true)
		return
	}

	idToken, _ := tok.Extra("id_token").(string)
	user, err := s.verifyIDToken(r.Context(), meta, idToken, st.Nonce)
	if err != nil {
		s.countAuthRefusal(err)
		title, msg := oidcVerifyErrorText(err)
		s.writeOIDCErrorPage(w, r, http.StatusUnauthorized, title, msg, true)
		return
	}

	sid, _ := RandomToken()
	sealed, err := s.sealCookiePayload(s.sessionCookieAAD(), oidcSessionPayload{
		ID:      sid,
		Email:   user.Email,
		Name:    user.Name,
		Picture: user.Picture,
		Issuer:  user.Issuer,
		Subject: user.Subject,
		Exp:     s.now().Add(oidcSessionTTL).Unix(),
	})
	if err != nil {
		s.logOIDCRequestError(r, http.StatusInternalServerError, err)
		s.writeOIDCErrorPage(w, r, http.StatusInternalServerError, "Sign-in unavailable", "Could not save sign-in session. Please try again.", true)
		return
	}
	if err := s.revokePresentedOIDCSession(r); err != nil {
		s.logOIDCRequestError(r, http.StatusServiceUnavailable, err)
		s.writeOIDCErrorPage(w, r, http.StatusServiceUnavailable, "Sign-in unavailable", "Could not complete sign-in. Please try again.", true)
		return
	}
	if s.goalsServing() {
		if _, err := s.RecordUserSignIn(r.Context(), "oidc", user.Issuer, user.Subject, user.Email, true); err != nil {
			s.logOIDCRequestError(r, http.StatusInternalServerError, err)
			s.writeOIDCErrorPage(w, r, http.StatusInternalServerError, "Sign-in unavailable", "Could not complete sign-in. Please try again.", true)
			return
		}
	}
	s.setOIDCSessionCookie(w, sealed)
	http.Redirect(w, r, sanitizeNextPath(st.Next), http.StatusFound)
}

func (s *Server) oidcLogoutHandler(cop *http.CrossOriginProtection) http.Handler {
	protected := cop.Handler(http.HandlerFunc(s.handleAuthLogout))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setLinkHeaders(w)
		if s.Set.AuthMode() != "oidc" {
			http.NotFound(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func (s *Server) revokePresentedOIDCSession(r *http.Request) error {
	c, err := r.Cookie(s.oidcSessionCookieName())
	if err != nil || c.Value == "" {
		return nil
	}
	var p oidcSessionPayload
	if s.openCookiePayload(s.sessionCookieAAD(), c.Value, &p) != nil || p.ID == "" || p.Exp < s.nowUnix() {
		return nil
	}
	return s.revokeOIDCSession(r.Context(), p.ID, p.Exp)
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.revokePresentedOIDCSession(r); err != nil {
		s.hideError(w, r, http.StatusServiceUnavailable, "Could not complete sign-out. Please try again.", err)
		return
	}
	s.clearOIDCSessionCookie(w)
	s.clearOIDCStateCookie(w)
	http.Redirect(w, r, oidcLoggedOutPath, http.StatusSeeOther)
}

const oidcPageTemplate = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>%s</title>
<style>
  :root{--bg:#f5f4f0;--panel:#ffffff;--line:#d6d3cb;--text:#1b1d1b;--muted:#5c615b;--accent:#1f5e3b;--accentText:#fff}
  @media (prefers-color-scheme:dark){:root{--bg:#121413;--panel:#191c1a;--line:#2b302d;--text:#ebeae4;--muted:#989e97;--accent:#4a9b6d;--accentText:#0e120f}}
  *{box-sizing:border-box}
  body{margin:0;min-height:100vh;display:grid;place-items:center;padding:24px;background:var(--bg);color:var(--text);font:15px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif}
  main{width:100%%;max-width:420px;background:var(--panel);border:1px solid var(--line);border-radius:14px;padding:28px;text-align:center}
  h1{margin:0 0 8px;font-size:20px;font-weight:600}
  p{margin:0 0 22px;color:var(--muted)}
  a.btn{display:inline-flex;align-items:center;justify-content:center;padding:10px 18px;border-radius:9px;background:var(--accent);color:var(--accentText);font-weight:600;text-decoration:none}
</style>
</head>
<body>
  <main>
    <h1>%s</h1>
    <p>%s</p>
    %s
  </main>
</body>
</html>
`

func (s *Server) logOIDCRequestError(r *http.Request, code int, err error) {
	all := []any{"method", r.Method, "route", r.Pattern, "status", code}
	all = append(all, logErrorAttrs(err)...)
	s.logger().Error("request failed", all...)
}

func oidcVerifyErrorText(err error) (title, msg string) {
	switch authRefusalReason(err) {
	case "domain_not_allowed", "workspace_domain_not_allowed":
		return "Access not allowed", "Your account is not authorized to access this Tahoma instance. Sign in with an authorized account or contact your administrator."
	case "unverified_email":
		return "Email not verified", "Your identity provider account must have a verified email address to sign in."
	default:
		return "Sign-in failed", "We could not verify your sign-in. Please try again."
	}
}

func (s *Server) writeOIDCStatusPage(w http.ResponseWriter, r *http.Request, status int, docTitle, heading, msg, btnLabel string) {
	btnHTML := ""
	if btnLabel != "" {
		btnHTML = `<a class="btn" href="/auth/login">` + html.EscapeString(btnLabel) + `</a>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		fmt.Fprintf(w, oidcPageTemplate,
			html.EscapeString(docTitle),
			html.EscapeString(heading),
			html.EscapeString(msg),
			btnHTML,
		)
	}
}

func (s *Server) writeOIDCErrorPage(w http.ResponseWriter, r *http.Request, status int, title, msg string, showRetry bool) {
	btn := ""
	if showRetry {
		btn = "Sign in again"
	}
	s.writeOIDCStatusPage(w, r, status, title+" — Tahoma", title, msg, btn)
}

func (s *Server) handleAuthLoggedOut(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	if s.Set.AuthMode() != "oidc" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.writeOIDCStatusPage(w, r, http.StatusOK, "Signed out — Tahoma", "Signed out", "You have been signed out of Tahoma.", "Sign in")
}
