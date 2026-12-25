package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	scopeEmailTTL        = 5 * time.Minute
	scopeChannelTTL      = 2 * time.Minute
	scopeMembersTTL      = 1 * time.Minute
	scopeFailTTL         = 30 * time.Second
	maxScopeCooldown     = 10 * time.Minute
	scopeCacheMax        = 4096
	scopeSlackTimeout    = 5 * time.Second
	maxScopeAncestorHops = 10
	maxScopeMemberPages  = 50
)

type scopeCacheEntry[V any] struct {
	val   V
	err   error
	until time.Time
}

type scopeInflight[V any] struct {
	done chan struct{}
	val  V
	err  error
}

// ttlCache caches lookups with bounded size, TTL expiry, and inflight coalescing so
// concurrent requests do not stampede Slack. Non-canceled errors are negatively cached for
// scopeFailTTL (or the clamped Retry-After duration on Slack 429s) while failing closed.
type ttlCache[V any] struct {
	mu       sync.Mutex
	entries  map[string]scopeCacheEntry[V]
	inflight map[string]*scopeInflight[V]
}

func clampCooldown(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	if d > maxScopeCooldown {
		return maxScopeCooldown
	}
	return d
}

func negativeTTL(err error) time.Duration {
	if errors.Is(err, context.Canceled) {
		return 0
	}
	var rle *slackRateLimitError
	if errors.As(err, &rle) {
		return clampCooldown(rle.after)
	}
	return scopeFailTTL
}

// scopeCooldown tracks per-(coworker, method) Slack Retry-After cooldown windows so a
// rate-limited lookup fails closed locally without making further HTTP calls to Slack.
type scopeCooldown struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (c *scopeCooldown) blocked(now time.Time, coworker, method string) (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	u, ok := c.until[coworker+"\x00"+method]
	if !ok || !now.Before(u) {
		return 0, false
	}
	return u.Sub(now), true
}

func (c *scopeCooldown) set(now time.Time, coworker, method string, d time.Duration) {
	until := now.Add(clampCooldown(d))
	key := coworker + "\x00" + method
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.until[key]; ok && !until.After(prev) {
		return
	}
	if c.until == nil {
		c.until = map[string]time.Time{}
	}
	if _, exists := c.until[key]; !exists && len(c.until) >= scopeCacheMax {
		for k, u := range c.until {
			if !now.Before(u) {
				delete(c.until, k)
			}
		}
		for len(c.until) >= scopeCacheMax {
			for k := range c.until {
				delete(c.until, k)
				break
			}
		}
	}
	c.until[key] = until
}

func (c *scopeCooldown) clear() {
	c.mu.Lock()
	c.until = nil
	c.mu.Unlock()
}

func (c *ttlCache[V]) get(
	ctx context.Context,
	stopCtx context.Context,
	nowFn func() time.Time,
	key string,
	ttl time.Duration,
	fetch func(context.Context) (V, error),
) (V, error) {
	var zero V
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	now := nowFn()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now.Before(e.until) {
		val, cachedErr := e.val, e.err
		c.mu.Unlock()
		return val, cachedErr
	}
	if call := c.inflight[key]; call != nil {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.val, call.err
		case <-ctx.Done():
			return zero, ctx.Err()
		}
	}
	if c.inflight == nil {
		c.inflight = map[string]*scopeInflight[V]{}
	}
	call := &scopeInflight[V]{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	go func() {
		var val V
		var err error
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("scope cache panic: %v", p)
			}
			c.mu.Lock()
			delete(c.inflight, key)
			storeTTL := ttl
			if err != nil {
				storeTTL = negativeTTL(err)
			}
			if storeTTL > 0 {
				if c.entries == nil {
					c.entries = map[string]scopeCacheEntry[V]{}
				}
				c.storeLocked(nowFn(), key, val, err, storeTTL)
			}
			call.val, call.err = val, err
			c.mu.Unlock()
			close(call.done)
		}()
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), scopeSlackTimeout)
		if stopCtx != nil {
			stopAfter := context.AfterFunc(stopCtx, cancel)
			defer stopAfter()
		}
		defer cancel()
		val, err = fetch(fctx)
	}()

	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (c *ttlCache[V]) storeLocked(now time.Time, key string, val V, err error, ttl time.Duration) {
	if _, exists := c.entries[key]; !exists && len(c.entries) >= scopeCacheMax {
		for k, e := range c.entries {
			if !now.Before(e.until) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= scopeCacheMax {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[key] = scopeCacheEntry[V]{val: val, err: err, until: now.Add(ttl)}
}

func (c *ttlCache[V]) clear() {
	c.mu.Lock()
	c.entries = nil
	c.mu.Unlock()
}

func isSlackTokenScopeError(err error) bool {
	var answer *slackAnswer
	if !errors.As(err, &answer) {
		return false
	}
	switch answer.code {
	case "missing_scope", "not_allowed_token_type", "invalid_auth", "token_revoked", "account_inactive":
		return true
	}
	return false
}

func (s *Server) scopeTokenCandidates(preferred string) []string {
	var candidates []string
	add := func(id string) {
		if id != "" && !slices.Contains(candidates, id) {
			candidates = append(candidates, id)
		}
	}
	add(preferred)
	add("tahoma")
	if s.S != nil {
		if cws, err := s.S.Coworkers(); err == nil {
			for _, cw := range cws {
				if cw.SlackAppID == "" {
					continue
				}
				if raw := strings.TrimSpace(s.S.KV("slack.scopes." + cw.SlackAppID)); raw != "" && !slices.Contains(strings.Split(raw, ","), "users:read.email") {
					continue
				}
				add(cw.ID)
			}
		}
	}
	return candidates
}

func (s *Server) runWithScopeCooldown(coworker, method string, fn func() error) error {
	if rem, blocked := s.scopeCooldowns.blocked(s.now(), coworker, method); blocked {
		return &slackRateLimitError{after: rem, err: fmt.Errorf("slack %s cooling down", method)}
	}
	err := fn()
	var rle *slackRateLimitError
	if errors.As(err, &rle) {
		s.scopeCooldowns.set(s.now(), coworker, method, rle.after)
	}
	return err
}

func (s *Server) scopeSlackCall(ctx context.Context, coworker, method, token string, params url.Values) (map[string]any, error) {
	var out map[string]any
	err := s.runWithScopeCooldown(coworker, method, func() error {
		var callErr error
		out, callErr = s.slackCallContext(ctx, method, token, params)
		return callErr
	})
	return out, err
}

func (s *Server) lookupSlackUserByEmail(ctx context.Context, preferredCoworker, email string) (string, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return "", errors.New("viewer has no email")
	}
	key := strings.ToLower(email)
	return s.scopeEmails.get(ctx, s.stopping, s.now, key, scopeEmailTTL, func(fctx context.Context) (string, error) {
		var lastErr error
		var ownTeam string
		if s.S != nil {
			ownTeam = s.S.KV("slack.team")
		}
		for _, cw := range s.scopeTokenCandidates(preferredCoworker) {
			tok, err := s.botToken(cw)
			if err != nil {
				continue
			}
			out, err := s.scopeSlackCall(fctx, cw, "users.lookupByEmail", tok, url.Values{"email": {email}})
			if err != nil {
				var rle *slackRateLimitError
				if errors.As(err, &rle) {
					return "", err
				}
				if isSlackTokenScopeError(err) {
					lastErr = err
					continue
				}
				return "", err
			}
			raw, ok := out["user"].(map[string]any)
			if !ok {
				return "", errors.New("slack users.lookupByEmail: missing user")
			}
			b, _ := json.Marshal(raw)
			var u slackUser
			if err := json.Unmarshal(b, &u); err != nil {
				return "", err
			}
			if u.ID == "" {
				return "", errors.New("slack users.lookupByEmail: missing user id")
			}
			if err := u.checkWorkspaceMember(ownTeam, false); err != nil {
				return "", err
			}
			return u.ID, nil
		}
		return "", cmp.Or(lastErr, errors.New("no coworker has a Slack bot token for users.lookupByEmail"))
	})
}

func (s *Server) cachedChannelInfo(ctx context.Context, coworker, channel string) (slackChannelInfo, error) {
	key := coworker + "\x00" + channel
	return s.scopeChannels.get(ctx, s.stopping, s.now, key, scopeChannelTTL, func(fctx context.Context) (slackChannelInfo, error) {
		var ch slackChannelInfo
		err := s.runWithScopeCooldown(coworker, "conversations.info", func() error {
			tok, err := s.botToken(coworker)
			if err != nil {
				return err
			}
			fetched, _, err := s.fetchChannelInfo(fctx, tok, channel)
			ch = fetched
			return err
		})
		return ch, err
	})
}

func (s *Server) cachedChannelMembers(ctx context.Context, coworker, channel string) (map[string]bool, error) {
	key := coworker + "\x00" + channel
	return s.scopeMembers.get(ctx, s.stopping, s.now, key, scopeMembersTTL, func(fctx context.Context) (map[string]bool, error) {
		tok, err := s.botToken(coworker)
		if err != nil {
			return nil, err
		}
		members := map[string]bool{}
		cursor := ""
		for range maxScopeMemberPages {
			p := url.Values{"channel": {channel}, "limit": {"1000"}}
			if cursor != "" {
				p.Set("cursor", cursor)
			}
			out, err := s.scopeSlackCall(fctx, coworker, "conversations.members", tok, p)
			if err != nil {
				return nil, err
			}
			raw, ok := out["members"].([]any)
			if !ok {
				return nil, errors.New("slack conversations.members: missing members")
			}
			for _, m := range raw {
				if id, ok := m.(string); ok && id != "" {
					members[id] = true
				}
			}
			meta, _ := out["response_metadata"].(map[string]any)
			cursor, _ = meta["next_cursor"].(string)
			cursor = strings.TrimSpace(cursor)
			if cursor == "" {
				return members, nil
			}
		}
		return nil, errors.New("slack conversations.members: exceeded page limit")
	})
}

func (s *Server) conversationForScope(ctx context.Context, id int64) (Conversation, error) {
	return scanConv(s.S.DB.QueryRowContext(ctx, `SELECT `+convCols+` FROM conversations WHERE id = ?`, id))
}

func (s *Server) parentConversationForScope(ctx context.Context, convID int64) (parent Conversation, hasLink bool, err error) {
	// Goal conversations (current lead, historical handed-over leads, and every swarm
	// member) inherit scope strictly from goals.source_conversation. A goal with
	// source_conversation = 0 has no private source and is visible to all signed-in users.
	var goalSourceConv int64
	err = s.S.DB.QueryRowContext(ctx, `SELECT source_conversation FROM (
		SELECT g.source_conversation FROM goals g WHERE g.lead_conversation = ?
		UNION ALL
		SELECT g.source_conversation FROM goal_members gm JOIN goals g ON g.id = gm.goal_id WHERE gm.conversation = ?
		UNION ALL
		SELECT g.source_conversation FROM goal_handovers gh JOIN goals g ON g.id = gh.goal_id WHERE gh.from_conversation = ? OR gh.to_conversation = ?
	) matched
	LIMIT 1`, convID, convID, convID, convID).Scan(&goalSourceConv)
	if err == nil {
		if goalSourceConv == 0 {
			return Conversation{}, false, nil
		}
		pConv, err := s.conversationForScope(ctx, goalSourceConv)
		if errors.Is(err, ErrNotFound) {
			return Conversation{}, true, nil
		}
		return pConv, true, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, false, err
	}
	var parentConvID int64
	var delExists bool
	err = s.S.DB.QueryRowContext(ctx, `SELECT coalesce((
			SELECT p.conversation
			FROM delegations d
			JOIN runs p ON p.id = d.parent_run
			WHERE d.conversation = ?
			ORDER BY d.id DESC LIMIT 1
		), 0), EXISTS (SELECT 1 FROM delegations WHERE conversation = ?)`, convID, convID).Scan(&parentConvID, &delExists)
	if err != nil {
		return Conversation{}, false, err
	}
	if parentConvID != 0 {
		pConv, err := s.conversationForScope(ctx, parentConvID)
		if errors.Is(err, ErrNotFound) {
			return Conversation{}, true, nil
		}
		return pConv, true, err
	}
	var parentRunConv, rootRunConv int64
	err = s.S.DB.QueryRowContext(ctx, `SELECT coalesce(p.conversation, 0), coalesce(rt.conversation, 0)
		FROM runs r
		LEFT JOIN runs p ON p.id = r.parent_run
		LEFT JOIN runs rt ON rt.id = r.root_run
		WHERE r.conversation = ?
			AND (r.parent_run != 0 OR (r.root_run != 0 AND coalesce(rt.conversation, 0) != ?))
		ORDER BY r.id ASC LIMIT 1`, convID, convID).Scan(&parentRunConv, &rootRunConv)
	if errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, delExists, nil
	}
	if err != nil {
		return Conversation{}, false, err
	}
	if parentRunConv != 0 {
		pConv, err := s.conversationForScope(ctx, parentRunConv)
		if errors.Is(err, ErrNotFound) {
			return Conversation{}, true, nil
		}
		return pConv, true, err
	}
	if rootRunConv != 0 && rootRunConv != convID {
		pConv, err := s.conversationForScope(ctx, rootRunConv)
		if errors.Is(err, ErrNotFound) {
			return Conversation{}, true, nil
		}
		return pConv, true, err
	}
	return Conversation{}, true, nil
}

// viewerScope evaluates dashboard conversation visibility for one request/viewer,
// memoizing per-request Slack and ancestor verdicts while respecting fail-closed rules.
type viewerScope struct {
	s             *Server
	email         string
	exemptKnown   bool
	exemptVal     bool
	slackLookedUp bool
	slackID       string
	slackErr      error
	channels      map[string]bool
	convs         map[int64]bool
}

func (s *Server) newViewerScope(r *http.Request) *viewerScope {
	u, _ := signedIn(r)
	return s.newViewerScopeForEmail(u.Email)
}

func (s *Server) newViewerScopeForEmail(email string) *viewerScope {
	return &viewerScope{s: s, email: strings.TrimSpace(email)}
}

// newViewerScopeForActor constructs a viewerScope for any GoalActor. When the actor is
// already a verified Slack user ID (e.g. a Slack button press or thread reply), we skip
// users.lookupByEmail so Slack-side actions still pass scoping even without users:read.email.
func (s *Server) newViewerScopeForActor(actor GoalActor) *viewerScope {
	norm := normalizeActor(actor.Actor)
	if slackPersonID.MatchString(norm) {
		return &viewerScope{s: s, email: strings.TrimSpace(actor.Email), slackID: norm, slackLookedUp: true}
	}
	return s.newViewerScopeForEmail(actor.Email)
}

func (v *viewerScope) enabled() bool {
	return v != nil && v.s != nil && v.s.Set.ScopeConversations
}

func (v *viewerScope) isExempt(ctx context.Context) bool {
	if !v.enabled() {
		return true
	}
	if v.exemptKnown {
		return v.exemptVal
	}
	if slices.Contains(v.s.Set.Managers, "*") {
		v.exemptKnown, v.exemptVal = true, true
		return true
	}
	if len(v.s.Set.Managers) == 0 {
		v.exemptKnown, v.exemptVal = true, false
		return false
	}
	id, err := v.resolveSlackID(ctx, "")
	v.exemptVal = err == nil && id != "" && v.s.isManager(id)
	v.exemptKnown = true
	return v.exemptVal
}

func (v *viewerScope) resolveSlackID(ctx context.Context, preferredCoworker string) (string, error) {
	if v.slackLookedUp {
		return v.slackID, v.slackErr
	}
	id, err := v.s.lookupSlackUserByEmail(ctx, preferredCoworker, v.email)
	v.slackID, v.slackErr, v.slackLookedUp = id, err, true
	if err != nil && v.s.Log != nil {
		v.s.Log.Warn("conversation scoping: Slack user lookup failed; failing closed", "coworker", preferredCoworker, "err", err)
	}
	return id, err
}

func (v *viewerScope) canViewChannel(ctx context.Context, coworker, channel string) bool {
	if !v.enabled() || channel == "" || v.isExempt(ctx) {
		return true
	}
	return v.memberCanViewChannel(ctx, coworker, channel)
}

// memberCanViewChannel checks channel access without dashboard exemptions.
// Outbound reminders require this check even on an unscoped dashboard.
func (v *viewerScope) memberCanViewChannel(ctx context.Context, coworker, channel string) bool {
	key := coworker + "\x00" + channel
	if res, ok := v.channels[key]; ok {
		return res
	}
	visible := v.checkChannel(ctx, coworker, channel)
	if v.channels == nil {
		v.channels = map[string]bool{}
	}
	v.channels[key] = visible
	return visible
}

func (v *viewerScope) checkChannel(ctx context.Context, coworker, channel string) bool {
	slackID, err := v.resolveSlackID(ctx, coworker)
	if err != nil || slackID == "" {
		return false
	}
	ch, err := v.s.cachedChannelInfo(ctx, coworker, channel)
	if err != nil {
		if v.s.Log != nil {
			v.s.Log.Warn("conversation scoping: conversations.info failed; failing closed", "coworker", coworker, "channel", channel, "err", err)
		}
		return false
	}
	switch {
	case ch.IsIM:
		return ch.User != "" && ch.User == slackID
	case ch.IsPrivate || ch.IsMPIM || ch.IsGroup:
		members, err := v.s.cachedChannelMembers(ctx, coworker, channel)
		if err != nil {
			if v.s.Log != nil {
				v.s.Log.Warn("conversation scoping: conversations.members failed; failing closed", "coworker", coworker, "channel", channel, "err", err)
			}
			return false
		}
		return members[slackID]
	case ch.IsChannel:
		return true
	default:
		return false
	}
}

func (v *viewerScope) rememberConv(id int64, visible bool) {
	if id == 0 {
		return
	}
	if v.convs == nil {
		v.convs = map[int64]bool{}
	}
	v.convs[id] = visible
}

func (v *viewerScope) canViewConversation(ctx context.Context, conv Conversation) bool {
	if !v.enabled() {
		return true
	}
	if conv.ID != 0 {
		if res, ok := v.convs[conv.ID]; ok {
			return res
		}
	}
	if v.isExempt(ctx) {
		v.rememberConv(conv.ID, true)
		return true
	}
	visible := v.checkConversation(ctx, conv)
	v.rememberConv(conv.ID, visible)
	return visible
}

func (v *viewerScope) canViewConversationID(ctx context.Context, id int64) bool {
	if !v.enabled() {
		return true
	}
	if id <= 0 {
		return false
	}
	if res, ok := v.convs[id]; ok {
		return res
	}
	if v.isExempt(ctx) {
		v.rememberConv(id, true)
		return true
	}
	conv, err := v.s.conversationForScope(ctx, id)
	if err != nil {
		v.rememberConv(id, false)
		return false
	}
	return v.canViewConversation(ctx, conv)
}

func (v *viewerScope) checkConversation(ctx context.Context, conv Conversation) bool {
	cur := conv
	visited := map[int64]bool{}
	for hops := 0; ; hops++ {
		if cur.Channel != "" {
			return v.memberCanViewChannel(ctx, cur.Coworker, cur.Channel)
		}
		if cur.ID == 0 {
			return cur.Kind != ConvAsk
		}
		if visited[cur.ID] {
			return false
		}
		visited[cur.ID] = true
		parent, hasLink, err := v.s.parentConversationForScope(ctx, cur.ID)
		if err != nil {
			return false
		}
		if !hasLink {
			return cur.Kind != ConvAsk
		}
		if parent.ID == 0 || hops >= maxScopeAncestorHops {
			return false
		}
		if res, ok := v.convs[parent.ID]; ok {
			return res
		}
		cur = parent
	}
}

func extractAuditRunID(detail string) int64 {
	parsePrefix := func(s string) int64 {
		i := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == 0 {
			return 0
		}
		id, err := strconv.ParseInt(s[:i], 10, 64)
		if err != nil || id <= 0 {
			return 0
		}
		return id
	}
	if _, after, ok := strings.Cut(detail, "(run "); ok {
		if id := parsePrefix(after); id > 0 {
			return id
		}
	}
	if after, ok := strings.CutPrefix(detail, "run "); ok {
		if id := parsePrefix(after); id > 0 {
			return id
		}
	}
	return 0
}

func (s *Server) auditEntryVisible(ctx context.Context, scope *viewerScope, coworker, action, detail string) bool {
	if scope == nil || !s.Set.ScopeConversations || scope.isExempt(ctx) {
		return true
	}
	if action == "schedule" || strings.HasSuffix(action, " schedule") {
		if _, after, ok := strings.Cut(detail, " channel="); ok {
			if ch, _, colonOK := strings.Cut(after, ": "); colonOK {
				ch = strings.TrimSpace(ch)
				if ch == "-" {
					return true
				}
				if ch == "" || coworker == "" {
					return false
				}
				return scope.canViewChannel(ctx, coworker, ch)
			}
		}
		return false
	}
	if runID := extractAuditRunID(detail); runID > 0 {
		rn, err := s.S.Run(runID)
		if err != nil {
			if action == "dm" || action == "post" {
				return false
			}
			return true
		}
		return scope.canViewConversationID(ctx, rn.Conversation)
	}
	return action != "dm" && action != "post"
}
