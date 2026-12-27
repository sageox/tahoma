package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	goalListResourceURI     = "tahoma://goals"
	goalResourceURIPrefix   = "tahoma://goals/"
	goalResourceURITemplate = "tahoma://goals/{id}"

	// Bounded memory and connection caps for live goal event streams and MCP sessions.
	goalEventRingPerGoal       = 64
	goalEventMaxTrackedGoals   = 1024
	goalEventGlobalRingSize    = 512
	goalEventMaxSummaryBytes   = 512
	maxGoalStreamsPerToken     = 4
	maxGoalMCPSubsPerSession   = 50
	maxGoalMCPSessionsPerToken = 16
	maxGoalMCPQueueSize        = 512
	maxGoalEventsWaitSeconds   = 25
	defaultGoalSSEKeepalive    = 20 * time.Second
	goalEventsAuthCheckEvery   = 2 * time.Second
	goalNotifyReadyTimeout     = 5 * time.Second
)

// Goal event type names emitted post-commit on material goal transitions.
const (
	GoalEventStarted          = "goal_started"
	GoalEventPlanProposed     = "plan_proposed"
	GoalEventPlanApproved     = "plan_approved"
	GoalEventPlanRevised      = "plan_revised"
	GoalEventQuestionAsked    = "question_asked"
	GoalEventQuestionAnswered = "question_answered"
	GoalEventChecksStarted    = "checks_started"
	GoalEventChecksFailed     = "checks_failed"
	GoalEventReadyForReview   = "ready_for_review"
	GoalEventAccepted         = "goal_accepted"
	GoalEventSentBack         = "sent_back"
	GoalEventStopped          = "goal_stopped"
	GoalEventOwnerMessage     = "owner_message"
	GoalEventTeammateMessage  = "teammate_message"
	GoalEventLeadHandover     = "lead_handover"
	GoalEventResync           = "resync"
)

// GoalEvent is a single post-commit structured transition event delivered over
// GET /api/goals/events, the goal_events MCP tool, and MCP resource update pushes.
type GoalEvent struct {
	Seq        int64     `json:"seq"`
	Epoch      string    `json:"epoch,omitempty"`
	GoalID     int64     `json:"goal_id"`
	Type       string    `json:"type"`
	State      GoalState `json:"state"`
	Summary    string    `json:"summary,omitempty"`
	URL        string    `json:"url,omitempty"`
	NeedsOwner bool      `json:"needs_owner,omitempty"`
	At         int64     `json:"at"`
}

// goalEventNotifyPayload is the compact, secret-free JSON payload sent over Postgres
// LISTEN/NOTIFY on channel "tahoma_goal_events". Never includes summaries, requests,
// messages, owner emails, or credentials.
type goalEventNotifyPayload struct {
	GoalID int64     `json:"goal_id"`
	Type   string    `json:"type"`
	State  GoalState `json:"state"`
	Seq    int64     `json:"seq"`
	Boot   string    `json:"boot,omitempty"`
}

const (
	goalMCPControlCloseSession  = "close_session"
	goalMCPControlRevokeToken   = "revoke_token"
	goalMCPControlReplaceStream = "replace_stream"
	goalMCPControlSubResync     = "sub_resync"
)

// goalMCPControlPayload is the compact, secret-free JSON control signal sent over
// Postgres LISTEN/NOTIFY on channel "tahoma_goal_mcp" to coordinate session closes,
// token revocations, stream handovers, and lazy-attach resyncs across replicas.
type goalMCPControlPayload struct {
	Op        string `json:"op"`
	SessionID string `json:"session_id,omitempty"`
	TokenID   int64  `json:"token_id,omitempty"`
	StreamGen int64  `json:"stream_gen,omitempty"`
	Boot      string `json:"boot,omitempty"`
}

type goalMCPAuthKey struct{}

type goalMCPAuth struct {
	actor     GoalActor
	tokenID   int64
	tokenHash string
}

func goalMCPAuthFromCtx(ctx context.Context) (goalMCPAuth, bool) {
	a, ok := ctx.Value(goalMCPAuthKey{}).(goalMCPAuth)
	return a, ok && a.tokenHash != "" && a.actor.Actor != ""
}

func goalResourceURI(goalID int64) string {
	return goalResourceURIPrefix + strconv.FormatInt(goalID, 10)
}

func parseGoalResourceURI(uri string) (int64, bool) {
	raw, ok := strings.CutPrefix(uri, goalResourceURIPrefix)
	if !ok || raw == "" || strings.HasPrefix(raw, "0") || strings.ContainsAny(raw, "/?# \t\r\n") {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func formatGoalEventID(epoch string, seq int64) string {
	if epoch == "" {
		return strconv.FormatInt(seq, 10)
	}
	return epoch + ":" + strconv.FormatInt(seq, 10)
}

// parseGoalEventCursor parses an SSE Last-Event-ID value in either "<epoch>:<seq>" or
// legacy "<seq>" form.
func parseGoalEventCursor(raw string) (epoch string, seq int64, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, false
	}
	if left, right, hasColon := strings.Cut(raw, ":"); hasColon {
		left = strings.TrimSpace(left)
		v, err := strconv.ParseInt(strings.TrimSpace(right), 10, 64)
		if err != nil || v < 0 || left == "" {
			return "", 0, false
		}
		return left, v, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return "", 0, false
	}
	return "", v, true
}

type goalRing struct {
	events     []GoalEvent
	lastSeq    int64
	evicted    bool
	evictedSeq int64
}

type goalSSESub struct {
	goalID       int64 // 0 means all visible goals
	ch           chan GoalEvent
	resyncCh     chan struct{}
	resyncReason string
	resyncSeq    int64
}

type goalMCPStreamEvent struct {
	ev      GoalEvent
	hasGoal bool
	hasList bool
}

type goalMCPStream struct {
	sessionID      string
	streamGen      int64
	tokenID        int64
	ch             chan goalMCPStreamEvent
	resyncCh       chan struct{}
	resyncReason   string
	resyncSeq      int64
	attachResyncCh chan struct{}
	closeCh        chan struct{}
	closeOnce      sync.Once
	releasedCh     <-chan struct{}
}

func (st *goalMCPStream) closeStream() {
	st.closeOnce.Do(func() {
		close(st.closeCh)
	})
}

func (st *goalMCPStream) signalAttachResync() {
	select {
	case st.attachResyncCh <- struct{}{}:
	default:
	}
}

type goalMCPSessionState struct {
	session           *mcp.ServerSession
	auth              goalMCPAuth
	createdAt         int64
	subs              map[string]int64 // URI -> goalID (0 for tahoma://goals)
	attachResyncedURI map[string]bool
	needsAttachResync bool
	watched           bool
}

type mcpDispatchItem struct {
	ev            GoalEvent
	resync        bool
	resyncURI     string
	targetSession *mcp.ServerSession
	reason        string
}

type goalSSESubscription struct {
	ch               <-chan GoalEvent
	resyncCh         <-chan struct{}
	consumeResync    func() (reason, epoch string, seq int64, ok bool)
	replay           []GoalEvent
	epoch            string
	currentSeq       int64
	reset            bool
	resetReason      string
	listenerAttached bool
	ringEmpty        bool
	unsub            func()
}

// goalEventHub coordinates post-commit goal transition events across in-process SSE
// streams, goal_events long-pollers, stateful MCP resource subscriptions, and sibling
// Tahoma processes via Postgres LISTEN/NOTIFY.
type goalEventHub struct {
	s      *Server
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu               sync.Mutex
	closed           bool
	listening        bool
	seq              int64
	resyncSeq        int64
	resyncReason     string
	perGoal          map[int64]*goalRing
	evictedGoalSeq   int64
	globalRing       []GoalEvent
	globalEvicted    bool
	sseSubs          map[*goalSSESub]struct{}
	mcpStreams       map[string]*goalMCPStream // sessionID -> active local GET /mcp/goals SSE stream
	tokenStreams     map[int64]int
	actorStreams     map[string]int
	tokenCancels     map[int64]map[*context.CancelFunc]struct{}
	mcpSessions      map[*mcp.ServerSession]*goalMCPSessionState
	mcpOrder         int64
	mcpQueue         []mcpDispatchItem
	mcpWake          chan struct{}
	resyncTargetSess *mcp.ServerSession
}

func newGoalEventHub(s *Server) *goalEventHub {
	parent := context.Background()
	if s != nil && s.stopping != nil {
		parent = s.stopping
	}
	ctx, cancel := context.WithCancel(parent)
	h := &goalEventHub{
		s:            s,
		ctx:          ctx,
		cancel:       cancel,
		perGoal:      make(map[int64]*goalRing),
		sseSubs:      make(map[*goalSSESub]struct{}),
		mcpStreams:   make(map[string]*goalMCPStream),
		tokenStreams: make(map[int64]int),
		actorStreams: make(map[string]int),
		tokenCancels: make(map[int64]map[*context.CancelFunc]struct{}),
		mcpSessions:  make(map[*mcp.ServerSession]*goalMCPSessionState),
		mcpWake:      make(chan struct{}, 1),
	}
	h.wg.Add(1)
	go h.mcpDispatchLoop()
	return h
}

func (h *goalEventHub) epoch() string {
	if h != nil && h.s != nil && h.s.Boot != "" {
		return h.s.Boot
	}
	return "local"
}

// startListening attaches the Postgres LISTEN consumers on tahoma_goal_events and
// tahoma_goal_mcp without blocking. Returns true when this call transitioned the hub
// from not-listening to listening.
func (h *goalEventHub) startListening() bool {
	if h == nil || h.s == nil || h.s.notifier == nil || h.s.notifier.url == "" {
		return false
	}
	h.mu.Lock()
	if h.closed || h.listening {
		h.mu.Unlock()
		return false
	}
	h.listening = true
	h.wg.Add(2)
	h.mu.Unlock()
	ch, unsub := h.s.notifier.SubscribePayload(goalEventsNotifyChannel)
	ctrlCh, ctrlUnsub := h.s.notifier.SubscribePayload(goalMCPControlNotifyChannel)
	go h.listenNotify(ch, unsub)
	go h.listenMCPControl(ctrlCh, ctrlUnsub)
	return true
}

// ensureListening attaches Postgres LISTEN on tahoma_goal_events and tahoma_goal_mcp if
// not already active and blocks until LISTEN for both channels has executed on the active
// Postgres connection. Returns justStarted=true when this call lazily started the
// listeners, and notReady=true if WaitChannelReady timed out or failed before LISTEN was
// confirmed.
func (h *goalEventHub) ensureListening(ctx context.Context) (justStarted, notReady bool) {
	if h == nil || h.s == nil || h.s.notifier == nil || h.s.notifier.url == "" {
		return false, false
	}
	justStarted = h.startListening()
	if ctx == nil {
		ctx = h.ctx
	}
	waitCtx, cancel := context.WithTimeout(ctx, goalNotifyReadyTimeout)
	defer cancel()
	if err := h.s.notifier.WaitChannelReady(waitCtx, goalEventsNotifyChannel); err != nil {
		notReady = true
	}
	if err := h.s.notifier.WaitChannelReady(waitCtx, goalMCPControlNotifyChannel); err != nil {
		notReady = true
	}
	return justStarted, notReady
}

// startGoalEventsListener eagerly attaches the cross-process Postgres LISTEN consumer
// at startup when goals are enabled or draining. It is a strict no-op when
// TAHOMA_GOALS_ENABLED=false so flag-off servers keep zero footprint.
func (s *Server) startGoalEventsListener() {
	if s == nil || !s.goalsServing() {
		return
	}
	s.goalEvents().startListening()
}

func (s *Server) goalHubIfInit() *goalEventHub {
	if s == nil {
		return nil
	}
	return s.goalHub.Load()
}

func (s *Server) goalEvents() *goalEventHub {
	s.goalHubOnce.Do(func() {
		s.goalHub.Store(newGoalEventHub(s))
	})
	return s.goalHub.Load()
}

func (s *Server) closeGoalEvents() {
	if hub := s.goalHubIfInit(); hub != nil {
		hub.close()
	}
	if srv := s.goalMCPSrvVal.Load(); srv != nil {
		for ss := range srv.Sessions() {
			_ = ss.Close()
		}
	}
}

func (h *goalEventHub) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	var cancels []context.CancelFunc
	for _, m := range h.tokenCancels {
		for cp := range m {
			cancels = append(cancels, *cp)
		}
	}
	clear(h.tokenCancels)
	var sessions []*mcp.ServerSession
	for ss := range h.mcpSessions {
		sessions = append(sessions, ss)
	}
	clear(h.mcpSessions)
	var mcpStreams []*goalMCPStream
	for _, st := range h.mcpStreams {
		mcpStreams = append(mcpStreams, st)
	}
	clear(h.mcpStreams)
	h.mu.Unlock()

	h.cancel()
	for _, fn := range cancels {
		fn()
	}
	for _, st := range mcpStreams {
		st.closeStream()
	}
	for _, ss := range sessions {
		_ = ss.Close()
	}
	h.wg.Wait()
}

func (h *goalEventHub) listenMCPControl(ch <-chan string, unsub func()) {
	defer h.wg.Done()
	defer unsub()
	for {
		select {
		case <-h.ctx.Done():
			return
		case raw, ok := <-ch:
			if !ok {
				return
			}
			switch raw {
			case notifyReconnectSentinel, notifyOverflowSentinel:
				h.wakeAllMCPStreamsAttachResync()
				continue
			}
			h.handleMCPControl(raw)
		}
	}
}

func (h *goalEventHub) wakeAllMCPStreamsAttachResync() {
	h.mu.Lock()
	streams := make([]*goalMCPStream, 0, len(h.mcpStreams))
	for _, st := range h.mcpStreams {
		streams = append(streams, st)
	}
	h.mu.Unlock()
	for _, st := range streams {
		st.signalAttachResync()
	}
}

func (h *goalEventHub) handleMCPControl(raw string) {
	if h == nil || h.s == nil || raw == "" {
		return
	}
	var p goalMCPControlPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return
	}
	if p.Boot != "" && h.s.Boot != "" && p.Boot == h.s.Boot {
		return
	}
	switch p.Op {
	case goalMCPControlCloseSession:
		if p.SessionID != "" {
			h.closeMCPSession(p.SessionID, 0)
		}
	case goalMCPControlReplaceStream:
		if p.SessionID != "" && p.StreamGen > 0 {
			h.closeMCPSession(p.SessionID, p.StreamGen)
		}
	case goalMCPControlRevokeToken:
		if p.TokenID > 0 {
			h.revokeToken(p.TokenID)
		}
	case goalMCPControlSubResync:
		if p.SessionID != "" {
			h.signalMCPAttachResync(p.SessionID)
		}
	}
}

func (s *Server) emitGoalMCPControl(p goalMCPControlPayload) {
	if s == nil || !s.goalsServing() || s.notifier == nil || s.S == nil || s.S.DB.DB == nil {
		return
	}
	p.Boot = s.Boot
	payload, err := json.Marshal(p)
	if err != nil {
		return
	}
	_, _ = s.S.DB.Exec(`SELECT pg_notify(?, ?)`, goalMCPControlNotifyChannel, string(payload))
}

func (s *Server) closeGoalMCPSessionStreams(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	if hub := s.goalHubIfInit(); hub != nil {
		hub.closeMCPSession(sessionID, 0)
	}
	s.emitGoalMCPControl(goalMCPControlPayload{
		Op:        goalMCPControlCloseSession,
		SessionID: sessionID,
	})
}

func (s *Server) notifyGoalMCPSubResync(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	if hub := s.goalHubIfInit(); hub != nil {
		hub.signalMCPAttachResync(sessionID)
	}
	s.emitGoalMCPControl(goalMCPControlPayload{
		Op:        goalMCPControlSubResync,
		SessionID: sessionID,
	})
}

func (s *Server) notifyGoalMCPTokenRevoked(tokenID int64) {
	if s == nil || tokenID <= 0 {
		return
	}
	if hub := s.goalHubIfInit(); hub != nil {
		hub.revokeToken(tokenID)
	}
	s.emitGoalMCPControl(goalMCPControlPayload{
		Op:      goalMCPControlRevokeToken,
		TokenID: tokenID,
	})
}

func (h *goalEventHub) listenNotify(ch <-chan string, unsub func()) {
	defer h.wg.Done()
	defer unsub()
	for {
		select {
		case <-h.ctx.Done():
			return
		case raw, ok := <-ch:
			if !ok {
				return
			}
			switch raw {
			case notifyReconnectSentinel:
				h.handleNotifierResync("notifier_reconnected")
				continue
			case notifyOverflowSentinel:
				h.handleNotifierResync("notify_overflow")
				continue
			}
			h.handleRemoteNotify(raw)
		}
	}
}

func (h *goalEventHub) signalSSEResyncLocked(sub *goalSSESub, reason string, seq int64) {
	if sub.resyncReason == "" || reason == "notifier_reconnected" || reason == "notify_overflow" {
		sub.resyncReason = reason
	}
	if seq > sub.resyncSeq {
		sub.resyncSeq = seq
	}
	select {
	case sub.resyncCh <- struct{}{}:
	default:
	}
}

func (h *goalEventHub) consumeSSEResync(sub *goalSSESub) (reason, epoch string, seq int64, ok bool) {
	h.mu.Lock()
	reason = sub.resyncReason
	if reason == "" {
		h.mu.Unlock()
		return "", "", 0, false
	}
	sub.resyncReason = ""
	seq = max(sub.resyncSeq, h.seq)
	sub.resyncSeq = 0
	epoch = h.epoch()
	for {
		select {
		case <-sub.ch:
		default:
			h.mu.Unlock()
			return reason, epoch, seq, true
		}
	}
}

func (h *goalEventHub) signalMCPStreamResyncLocked(st *goalMCPStream, reason string, seq int64) {
	if st.resyncReason == "" || reason == "notifier_reconnected" || reason == "notify_overflow" {
		st.resyncReason = reason
	}
	if seq > st.resyncSeq {
		st.resyncSeq = seq
	}
	select {
	case st.resyncCh <- struct{}{}:
	default:
	}
}

func (h *goalEventHub) consumeMCPStreamResync(st *goalMCPStream) (reason, epoch string, seq int64, ok bool) {
	h.mu.Lock()
	reason = st.resyncReason
	if reason == "" {
		h.mu.Unlock()
		return "", "", 0, false
	}
	st.resyncReason = ""
	seq = max(st.resyncSeq, h.seq)
	st.resyncSeq = 0
	epoch = h.epoch()
	for {
		select {
		case <-st.ch:
		default:
			h.mu.Unlock()
			return reason, epoch, seq, true
		}
	}
}

func (h *goalEventHub) registerMCPStream(sessionID string, tokenID, streamGen int64, releasedCh <-chan struct{}) (*goalMCPStream, func()) {
	st := &goalMCPStream{
		sessionID:      sessionID,
		streamGen:      streamGen,
		tokenID:        tokenID,
		ch:             make(chan goalMCPStreamEvent, 64),
		resyncCh:       make(chan struct{}, 1),
		attachResyncCh: make(chan struct{}, 1),
		closeCh:        make(chan struct{}),
		releasedCh:     releasedCh,
	}
	var prev *goalMCPStream
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		st.closeStream()
		return st, func() {}
	}
	if existing := h.mcpStreams[sessionID]; existing != nil {
		if existing.streamGen >= streamGen && streamGen > 0 {
			// A newer stream generation is already registered locally; close this stale one.
			h.mu.Unlock()
			st.closeStream()
			return st, func() {}
		}
		prev = existing
	}
	h.mcpStreams[sessionID] = st
	h.mu.Unlock()
	if prev != nil {
		prev.closeStream()
	}

	var once sync.Once
	return st, func() {
		once.Do(func() {
			st.closeStream()
			h.mu.Lock()
			if h.mcpStreams[sessionID] == st {
				delete(h.mcpStreams, sessionID)
			}
			h.mu.Unlock()
		})
	}
}

func (h *goalEventHub) closeLocalMCPStream(sessionID string, tokenID int64) <-chan struct{} {
	if h == nil || sessionID == "" {
		return nil
	}
	var target *goalMCPStream
	h.mu.Lock()
	if st := h.mcpStreams[sessionID]; st != nil && st.tokenID == tokenID {
		target = st
		delete(h.mcpStreams, sessionID)
	}
	h.mu.Unlock()
	if target == nil {
		return nil
	}
	target.closeStream()
	return target.releasedCh
}

// closeMCPSession closes a local GET /mcp/goals stream for sessionID. When minStreamGen
// is > 0 (replace_stream), only streams with a strictly older generation (< minStreamGen)
// are closed so delayed cross-replica notices can never terminate a newer stream.
func (h *goalEventHub) closeMCPSession(sessionID string, minStreamGen int64) {
	if h == nil || sessionID == "" {
		return
	}
	var target *goalMCPStream
	h.mu.Lock()
	if st := h.mcpStreams[sessionID]; st != nil && (minStreamGen <= 0 || st.streamGen < minStreamGen) {
		target = st
		delete(h.mcpStreams, sessionID)
	}
	h.mu.Unlock()
	if target != nil {
		target.closeStream()
	}
}

func (h *goalEventHub) signalMCPAttachResync(sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	h.mu.Lock()
	st := h.mcpStreams[sessionID]
	h.mu.Unlock()
	if st != nil {
		st.signalAttachResync()
	}
}

func (h *goalEventHub) nextSeqAndEpoch() (int64, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	return h.seq, h.epoch()
}

// handleNotifierResync records an outage/overflow watermark for future subscribers,
// signals every active SSE/long-poll and GET /mcp/goals stream via its lossless resync
// channel, and queues a resync update for active subscriptions/listen sessions.
func (h *goalEventHub) handleNotifierResync(reason string) {
	reason = cmp.Or(reason, "notifier_reconnected")
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.seq++
	h.resyncSeq = h.seq
	h.resyncReason = reason
	if h.seq > h.evictedGoalSeq {
		h.evictedGoalSeq = h.seq
	}
	h.globalEvicted = true
	resyncEv := GoalEvent{
		Seq:     h.seq,
		Epoch:   h.epoch(),
		GoalID:  0,
		Type:    GoalEventResync,
		Summary: "event stream resync required; refresh goal state",
		At:      h.s.nowUnix(),
	}
	for sub := range h.sseSubs {
		h.signalSSEResyncLocked(sub, reason, resyncEv.Seq)
	}
	for _, st := range h.mcpStreams {
		h.signalMCPStreamResyncLocked(st, reason, resyncEv.Seq)
	}
	if len(h.mcpSessions) > 0 {
		h.enqueueMCPLocked(mcpDispatchItem{
			ev:     resyncEv,
			resync: true,
			reason: reason,
		})
	}
	h.mu.Unlock()
}

func (h *goalEventHub) handleRemoteNotify(raw string) {
	if h.s == nil || raw == "" {
		return
	}
	var p goalEventNotifyPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return
	}
	// Ignore our own Postgres NOTIFY echo before inspecting Settings or DB; local
	// dispatch already ran on publish.
	if p.Boot != "" && h.s.Boot != "" && p.Boot == h.s.Boot {
		return
	}
	if p.GoalID <= 0 || p.Type == "" || !h.s.goalsServing() {
		return
	}
	g, err := h.s.S.Goal(p.GoalID)
	if err != nil {
		return
	}
	ev := GoalEvent{
		GoalID:     g.ID,
		Type:       p.Type,
		State:      cmp.Or(p.State, g.State),
		Summary:    h.s.remoteGoalEventSummary(g, p.Type),
		URL:        h.s.goalURL(g.ID),
		NeedsOwner: g.IsWaitingForOwner(),
		At:         cmp.Or(g.UpdatedAt, h.s.nowUnix()),
	}
	h.publishLocal(ev)
}

func (s *Server) remoteGoalEventSummary(g Goal, evType string) string {
	var raw string
	switch evType {
	case GoalEventStarted:
		raw = trimTitle(oneLine(g.Request))
	case GoalEventPlanProposed:
		if g.PlanSeq > 0 {
			raw = fmt.Sprintf("Plan #%d ready for approval: %s", g.PlanSeq, trimTitle(oneLine(g.PlanSummary)))
		} else {
			raw = trimTitle(oneLine(g.PlanSummary))
		}
	case GoalEventPlanApproved:
		raw = "Plan approved; execution active"
	case GoalEventPlanRevised:
		raw = "Plan sent back for revision"
	case GoalEventQuestionAsked:
		if g.NeedsReason != "" && g.NeedsReason != GoalActionQuestion {
			raw = fmt.Sprintf("Goal paused (%s) waiting for owner", g.NeedsReason)
		} else {
			raw = "Owner decision needed"
		}
	case GoalEventQuestionAnswered:
		raw = "Owner answered decision"
	case GoalEventChecksStarted:
		raw = cmp.Or(g.CheckDetail.Summary, "Checking CI on submitted commit")
	case GoalEventChecksFailed:
		raw = cmp.Or(g.CheckDetail.Summary, "CI checks failed")
	case GoalEventReadyForReview:
		raw = cmp.Or(trimTitle(oneLine(g.SubmittedSummary)), g.CheckDetail.Summary, "Result ready for owner review")
	case GoalEventAccepted:
		raw = "Goal accepted"
	case GoalEventSentBack:
		raw = "Goal sent back for rework"
	case GoalEventStopped:
		raw = cmp.Or(g.StopReason, "Goal stopped")
	case GoalEventOwnerMessage:
		raw = "Owner sent a message"
	case GoalEventTeammateMessage:
		raw = "Teammate added a note"
	case GoalEventLeadHandover:
		if g.LeadGeneration > 1 {
			raw = cmp.Or(trimTitle(oneLine(g.HandoverSummary)), fmt.Sprintf("Lead handed over to generation #%d", g.LeadGeneration))
		} else {
			raw = cmp.Or(trimTitle(oneLine(g.HandoverSummary)), "Lead handed over to a fresh generation")
		}
	default:
		raw = string(g.State)
	}
	return s.sanitizeGoalEventSummary(g.Coworker, raw)
}

func (s *Server) sanitizeGoalEventSummary(coworker, raw string) string {
	masked := s.maskGoalMessage(coworker, raw)
	if len(masked) > goalEventMaxSummaryBytes {
		masked = headBytes(masked, goalEventMaxSummaryBytes)
	}
	return masked
}

// emitGoalEvent publishes a post-commit goal transition event to in-process subscribers
// and broadcasts a compact, secret-free Postgres NOTIFY across Tahoma processes.
func (s *Server) emitGoalEvent(g Goal, eventType, summary string) {
	if s == nil || g.ID <= 0 || eventType == "" {
		return
	}
	hub := s.goalEvents()
	ev := GoalEvent{
		GoalID:     g.ID,
		Type:       eventType,
		State:      g.State,
		Summary:    s.sanitizeGoalEventSummary(g.Coworker, summary),
		URL:        s.goalURL(g.ID),
		NeedsOwner: g.IsWaitingForOwner(),
		At:         s.nowUnix(),
	}
	seq := hub.publishLocal(ev)
	if seq == 0 {
		return
	}
	if s.notifier != nil && s.S != nil && s.S.DB.DB != nil {
		payload, err := json.Marshal(goalEventNotifyPayload{
			GoalID: g.ID,
			Type:   eventType,
			State:  g.State,
			Seq:    seq,
			Boot:   s.Boot,
		})
		if err == nil {
			_, _ = s.S.DB.Exec(`SELECT pg_notify(?, ?)`, goalEventsNotifyChannel, string(payload))
		}
	}
}

func (s *Server) committedGoalSnapshotEvent(g Goal) GoalEvent {
	var evType string
	switch g.State {
	case GoalPlanning:
		if g.WaitingSince > 0 {
			evType = GoalEventPlanProposed
		} else {
			evType = GoalEventStarted
		}
	case GoalWorking:
		switch {
		case g.CheckState == "failed":
			evType = GoalEventChecksFailed
		case g.PlanApprovedAt > 0 && g.SubmissionSeq == 0:
			evType = GoalEventPlanApproved
		default:
			evType = GoalEventStarted
		}
	case GoalChecking:
		evType = GoalEventChecksStarted
	case GoalReady:
		evType = GoalEventReadyForReview
	case GoalNeedsPerson:
		evType = GoalEventQuestionAsked
	case GoalAccepted:
		evType = GoalEventAccepted
	case GoalStopped:
		evType = GoalEventStopped
	default:
		evType = GoalEventStarted
	}
	return GoalEvent{
		GoalID:     g.ID,
		Type:       evType,
		State:      g.State,
		Summary:    s.remoteGoalEventSummary(g, evType),
		URL:        s.goalURL(g.ID),
		NeedsOwner: g.IsWaitingForOwner(),
		At:         cmp.Or(g.UpdatedAt, g.CreatedAt, s.nowUnix()),
	}
}

func (h *goalEventHub) enqueueMCPLocked(item mcpDispatchItem) {
	if len(h.mcpQueue) >= maxGoalMCPQueueSize {
		h.mcpQueue = h.mcpQueue[:0]
		h.mcpQueue = append(h.mcpQueue, mcpDispatchItem{
			resync: true,
			reason: "queue_overflow",
			ev: GoalEvent{
				Seq:   h.seq,
				Epoch: h.epoch(),
				Type:  GoalEventResync,
			},
		})
	} else {
		h.mcpQueue = append(h.mcpQueue, item)
	}
	select {
	case h.mcpWake <- struct{}{}:
	default:
	}
}

// seedCommittedEvent records a synthesized initial committed-state event for goalID if
// its per-goal ring is still empty, assigning a real monotonic Seq without broadcasting
// to unrelated global subscribers. Returns the seeded (or existing latest) events.
func (h *goalEventHub) seedCommittedEvent(ev GoalEvent) ([]GoalEvent, int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, h.seq
	}
	if ring := h.perGoal[ev.GoalID]; ring != nil && len(ring.events) > 0 {
		out := make([]GoalEvent, len(ring.events))
		copy(out, ring.events)
		return out, h.seq
	}
	h.seq++
	ev.Seq = h.seq
	ev.Epoch = h.epoch()
	if len(h.perGoal) >= goalEventMaxTrackedGoals {
		var oldestID, oldestSeq int64
		for id, r := range h.perGoal {
			if oldestID == 0 || r.lastSeq < oldestSeq {
				oldestID = id
				oldestSeq = r.lastSeq
			}
		}
		if oldestID != 0 {
			if oldestSeq > h.evictedGoalSeq {
				h.evictedGoalSeq = oldestSeq
			}
			delete(h.perGoal, oldestID)
		}
	}
	h.perGoal[ev.GoalID] = &goalRing{
		events:     []GoalEvent{ev},
		lastSeq:    ev.Seq,
		evicted:    h.evictedGoalSeq > 0,
		evictedSeq: h.evictedGoalSeq,
	}
	return []GoalEvent{ev}, h.seq
}

func (h *goalEventHub) publishLocal(ev GoalEvent) int64 {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return 0
	}
	h.seq++
	ev.Seq = h.seq
	ev.Epoch = h.epoch()

	ring := h.perGoal[ev.GoalID]
	if ring == nil {
		if len(h.perGoal) >= goalEventMaxTrackedGoals {
			var oldestID int64
			var oldestSeq int64
			for id, r := range h.perGoal {
				if oldestID == 0 || r.lastSeq < oldestSeq {
					oldestID = id
					oldestSeq = r.lastSeq
				}
			}
			if oldestID != 0 {
				if oldestSeq > h.evictedGoalSeq {
					h.evictedGoalSeq = oldestSeq
				}
				delete(h.perGoal, oldestID)
			}
		}
		ring = &goalRing{
			evicted:    h.evictedGoalSeq > 0,
			evictedSeq: h.evictedGoalSeq,
		}
		h.perGoal[ev.GoalID] = ring
	}
	ring.events = append(ring.events, ev)
	if len(ring.events) > goalEventRingPerGoal {
		copy(ring.events, ring.events[len(ring.events)-goalEventRingPerGoal:])
		ring.events = ring.events[:goalEventRingPerGoal]
		ring.evicted = true
	}
	ring.lastSeq = ev.Seq

	h.globalRing = append(h.globalRing, ev)
	if len(h.globalRing) > goalEventGlobalRingSize {
		copy(h.globalRing, h.globalRing[len(h.globalRing)-goalEventGlobalRingSize:])
		h.globalRing = h.globalRing[:goalEventGlobalRingSize]
		h.globalEvicted = true
	}

	for sub := range h.sseSubs {
		if sub.goalID == 0 || sub.goalID == ev.GoalID {
			select {
			case sub.ch <- ev:
			default:
				h.signalSSEResyncLocked(sub, "queue_overflow", ev.Seq)
			}
		}
	}
	// Enqueue MCP pushes under h.mu right after h.seq++ so concurrent publishers
	// preserve strictly monotonic Seq ordering across both batch-matched GET /mcp/goals
	// streams and SEP-2575 subscriptions/listen sessions.
	if len(h.mcpStreams) > 0 || h.hasMCPSubscribersLocked(ev.GoalID) {
		h.enqueueMCPLocked(mcpDispatchItem{ev: ev})
	}
	h.mu.Unlock()

	return ev.Seq
}

// subscribeSSE atomically checks cursor freshness, captures any buffered replay events
// after sinceSeq (when replayFromSince is true), and registers a live event channel so
// no event is missed between replay and streaming.
func (h *goalEventHub) subscribeSSE(ctx context.Context, goalID int64, reqEpoch string, sinceSeq int64, replayFromSince bool) goalSSESubscription {
	justStarted, notReady := h.ensureListening(ctx)
	needsAttachResync := justStarted || notReady
	sub := &goalSSESub{
		goalID:   goalID,
		ch:       make(chan GoalEvent, 64),
		resyncCh: make(chan struct{}, 1),
	}
	h.mu.Lock()
	curEpoch := h.epoch()
	curSeq := h.seq
	var reset bool
	var resetReason string
	var ringEmpty bool
	var replay []GoalEvent

	reqEpoch = strings.TrimSpace(reqEpoch)
	switch {
	case reqEpoch != "" && reqEpoch != curEpoch:
		reset = true
		resetReason = "epoch_mismatch"
	case replayFromSince && sinceSeq > curSeq:
		reset = true
		resetReason = "cursor_ahead"
	case replayFromSince && h.resyncSeq > 0 && sinceSeq < h.resyncSeq:
		reset = true
		resetReason = cmp.Or(h.resyncReason, "notifier_reconnected")
	case replayFromSince && sinceSeq > 0:
		if goalID > 0 {
			if ring := h.perGoal[goalID]; ring != nil {
				if (ring.evicted && len(ring.events) > 0 && sinceSeq < ring.events[0].Seq-1) ||
					(ring.evictedSeq > 0 && sinceSeq <= ring.evictedSeq) {
					reset = true
					resetReason = "cursor_evicted"
				}
			} else if h.evictedGoalSeq > 0 && sinceSeq <= h.evictedGoalSeq {
				reset = true
				resetReason = "cursor_evicted"
			}
		} else {
			if h.globalEvicted && (len(h.globalRing) == 0 || sinceSeq < h.globalRing[0].Seq-1) {
				reset = true
				resetReason = "cursor_evicted"
			}
		}
	}

	if !reset && replayFromSince {
		if goalID > 0 {
			ring := h.perGoal[goalID]
			if ring == nil || len(ring.events) == 0 {
				ringEmpty = true
			} else {
				for _, ev := range ring.events {
					if ev.Seq > sinceSeq {
						replay = append(replay, ev)
					}
				}
			}
		} else {
			for _, ev := range h.globalRing {
				if ev.Seq > sinceSeq {
					replay = append(replay, ev)
				}
			}
		}
	}
	if !h.closed {
		h.sseSubs[sub] = struct{}{}
	}
	h.mu.Unlock()

	var once sync.Once
	return goalSSESubscription{
		ch:               sub.ch,
		resyncCh:         sub.resyncCh,
		consumeResync:    func() (string, string, int64, bool) { return h.consumeSSEResync(sub) },
		replay:           replay,
		epoch:            curEpoch,
		currentSeq:       curSeq,
		reset:            reset,
		resetReason:      resetReason,
		listenerAttached: needsAttachResync,
		ringEmpty:        ringEmpty,
		unsub: func() {
			once.Do(func() {
				h.mu.Lock()
				delete(h.sseSubs, sub)
				h.mu.Unlock()
			})
		},
	}
}

func (h *goalEventHub) acquireStream(tokenID int64) (func(), bool) {
	h.mu.Lock()
	if h.tokenStreams[tokenID] >= maxGoalStreamsPerToken {
		h.mu.Unlock()
		return nil, false
	}
	h.tokenStreams[tokenID]++
	h.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			if n := h.tokenStreams[tokenID] - 1; n <= 0 {
				delete(h.tokenStreams, tokenID)
			} else {
				h.tokenStreams[tokenID] = n
			}
			h.mu.Unlock()
		})
	}, true
}

func (h *goalEventHub) acquireActorStream(actor string) (func(), bool) {
	actor = normalizeActor(actor)
	if actor == "" {
		return func() {}, true
	}
	h.mu.Lock()
	if h.actorStreams[actor] >= maxGoalStreamsPerToken {
		h.mu.Unlock()
		return nil, false
	}
	h.actorStreams[actor]++
	h.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			if n := h.actorStreams[actor] - 1; n <= 0 {
				delete(h.actorStreams, actor)
			} else {
				h.actorStreams[actor] = n
			}
			h.mu.Unlock()
		})
	}, true
}

// trackTokenStream derives a context that is cancelled when parent ends, when the hub
// shuts down, or when tokenID is revoked via RevokeAccessToken.
func (h *goalEventHub) trackTokenStream(parent context.Context, tokenID int64) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	stopHub := context.AfterFunc(h.ctx, cancel)
	cp := &cancel

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancel()
		stopHub()
		return ctx, func() {}
	}
	if h.tokenCancels[tokenID] == nil {
		h.tokenCancels[tokenID] = make(map[*context.CancelFunc]struct{})
	}
	h.tokenCancels[tokenID][cp] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			stopHub()
			h.mu.Lock()
			if m := h.tokenCancels[tokenID]; m != nil {
				delete(m, cp)
				if len(m) == 0 {
					delete(h.tokenCancels, tokenID)
				}
			}
			h.mu.Unlock()
			cancel()
		})
	}
}

// revokeToken immediately cancels all open SSE streams and closes all stateful MCP
// sessions belonging to tokenID.
func (h *goalEventHub) revokeToken(tokenID int64) {
	if tokenID <= 0 {
		return
	}
	h.mu.Lock()
	var cancels []context.CancelFunc
	if m := h.tokenCancels[tokenID]; m != nil {
		for cp := range m {
			cancels = append(cancels, *cp)
		}
		delete(h.tokenCancels, tokenID)
	}
	var sessions []*mcp.ServerSession
	for ss, st := range h.mcpSessions {
		if st.auth.tokenID == tokenID {
			sessions = append(sessions, ss)
			delete(h.mcpSessions, ss)
		}
	}
	var mcpStreams []*goalMCPStream
	for sid, st := range h.mcpStreams {
		if st.tokenID == tokenID {
			mcpStreams = append(mcpStreams, st)
			delete(h.mcpStreams, sid)
		}
	}
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	for _, st := range mcpStreams {
		st.closeStream()
	}
	for _, ss := range sessions {
		_ = ss.Close()
	}
}

// registerMCPSession tracks a stateful MCP session and bounds total sessions per token
// (evicting the oldest idle unsubscribed session when a token exceeds the cap).
func (h *goalEventHub) registerMCPSession(ctx context.Context, ss *mcp.ServerSession, auth goalMCPAuth) bool {
	if ss == nil {
		return false
	}
	justStarted, notReady := h.ensureListening(ctx)
	needsResync := justStarted || notReady
	var evict *mcp.ServerSession
	var watch bool

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = ss.Close()
		return false
	}
	st := h.mcpSessions[ss]
	if st == nil {
		h.mcpOrder++
		st = &goalMCPSessionState{
			session:           ss,
			auth:              auth,
			createdAt:         h.mcpOrder,
			subs:              make(map[string]int64),
			attachResyncedURI: make(map[string]bool),
			needsAttachResync: needsResync,
			watched:           true,
		}
		h.mcpSessions[ss] = st
		watch = true

		// Bound stateful sessions per token: evict the oldest idle unsubscribed session
		// first, falling back to the oldest session overall so a token can never hold
		// more than maxGoalMCPSessionsPerToken sessions in memory.
		count := 0
		var oldestIdle, oldestAny *goalMCPSessionState
		for _, cur := range h.mcpSessions {
			if cur.auth.tokenID != auth.tokenID {
				continue
			}
			count++
			if cur.session == ss {
				continue
			}
			if oldestAny == nil || cur.createdAt < oldestAny.createdAt {
				oldestAny = cur
			}
			if len(cur.subs) == 0 && (oldestIdle == nil || cur.createdAt < oldestIdle.createdAt) {
				oldestIdle = cur
			}
		}
		if count > maxGoalMCPSessionsPerToken {
			victim := oldestIdle
			if victim == nil {
				victim = oldestAny
			}
			if victim != nil {
				evict = victim.session
				delete(h.mcpSessions, evict)
			}
		}
	} else {
		st.auth = auth
		if needsResync {
			st.needsAttachResync = true
		}
	}
	h.mu.Unlock()

	if evict != nil {
		go func() { _ = evict.Close() }()
	}
	if watch {
		h.wg.Add(1)
		go h.watchMCPSession(ss)
	}
	return needsResync
}

func (h *goalEventHub) watchMCPSession(ss *mcp.ServerSession) {
	defer h.wg.Done()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = ss.Wait()
	}()
	select {
	case <-done:
	case <-h.ctx.Done():
		_ = ss.Close()
		<-done
	}
	h.unregisterMCPSession(ss)
}

func (h *goalEventHub) unregisterMCPSession(ss *mcp.ServerSession) {
	h.mu.Lock()
	delete(h.mcpSessions, ss)
	h.mu.Unlock()
}

func (h *goalEventHub) addMCPSubscription(ctx context.Context, ss *mcp.ServerSession, auth goalMCPAuth, uri string, goalID int64) error {
	justStarted := h.registerMCPSession(ctx, ss, auth)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "server shutting down"}
	}
	st := h.mcpSessions[ss]
	if st == nil {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "session closed"}
	}
	if _, exists := st.subs[uri]; !exists && len(st.subs) >= maxGoalMCPSubsPerSession {
		return &jsonrpc.Error{
			Code:    jsonrpc.CodeInvalidParams,
			Message: fmt.Sprintf("too many active subscriptions for this session (limit %d)", maxGoalMCPSubsPerSession),
		}
	}
	st.auth = auth
	if justStarted {
		st.needsAttachResync = true
	}
	st.subs[uri] = goalID
	return nil
}

// maybeEnqueueMCPAttachResyncAll queues targeted notifications/resources/updated resyncs
// for every URI subscribed on a SEP-2575 subscriptions/listen session after its
// notifications/subscriptions/acknowledged frame has been sent on a cold replica.
func (h *goalEventHub) maybeEnqueueMCPAttachResyncAll(ss *mcp.ServerSession) {
	if ss == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	st := h.mcpSessions[ss]
	if st == nil || !st.needsAttachResync {
		return
	}
	for uri := range st.subs {
		if st.attachResyncedURI[uri] {
			continue
		}
		st.attachResyncedURI[uri] = true
		h.seq++
		h.enqueueMCPLocked(mcpDispatchItem{
			ev: GoalEvent{
				Seq:   h.seq,
				Epoch: h.epoch(),
				Type:  GoalEventResync,
			},
			resync:        true,
			resyncURI:     uri,
			targetSession: ss,
			reason:        "listener_attached",
		})
	}
}

func (h *goalEventHub) setResyncTarget(ss *mcp.ServerSession) {
	h.mu.Lock()
	h.resyncTargetSess = ss
	h.mu.Unlock()
}

func (h *goalEventHub) resyncTarget() *mcp.ServerSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resyncTargetSess
}

func (h *goalEventHub) removeMCPSubscription(ss *mcp.ServerSession, uri string) {
	h.mu.Lock()
	if st := h.mcpSessions[ss]; st != nil {
		delete(st.subs, uri)
	}
	h.mu.Unlock()
}

func (h *goalEventHub) mcpSessionSub(ss *mcp.ServerSession, uri string) (goalMCPAuth, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.mcpSessions[ss]
	if st == nil {
		return goalMCPAuth{}, false
	}
	if _, ok := st.subs[uri]; !ok {
		return goalMCPAuth{}, false
	}
	return st.auth, true
}

func (h *goalEventHub) hasMCPSubscribersLocked(goalID int64) bool {
	goalURI := goalResourceURI(goalID)
	for _, st := range h.mcpSessions {
		if _, ok := st.subs[goalURI]; ok {
			return true
		}
		if _, ok := st.subs[goalListResourceURI]; ok {
			return true
		}
	}
	return false
}

func (h *goalEventHub) hasMCPSubscribers(goalID int64) (hasGoal, hasList bool) {
	goalURI := goalResourceURI(goalID)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, st := range h.mcpSessions {
		if _, ok := st.subs[goalURI]; ok {
			hasGoal = true
		}
		if _, ok := st.subs[goalListResourceURI]; ok {
			hasList = true
		}
		if hasGoal && hasList {
			return true, true
		}
	}
	return hasGoal, hasList
}

func (h *goalEventHub) allSubscribedMCPURIs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := make(map[string]struct{})
	for _, st := range h.mcpSessions {
		for uri := range st.subs {
			seen[uri] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for uri := range seen {
		out = append(out, uri)
	}
	return out
}

func (h *goalEventHub) popMCPBatch() []mcpDispatchItem {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.mcpQueue) == 0 {
		return nil
	}
	batch := make([]mcpDispatchItem, len(h.mcpQueue))
	copy(batch, h.mcpQueue)
	h.mcpQueue = h.mcpQueue[:0]
	return batch
}

func (h *goalEventHub) dispatchMCPStreamsBatch(ev GoalEvent) {
	if h == nil || h.s == nil || h.s.S == nil || h.s.S.DB.DB == nil {
		return
	}
	h.mu.Lock()
	if len(h.mcpStreams) == 0 {
		h.mu.Unlock()
		return
	}
	streams := make([]*goalMCPStream, 0, len(h.mcpStreams))
	sessionIDs := make([]string, 0, len(h.mcpStreams))
	for sid, st := range h.mcpStreams {
		streams = append(streams, st)
		sessionIDs = append(sessionIDs, sid)
	}
	h.mu.Unlock()

	matches, err := h.s.S.MatchGoalMCPSubscriptions(h.ctx, sessionIDs, goalResourceURI(ev.GoalID), goalListResourceURI, h.s.nowUnix())
	if err != nil {
		h.mu.Lock()
		for _, st := range streams {
			h.signalMCPStreamResyncLocked(st, "store_error", ev.Seq)
		}
		h.mu.Unlock()
		return
	}

	var dead []*goalMCPStream
	for _, st := range streams {
		m, ok := matches[st.sessionID]
		if !ok || !m.Alive {
			dead = append(dead, st)
			continue
		}
		if !m.HasGoal && !m.HasList {
			continue
		}
		select {
		case st.ch <- goalMCPStreamEvent{ev: ev, hasGoal: m.HasGoal, hasList: m.HasList}:
		default:
			h.mu.Lock()
			h.signalMCPStreamResyncLocked(st, "queue_overflow", ev.Seq)
			h.mu.Unlock()
		}
	}
	if len(dead) > 0 {
		h.mu.Lock()
		for _, st := range dead {
			if h.mcpStreams[st.sessionID] == st {
				delete(h.mcpStreams, st.sessionID)
			}
		}
		h.mu.Unlock()
		for _, st := range dead {
			st.closeStream()
		}
	}
}

func (h *goalEventHub) mcpDispatchLoop() {
	defer h.wg.Done()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-h.mcpWake:
			for {
				if h.ctx.Err() != nil {
					return
				}
				batch := h.popMCPBatch()
				if len(batch) == 0 {
					break
				}
				if h.s == nil || !h.s.goalsServing() {
					continue
				}
				srv := h.s.goalMCPSrvVal.Load()
				for _, item := range batch {
					if h.ctx.Err() != nil {
						return
					}
					if item.resync {
						if item.targetSession == nil {
							reason := cmp.Or(item.reason, "queue_overflow")
							h.mu.Lock()
							for _, st := range h.mcpStreams {
								h.signalMCPStreamResyncLocked(st, reason, item.ev.Seq)
							}
							h.mu.Unlock()
						}
						if srv == nil {
							continue
						}
						var uris []string
						if item.resyncURI != "" {
							uris = []string{item.resyncURI}
						} else {
							uris = h.allSubscribedMCPURIs()
						}
						if item.targetSession != nil {
							h.setResyncTarget(item.targetSession)
						}
						for _, uri := range uris {
							meta := mcp.Meta{
								"epoch":  item.ev.Epoch,
								"seq":    item.ev.Seq,
								"type":   GoalEventResync,
								"reason": cmp.Or(item.reason, "notifier_reconnected"),
							}
							if id, ok := parseGoalResourceURI(uri); ok {
								meta["goal_id"] = id
							}
							_ = srv.ResourceUpdated(h.ctx, &mcp.ResourceUpdatedNotificationParams{
								URI:  uri,
								Meta: meta,
							})
						}
						if item.targetSession != nil {
							h.setResyncTarget(nil)
						}
						continue
					}
					ev := item.ev
					h.dispatchMCPStreamsBatch(ev)
					if srv == nil {
						continue
					}
					hasGoal, hasList := h.hasMCPSubscribers(ev.GoalID)
					if !hasGoal && !hasList {
						continue
					}
					meta := mcp.Meta{
						"epoch":   ev.Epoch,
						"goal_id": ev.GoalID,
						"seq":     ev.Seq,
						"type":    ev.Type,
						"state":   string(ev.State),
					}
					if hasGoal {
						_ = srv.ResourceUpdated(h.ctx, &mcp.ResourceUpdatedNotificationParams{
							URI:  goalResourceURI(ev.GoalID),
							Meta: meta,
						})
					}
					if hasList {
						_ = srv.ResourceUpdated(h.ctx, &mcp.ResourceUpdatedNotificationParams{
							URI:  goalListResourceURI,
							Meta: meta,
						})
					}
				}
			}
		}
	}
}

// allowMCPResourceUpdated enforces per-session token re-verification and
// TAHOMA_SCOPE_CONVERSATIONS authorization immediately before every pushed
// notifications/resources/updated frame.
func (s *Server) allowMCPResourceUpdated(ctx context.Context, req mcp.Request) bool {
	ss, ok := req.GetSession().(*mcp.ServerSession)
	if !ok || ss == nil {
		return false
	}
	params, ok := req.GetParams().(*mcp.ResourceUpdatedNotificationParams)
	if !ok || params == nil {
		return false
	}
	hub := s.goalHubIfInit()
	if hub == nil {
		return false
	}
	if target := hub.resyncTarget(); target != nil && target != ss {
		return false
	}
	if !s.goalsServing() {
		hub.unregisterMCPSession(ss)
		go func() { _ = ss.Close() }()
		return false
	}
	sessAuth, ok := hub.mcpSessionSub(ss, params.URI)
	if !ok {
		return false
	}
	actor, _, err := s.verifyAccessTokenHash(ctx, sessAuth.tokenHash, false)
	if err != nil {
		hub.unregisterMCPSession(ss)
		go func() { _ = ss.Close() }()
		return false
	}
	// A resync on tahoma://goals carries no goal-specific data and simply prompts an
	// already-authenticated subscriber to re-read its own scoped list.
	if params.URI == goalListResourceURI && params.Meta != nil {
		if typ, _ := params.Meta["type"].(string); typ == GoalEventResync {
			return true
		}
	}
	var goalID int64
	if id, ok := parseGoalResourceURI(params.URI); ok {
		goalID = id
	} else if params.URI == goalListResourceURI && params.Meta != nil {
		switch v := params.Meta["goal_id"].(type) {
		case int64:
			goalID = v
		case int:
			goalID = int64(v)
		case float64:
			goalID = int64(v)
		}
	}
	if goalID <= 0 {
		return false
	}
	g, err := s.S.Goal(goalID)
	if err != nil || !s.canViewGoal(ctx, actor, g) {
		if params.URI != goalListResourceURI {
			hub.removeMCPSubscription(ss, params.URI)
		}
		return false
	}
	return true
}

// --- MCP Resource Handlers & Subscriptions -------------------------------------------

func (s *Server) registerGoalMCPResources(srv *mcp.Server) {
	srv.AddResource(&mcp.Resource{
		URI:         goalListResourceURI,
		Name:        "goals",
		Title:       "Tahoma goals",
		Description: "List of Tahoma goals visible to the authenticated caller. Starts no turn.",
		MIMEType:    "application/json",
	}, s.readGoalsListResource)

	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: goalResourceURITemplate,
		Name:        "goal",
		Title:       "Goal status",
		Description: "Live status, checks, open approvals, swarm members, tasks, and board count for one Tahoma goal. Starts no turn.",
		MIMEType:    "application/json",
	}, s.readGoalResource)
}

func (s *Server) goalMCPError(op string, err error) error {
	if pub, ok := publicMessage(err); ok {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: pub}
	}
	id := s.logInternalError("goal mcp operation failed", err, "op", op)
	return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: fmt.Sprintf("internal error (request %s); Tahoma's log has why", id)}
}

func (s *Server) readGoalsListResource(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	if !s.goalsServing() {
		return nil, mcp.ResourceNotFoundError(req.Params.URI)
	}
	authInfo, ok := goalMCPAuthFromCtx(ctx)
	if !ok {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "unauthenticated request"}
	}
	actor, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "invalid, expired, or revoked access token"}
	}
	res, err := s.ListGoals(ctx, actor, GoalFilter{Limit: pageSize})
	if err != nil {
		return nil, s.goalMCPError("resources/read(tahoma://goals)", err)
	}
	type item struct {
		GoalSummaryItem
		URL string `json:"url"`
	}
	items := make([]item, 0, len(res.Rows))
	for _, r := range res.Rows {
		items = append(items, item{GoalSummaryItem: r, URL: s.goalURL(r.ID)})
	}
	b, err := json.MarshalIndent(map[string]any{"goals": items, "next": res.Next}, "", "  ")
	if err != nil {
		return nil, s.goalMCPError("resources/read(tahoma://goals)", err)
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{
			URI:      goalListResourceURI,
			MIMEType: "application/json",
			Text:     string(b),
		}},
	}, nil
}

func (s *Server) goalMCPDetailPayload(goalID int64, detail GoalDetailResponse) map[string]any {
	out := map[string]any{
		"url":            s.goalURL(goalID),
		"goal":           detail.Goal,
		"checks":         detail.Checks,
		"open_approvals": detail.OpenApprovals,
		"members":        detail.Members,
		"tasks":          detail.Tasks,
		"handovers":      detail.Handovers,
		"board_count":    detail.BoardCount,
	}
	if detail.ParentGoal != nil {
		out["parent_goal"] = detail.ParentGoal
	}
	if len(detail.SubGoals) > 0 {
		out["subgoals"] = detail.SubGoals
	}
	if len(detail.Placements) > 0 {
		out["placements"] = detail.Placements
	}
	return out
}

func (s *Server) readGoalResource(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := req.Params.URI
	if !s.goalsServing() {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	goalID, ok := parseGoalResourceURI(uri)
	if !ok {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	authInfo, ok := goalMCPAuthFromCtx(ctx)
	if !ok {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "unauthenticated request"}
	}
	actor, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "invalid, expired, or revoked access token"}
	}
	detail, err := s.GoalStatus(ctx, actor, goalID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		return nil, s.goalMCPError("resources/read(tahoma://goals/{id})", err)
	}
	b, err := json.MarshalIndent(s.goalMCPDetailPayload(goalID, detail), "", "  ")
	if err != nil {
		return nil, s.goalMCPError("resources/read(tahoma://goals/{id})", err)
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     string(b),
		}},
	}, nil
}

func (s *Server) handleGoalMCPSubscribe(ctx context.Context, req *mcp.SubscribeRequest) error {
	if !s.goalsServing() {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "goals are disabled"}
	}
	authInfo, ok := goalMCPAuthFromCtx(ctx)
	if !ok {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "unauthenticated request"}
	}
	actor, rec, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false)
	if err != nil {
		if req.Session != nil {
			go func() { _ = req.Session.Close() }()
		}
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "invalid, expired, or revoked access token"}
	}

	uri := strings.TrimSpace(req.Params.URI)
	var goalID int64
	if uri != goalListResourceURI {
		id, ok := parseGoalResourceURI(uri)
		if !ok {
			return mcp.ResourceNotFoundError(uri)
		}
		g, err := s.S.Goal(id)
		if err != nil || !s.canViewGoal(ctx, actor, g) {
			return mcp.ResourceNotFoundError(uri)
		}
		goalID = id
	}

	// Postgres-backed Streamable HTTP session (Mcp-Session-Id): works identically
	// regardless of which replica handled initialize or holds GET /mcp/goals.
	if sess, hasSess := goalMCPSessionFromCtx(ctx); hasSess {
		justStarted, notReady := s.goalEvents().ensureListening(ctx)
		pending, err := s.S.AddGoalMCPSubscription(ctx, sess.ID, rec.ID, uri, goalID,
			maxGoalMCPSubsPerSession, s.nowUnix(), justStarted || notReady)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "session closed"}
			}
			if errors.Is(err, errGoalMCPSubLimit) {
				return &jsonrpc.Error{
					Code:    jsonrpc.CodeInvalidParams,
					Message: fmt.Sprintf("too many active subscriptions for this session (limit %d)", maxGoalMCPSubsPerSession),
				}
			}
			return s.goalMCPError("resources/subscribe", err)
		}
		if pending {
			s.notifyGoalMCPSubResync(sess.ID)
		}
		return nil
	}

	// Stateless SEP-2575 subscriptions/listen stream (>= 2026-07-28): single long-lived
	// HTTP POST stream on this replica.
	if req.Session == nil {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "missing MCP session"}
	}
	if !isGoalMCPListenStream(ctx) {
		ip := req.Session.InitializeParams()
		if ip == nil || ip.ProtocolVersion < mcpProtocolVersion20260728 {
			return &jsonrpc.Error{
				Code:    jsonrpc.CodeInvalidRequest,
				Message: "resources/subscribe requires an active MCP session (send initialize first and include Mcp-Session-Id)",
			}
		}
	}
	authInfo.actor = actor
	authInfo.tokenID = rec.ID
	return s.goalEvents().addMCPSubscription(ctx, req.Session, authInfo, uri, goalID)
}

func (s *Server) handleGoalMCPUnsubscribe(ctx context.Context, req *mcp.UnsubscribeRequest) error {
	uri := strings.TrimSpace(req.Params.URI)
	if sess, hasSess := goalMCPSessionFromCtx(ctx); hasSess {
		if err := s.S.DeleteGoalMCPSubscription(ctx, sess.ID, uri); err != nil {
			return s.goalMCPError("resources/unsubscribe", err)
		}
		return nil
	}
	if hub := s.goalHubIfInit(); hub != nil && req.Session != nil {
		hub.removeMCPSubscription(req.Session, uri)
	}
	return nil
}

// serveGoalMCPSSE serves GET /mcp/goals as a standard MCP Streamable HTTP standalone SSE
// stream backed by Postgres session/subscription state and goalEventHub LISTEN/NOTIFY,
// so subscriptions created on any replica push notifications over whichever replica holds
// the client's open GET stream.
func (s *Server) serveGoalMCPSSE(w http.ResponseWriter, r *http.Request, sess GoalMCPSession, authInfo goalMCPAuth, releasedCh <-chan struct{}) {
	ctx := r.Context()
	fl, ok := w.(http.Flusher)
	if !ok {
		s.apiError(w, r, errors.New("streaming unsupported"))
		return
	}

	streamGen, alive, err := s.S.AdvanceGoalMCPStreamGen(ctx, sess.ID, authInfo.tokenID, s.nowUnix())
	if err != nil {
		s.logInternalError("goal mcp advance stream generation failed", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !alive {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	hub := s.goalEvents()
	justStarted, notReady := hub.ensureListening(ctx)
	st, unsub := hub.registerMCPStream(sess.ID, authInfo.tokenID, streamGen, releasedCh)
	defer unsub()

	// Ask sibling replicas to close any older GET stream generation (< streamGen) for this
	// session ID so client reconnects across replicas free stale slots without delayed
	// notices ever closing a newer stream.
	s.emitGoalMCPControl(goalMCPControlPayload{
		Op:        goalMCPControlReplaceStream,
		SessionID: sess.ID,
		StreamGen: streamGen,
	})

	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprint(w, ": ok\n\n"); err != nil {
		return
	}
	fl.Flush()

	writeMCPNotification := func(uri string, meta map[string]any) bool {
		msg := map[string]any{
			"jsonrpc": "2.0",
			"method":  "notifications/resources/updated",
			"params": map[string]any{
				"uri":   uri,
				"_meta": meta,
			},
		}
		data, err := json.Marshal(msg)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", data); err != nil {
			return false
		}
		fl.Flush()
		return true
	}

	emitResyncForURIs := func(uris []string, reason, epoch string, seq int64) bool {
		if len(uris) == 0 {
			return true
		}
		if !s.goalsServing() {
			return false
		}
		actor, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false)
		if err != nil {
			return false
		}
		for _, uri := range uris {
			meta := map[string]any{
				"epoch":  epoch,
				"seq":    seq,
				"type":   GoalEventResync,
				"reason": cmp.Or(reason, "notifier_reconnected"),
			}
			if id, ok := parseGoalResourceURI(uri); ok {
				g, gerr := s.S.Goal(id)
				if gerr != nil || !s.canViewGoal(ctx, actor, g) {
					_ = s.S.DeleteGoalMCPSubscription(ctx, sess.ID, uri)
					continue
				}
				meta["goal_id"] = id
			}
			if !writeMCPNotification(uri, meta) {
				return false
			}
		}
		return true
	}

	handleAttachResync := func() bool {
		if !s.goalsServing() {
			return false
		}
		alive, uris, err := s.S.ClaimGoalMCPAttachResyncURIs(ctx, sess.ID, authInfo.tokenID, s.nowUnix())
		if err != nil || !alive {
			return false
		}
		if len(uris) == 0 {
			return true
		}
		seq, epoch := hub.nextSeqAndEpoch()
		return emitResyncForURIs(uris, "listener_attached", epoch, seq)
	}

	handleStreamResync := func() (handled bool, keepGoing bool) {
		reason, epoch, seq, ok := hub.consumeMCPStreamResync(st)
		if !ok {
			return false, true
		}
		if !s.goalsServing() {
			return true, false
		}
		alive, uris, err := s.S.GoalMCPSessionURIs(ctx, sess.ID, authInfo.tokenID, s.nowUnix())
		if err != nil || !alive {
			return true, false
		}
		return true, emitResyncForURIs(uris, reason, epoch, seq)
	}

	// Whenever a GET stream opens on a session that already holds saved subscriptions
	// (for example, reconnecting after a rolling restart, replica switch, or network drop),
	// emit a resync notification for each subscribed URI so clients refresh any committed
	// goal transitions that occurred while disconnected. Brand-new sessions that open GET
	// before calling resources/subscribe have zero saved URIs and emit no extra frames.
	alive, uris, err := s.S.GoalMCPSessionURIs(ctx, sess.ID, authInfo.tokenID, s.nowUnix())
	if err != nil || !alive {
		return
	}
	if len(uris) > 0 {
		reason := "stream_resumed"
		if justStarted || notReady {
			reason = "listener_attached"
		}
		_, _, _ = s.S.ClaimGoalMCPAttachResyncURIs(ctx, sess.ID, authInfo.tokenID, s.nowUnix())
		seq, epoch := hub.nextSeqAndEpoch()
		if !emitResyncForURIs(uris, reason, epoch, seq) {
			return
		}
	}

	keepalive := time.NewTicker(s.goalSSEKeepaliveInterval())
	defer keepalive.Stop()

	for {
		// Priority checks: honor immediate close and resync signals ahead of buffered events.
		select {
		case <-st.closeCh:
			return
		case <-st.resyncCh:
			if handled, ok := handleStreamResync(); handled && !ok {
				return
			}
			continue
		case <-st.attachResyncCh:
			if !handleAttachResync() {
				return
			}
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return
		case <-s.stoppingDone():
			return
		case <-st.closeCh:
			return
		case <-st.resyncCh:
			if handled, ok := handleStreamResync(); handled && !ok {
				return
			}
		case <-st.attachResyncCh:
			if !handleAttachResync() {
				return
			}
		case item, ok := <-st.ch:
			if !ok {
				return
			}
			if !s.goalsServing() {
				return
			}
			ev := item.ev
			actor, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false)
			if err != nil {
				return
			}
			goalURI := goalResourceURI(ev.GoalID)
			g, err := s.S.Goal(ev.GoalID)
			if err != nil || !s.canViewGoal(ctx, actor, g) {
				if item.hasGoal {
					_ = s.S.DeleteGoalMCPSubscription(ctx, sess.ID, goalURI)
				}
				continue
			}
			meta := map[string]any{
				"epoch":   cmp.Or(ev.Epoch, hub.epoch()),
				"goal_id": ev.GoalID,
				"seq":     ev.Seq,
				"type":    ev.Type,
				"state":   string(ev.State),
			}
			if item.hasGoal {
				if !writeMCPNotification(goalURI, meta) {
					return
				}
			}
			if item.hasList {
				if !writeMCPNotification(goalListResourceURI, meta) {
					return
				}
			}
		case <-keepalive.C:
			if !s.goalsServing() {
				return
			}
			if _, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false); err != nil {
				return
			}
			nowUnix := s.nowUnix()
			curSess, err := s.S.GoalMCPSession(ctx, sess.ID)
			if err != nil || curSess.TokenID != authInfo.tokenID || curSess.ExpiresAt <= nowUnix {
				return
			}
			_ = s.S.TouchGoalMCPSession(ctx, sess.ID, nowUnix,
				int64(goalMCPSessionTimeout/time.Second),
				int64(goalMCPSessionTouchMinGap/time.Second))
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// --- goal_events MCP Tool (long-poll fallback) ---------------------------------------

type mcpGoalEventsIn struct {
	GoalID      int64  `json:"goal_id,omitempty" jsonschema:"optional numeric goal ID to filter events; omit for all visible goals"`
	SinceSeq    int64  `json:"since_seq,omitempty" jsonschema:"return events with seq greater than this cursor (0 for buffered recent events)"`
	Epoch       string `json:"epoch,omitempty" jsonschema:"optional server boot epoch from a prior goal_events response to detect restarts or peer switches"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"optional long-poll wait in seconds (0-25, default 0) when no new events are immediately available"`
}

func (s *Server) registerGoalEventsTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "goal_events",
		Description: "Fetch or long-poll (up to 25s) structured goal state transition events since a sequence cursor. Starts no turn and never wakes a model.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpGoalEventsIn) (*mcp.CallToolResult, any, error) {
		if !s.goalsServing() {
			return refuse("goals are disabled")
		}
		authInfo, ok := goalMCPAuthFromCtx(ctx)
		if !ok {
			return refuse("unauthenticated request")
		}
		actor, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false)
		if err != nil {
			return s.refuseGoalMCP("goal_events", err)
		}
		if in.GoalID < 0 {
			return refuse("goal_id must be a positive integer")
		}
		if in.SinceSeq < 0 {
			return refuse("since_seq must be >= 0")
		}
		waitSecs := min(max(in.WaitSeconds, 0), maxGoalEventsWaitSeconds)

		var targetGoal Goal
		if in.GoalID > 0 {
			g, err := s.S.Goal(in.GoalID)
			if err != nil {
				return s.refuseGoalMCP("goal_events", err)
			}
			if !s.canViewGoal(ctx, actor, g) {
				return s.refuseGoalMCP("goal_events", ErrNotFound)
			}
			targetGoal = g
		}

		hub := s.goalEvents()
		sub := hub.subscribeSSE(ctx, in.GoalID, in.Epoch, in.SinceSeq, true)
		defer sub.unsub()

		resetResponse := func(reason, epoch string, curSeq int64) (*mcp.CallToolResult, any, error) {
			resp := map[string]any{
				"events":       []GoalEvent{},
				"epoch":        epoch,
				"current_seq":  curSeq,
				"next_seq":     curSeq,
				"reset":        true,
				"reset_reason": reason,
			}
			if in.GoalID > 0 {
				if detail, derr := s.GoalStatus(ctx, actor, in.GoalID); derr == nil {
					resp["snapshot"] = s.goalMCPDetailPayload(in.GoalID, detail)
				}
			}
			return goalJSONResult(resp)
		}

		if sub.reset {
			return resetResponse(sub.resetReason, sub.epoch, sub.currentSeq)
		}
		// When this call lazily attached (or failed to confirm) Postgres LISTEN, sibling
		// processes may have committed transitions missing from this process's ring.
		// Only skip reset when goal_id > 0 && since_seq == 0 && ringEmpty, where we
		// directly read and seed the committed DB snapshot below.
		if sub.listenerAttached && !(in.GoalID > 0 && in.SinceSeq == 0 && sub.ringEmpty) {
			return resetResponse("listener_attached", sub.epoch, sub.currentSeq)
		}

		filterEvent := func(curActor GoalActor, ev GoalEvent) (GoalEvent, bool) {
			g, gerr := s.S.Goal(ev.GoalID)
			if gerr != nil || !s.canViewGoal(ctx, curActor, g) {
				return GoalEvent{}, false
			}
			ev.Summary = s.sanitizeGoalEventSummary(g.Coworker, ev.Summary)
			ev.URL = cmp.Or(ev.URL, s.goalURL(ev.GoalID))
			ev.Epoch = cmp.Or(ev.Epoch, sub.epoch)
			return ev, true
		}

		replay := sub.replay
		curSeq := sub.currentSeq
		// If a specific goal transitioned before this process started listening (ring
		// buffer empty and since_seq == 0), synthesize its current committed state.
		if in.GoalID > 0 && in.SinceSeq == 0 && sub.ringEmpty {
			if gFresh, gerr := s.S.Goal(in.GoalID); gerr == nil && s.canViewGoal(ctx, actor, gFresh) {
				targetGoal = gFresh
				replay, curSeq = hub.seedCommittedEvent(s.committedGoalSnapshotEvent(targetGoal))
			}
		}

		out := make([]GoalEvent, 0, len(replay))
		nextSeq := in.SinceSeq
		for _, ev := range replay {
			if ev.Seq <= nextSeq {
				continue
			}
			if filtered, ok := filterEvent(actor, ev); ok {
				out = append(out, filtered)
				nextSeq = filtered.Seq
			}
		}
		if len(out) > 0 || waitSecs == 0 {
			return goalJSONResult(map[string]any{
				"events":      out,
				"epoch":       sub.epoch,
				"current_seq": max(curSeq, nextSeq),
				"next_seq":    nextSeq,
			})
		}

		pollCtx, cancelPoll := hub.trackTokenStream(ctx, authInfo.tokenID)
		defer cancelPoll()
		timer := time.NewTimer(time.Duration(waitSecs) * time.Second)
		defer timer.Stop()
		authTick := time.NewTicker(goalEventsAuthCheckEvery)
		defer authTick.Stop()

		handleLongPollResync := func() (*mcp.CallToolResult, any, error, bool) {
			reason, epoch, seq, ok := sub.consumeResync()
			if !ok {
				return nil, nil, nil, false
			}
			if !s.goalsServing() {
				res, extra, err := refuse("goals are disabled")
				return res, extra, err, true
			}
			curActor, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false)
			if err != nil {
				res, extra, rerr := s.refuseGoalMCP("goal_events", err)
				return res, extra, rerr, true
			}
			actor = curActor
			res, extra, rerr := resetResponse(reason, epoch, seq)
			return res, extra, rerr, true
		}

		for {
			select {
			case <-sub.resyncCh:
				if res, extra, err, handled := handleLongPollResync(); handled {
					return res, extra, err
				}
			default:
			}
			select {
			case <-pollCtx.Done():
				if ctx.Err() == nil && s.stopping != nil && s.stopping.Err() == nil {
					if _, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false); err != nil {
						return s.refuseGoalMCP("goal_events", err)
					}
				}
				return goalJSONResult(map[string]any{
					"events":      []GoalEvent{},
					"epoch":       sub.epoch,
					"current_seq": max(curSeq, nextSeq),
					"next_seq":    nextSeq,
				})
			case <-timer.C:
				return goalJSONResult(map[string]any{
					"events":      []GoalEvent{},
					"epoch":       sub.epoch,
					"current_seq": max(curSeq, nextSeq),
					"next_seq":    nextSeq,
				})
			case <-authTick.C:
				if !s.goalsServing() {
					return refuse("goals are disabled")
				}
				if _, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false); err != nil {
					return s.refuseGoalMCP("goal_events", err)
				}
			case <-sub.resyncCh:
				if res, extra, err, handled := handleLongPollResync(); handled {
					return res, extra, err
				}
			case ev, ok := <-sub.ch:
				if !ok {
					return goalJSONResult(map[string]any{
						"events":      []GoalEvent{},
						"epoch":       sub.epoch,
						"current_seq": max(curSeq, nextSeq),
						"next_seq":    nextSeq,
					})
				}
				if !s.goalsServing() {
					return refuse("goals are disabled")
				}
				curActor, _, err := s.verifyAccessTokenHash(ctx, authInfo.tokenHash, false)
				if err != nil {
					return s.refuseGoalMCP("goal_events", err)
				}
				actor = curActor
				if ev.Type == GoalEventResync {
					return resetResponse("notifier_reconnected", cmp.Or(ev.Epoch, sub.epoch), ev.Seq)
				}
				if ev.Seq <= nextSeq {
					continue
				}
				filtered, ok := filterEvent(actor, ev)
				if !ok {
					continue
				}
				out = append(out, filtered)
				nextSeq = filtered.Seq
				// Drain any additional immediately available visible events.
				for drain := true; drain && len(out) < goalEventRingPerGoal; {
					select {
					case <-sub.resyncCh:
						if res, extra, err, handled := handleLongPollResync(); handled {
							return res, extra, err
						}
					case ev2, ok2 := <-sub.ch:
						if !ok2 {
							drain = false
							break
						}
						if ev2.Type == GoalEventResync || ev2.Seq <= nextSeq {
							continue
						}
						if f2, ok := filterEvent(actor, ev2); ok {
							out = append(out, f2)
							nextSeq = f2.Seq
						}
					default:
						drain = false
					}
				}
				return goalJSONResult(map[string]any{
					"events":      out,
					"epoch":       sub.epoch,
					"current_seq": max(curSeq, nextSeq),
					"next_seq":    nextSeq,
				})
			}
		}
	})
}

// --- GET /api/goals/events (Authenticated SSE Endpoint) ------------------------------

func (s *Server) goalSSEKeepaliveInterval() time.Duration {
	if s != nil && s.goalSSEKeepalive > 0 {
		return s.goalSSEKeepalive
	}
	return defaultGoalSSEKeepalive
}

// handleGoalEvents serves GET /api/goals/events as text/event-stream, accepting either a
// verified dashboard session or a personal Bearer tat_ access token (never a per-run /mcp
// token). Returns 404 when TAHOMA_GOALS_ENABLED=false.
func (s *Server) handleGoalEvents(w http.ResponseWriter, r *http.Request) {
	nw := &noStoreWriter{ResponseWriter: w}
	nw.Header().Set("Cache-Control", "no-store")
	if !s.goalsServing() {
		http.NotFound(nw, r)
		return
	}
	if r.Method != http.MethodGet {
		nw.Header().Set("Allow", "GET")
		http.Error(nw, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !validLookupQuery(r) {
		fail(nw, http.StatusBadRequest, "invalid lookup parameter")
		return
	}

	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		tok, ok := bearerToken(r)
		if !ok || !isAccessToken(tok) {
			http.Error(nw, "invalid or missing access token", http.StatusUnauthorized)
			return
		}
		actor, rec, err := s.VerifyAccessToken(r.Context(), tok)
		if err != nil {
			msg := "invalid or expired access token"
			if pub, ok := publicMessage(err); ok {
				msg = pub
			}
			http.Error(nw, msg, http.StatusUnauthorized)
			return
		}
		hub := s.goalEvents()
		release, ok := hub.acquireStream(rec.ID)
		if !ok {
			http.Error(nw, "too many concurrent event streams for this access token", http.StatusTooManyRequests)
			return
		}
		defer release()
		streamCtx, cancelStream := hub.trackTokenStream(r.Context(), rec.ID)
		defer cancelStream()
		s.serveGoalEventsSSE(nw, r.WithContext(streamCtx), actor, HashToken(tok), "", 0)
		return
	}

	s.auth(http.HandlerFunc(s.apiGoalEventsDashboard)).ServeHTTP(nw, r)
}

func (s *Server) apiGoalEventsDashboard(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	actor := s.GoalActorFromRequest(r)
	hub := s.goalEvents()
	release, ok := hub.acquireActorStream(actor.Actor)
	if !ok {
		http.Error(w, "too many concurrent event streams for this user", http.StatusTooManyRequests)
		return
	}
	defer release()
	var oidcSID string
	var oidcExp int64
	if meta, ok := oidcSessionMetaFrom(r.Context()); ok {
		oidcSID, oidcExp = meta.id, meta.exp
	}
	s.serveGoalEventsSSE(w, r, actor, "", oidcSID, oidcExp)
}

func (s *Server) serveGoalEventsSSE(w http.ResponseWriter, r *http.Request, actor GoalActor, tokenHash, oidcSID string, oidcExp int64) {
	ctx := r.Context()

	var goalID int64
	if raw := strings.TrimSpace(r.URL.Query().Get("goal_id")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			fail(w, http.StatusBadRequest, "invalid goal_id")
			return
		}
		g, err := s.S.Goal(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			s.apiError(w, r, err)
			return
		}
		if !s.canViewGoal(ctx, actor, g) {
			http.NotFound(w, r)
			return
		}
		goalID = id
	}

	var sinceSeq int64
	hasSince := false
	reqEpoch := strings.TrimSpace(r.URL.Query().Get("epoch"))
	if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			fail(w, http.StatusBadRequest, "invalid since cursor")
			return
		}
		sinceSeq = v
		hasSince = true
	}
	if lastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lastID != "" {
		if le, lv, ok := parseGoalEventCursor(lastID); ok {
			if !hasSince || lv > sinceSeq || (reqEpoch == "" && le != "") {
				sinceSeq = lv
				if le != "" {
					reqEpoch = le
				}
				hasSince = true
			}
		}
	}

	fl, ok := w.(http.Flusher)
	if !ok {
		s.apiError(w, r, errors.New("streaming unsupported"))
		return
	}

	hub := s.goalEvents()
	sub := hub.subscribeSSE(ctx, goalID, reqEpoch, sinceSeq, hasSince)
	defer sub.unsub()

	clearWriteDeadline(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
		return
	}
	fl.Flush()

	lastSent := sinceSeq
	if !hasSince || sub.reset {
		lastSent = sub.currentSeq
	}
	reverifyAuth := func() bool {
		if !s.goalsServing() {
			return false
		}
		if tokenHash != "" {
			curActor, _, err := s.verifyAccessTokenHash(ctx, tokenHash, false)
			if err != nil {
				return false
			}
			actor = curActor
			return true
		}
		if actor.AuthMode == "alb" {
			if _, err := s.cachedAlbUser(r); err != nil {
				return false
			}
		}
		if oidcSID != "" && !s.oidcSessionActive(ctx, oidcSID, oidcExp) {
			return false
		}
		return true
	}

	emitResync := func(reason, epoch string, seq int64, advanceLastSent bool) bool {
		if !reverifyAuth() {
			return false
		}
		payload := map[string]any{
			"type":        GoalEventResync,
			"reason":      reason,
			"epoch":       epoch,
			"current_seq": seq,
		}
		if goalID > 0 {
			payload["goal_id"] = goalID
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", formatGoalEventID(epoch, seq), GoalEventResync, data); err != nil {
			return false
		}
		fl.Flush()
		if advanceLastSent && seq > lastSent {
			lastSent = seq
		}
		return true
	}

	emit := func(ev GoalEvent) bool {
		if ev.Type == GoalEventResync {
			return emitResync("notifier_reconnected", cmp.Or(ev.Epoch, sub.epoch), ev.Seq, true)
		}
		if ev.Seq <= lastSent {
			return true
		}
		if !reverifyAuth() {
			return false
		}
		g, err := s.S.Goal(ev.GoalID)
		if err != nil {
			return true
		}
		if !s.canViewGoal(ctx, actor, g) {
			if goalID > 0 && ev.GoalID == goalID {
				return false
			}
			return true
		}
		ev.Summary = s.sanitizeGoalEventSummary(g.Coworker, ev.Summary)
		ev.URL = cmp.Or(ev.URL, s.goalURL(ev.GoalID))
		ev.Epoch = cmp.Or(ev.Epoch, sub.epoch)
		evType := strings.ReplaceAll(strings.ReplaceAll(ev.Type, "\r", ""), "\n", "")
		if evType == "" {
			evType = "message"
		}
		data, err := json.Marshal(ev)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", formatGoalEventID(ev.Epoch, ev.Seq), evType, data); err != nil {
			return false
		}
		fl.Flush()
		lastSent = ev.Seq
		return true
	}

	if sub.reset {
		if !emitResync(sub.resetReason, sub.epoch, sub.currentSeq, true) {
			return
		}
	} else {
		if sub.listenerAttached {
			if !emitResync("listener_attached", sub.epoch, sub.currentSeq, false) {
				return
			}
		}
		replay := sub.replay
		if goalID > 0 && hasSince && sinceSeq == 0 && sub.ringEmpty {
			if gFresh, gerr := s.S.Goal(goalID); gerr == nil && s.canViewGoal(ctx, actor, gFresh) {
				replay, _ = hub.seedCommittedEvent(s.committedGoalSnapshotEvent(gFresh))
			}
		}
		for _, ev := range replay {
			if !emit(ev) {
				return
			}
		}
	}

	keepalive := time.NewTicker(s.goalSSEKeepaliveInterval())
	defer keepalive.Stop()

	for {
		// Priority check: deliver resync signals ahead of any buffered stale events.
		select {
		case <-sub.resyncCh:
			if reason, epoch, seq, ok := sub.consumeResync(); ok {
				if !emitResync(reason, epoch, seq, true) {
					return
				}
			}
			continue
		default:
		}
		select {
		case <-ctx.Done():
			return
		case <-s.stoppingDone():
			return
		case <-sub.resyncCh:
			if reason, epoch, seq, ok := sub.consumeResync(); ok {
				if !emitResync(reason, epoch, seq, true) {
					return
				}
			}
		case ev, ok := <-sub.ch:
			if !ok {
				return
			}
			if !emit(ev) {
				return
			}
		case <-keepalive.C:
			if !reverifyAuth() {
				return
			}
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}
