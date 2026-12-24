package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/harness"
)

const (
	stageMaxEvents       = 15
	stageFetchEvents     = 20
	stageEventSummaryMax = 140
	stageRecentWindow    = 15 * time.Minute
	stageMaxHandoffs     = 20
	stageMaxServices     = 30
)

type stageResponse struct {
	Coworkers []stageCoworker `json:"coworkers"`
	Groups    []stageGroup    `json:"groups"`
	Handoffs  []stageHandoff  `json:"handoffs"`
	Services  []stageService  `json:"services"`
	Voice     bool            `json:"voice"`
	AssetsURL string          `json:"assets_url"`
	Auth      string          `json:"auth,omitempty"`
	Version   string          `json:"version,omitempty"`
	Tag       string          `json:"tag,omitempty"`
	Commit    string          `json:"commit,omitempty"`
	Me        stageMe         `json:"me"`
}

type stageMe struct {
	Email   string `json:"email"`
	Name    string `json:"name"`
	Picture string `json:"picture"`
}

type stageGroup struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type stageHandoff struct {
	ID             int64  `json:"id"`
	From           string `json:"from"`
	To             string `json:"to"`
	Title          string `json:"title"`
	State          string `json:"state"`
	Kind           string `json:"kind,omitempty"`
	ConversationID int64  `json:"conversation_id"`
	UpdatedAt      int64  `json:"updated_at"`
}

type stageService struct {
	Coworker string `json:"coworker"`
	Service  string `json:"service"`
	At       int64  `json:"at"`
}

type stageEvent struct {
	Kind    string `json:"kind"`
	Tool    string `json:"tool"`
	Summary string `json:"summary"`
	At      int64  `json:"at"`
}

type stageStatusStop struct {
	Title string `json:"title"`
	Sub   string `json:"sub"`
	State string `json:"state"`
}

type stageStatusCard struct {
	ConversationID int64             `json:"conversation_id"`
	Title          string            `json:"title"`
	Light          string            `json:"light"`
	Headline       string            `json:"headline"`
	Needs          string            `json:"needs"`
	Next           string            `json:"next"`
	Who            string            `json:"who"`
	Stops          []stageStatusStop `json:"stops"`
	Since          int64             `json:"since"`
	UpdatedAt      int64             `json:"updated_at"`
	InSlack        bool              `json:"in_slack"`
	SlackWhere     string            `json:"slack_where"`
	SlackLink      string            `json:"slack_link"`
}

type stageCoworker struct {
	ID             string           `json:"id"`
	Name           string           `json:"name"`
	Picture        string           `json:"picture"`
	State          string           `json:"state"`
	Group          int64            `json:"group"`
	Harness        string           `json:"harness"`
	Sandbox        string           `json:"sandbox"`
	Model          string           `json:"model"`
	Running        int              `json:"running"`
	Queued         int              `json:"queued"`
	Runs24h        int              `json:"runs_24h"`
	Cost24h        float64          `json:"cost_24h"`
	LastActive     int64            `json:"last_active"`
	Doing          string           `json:"doing"`
	Activity       string           `json:"activity"`
	ActivityKind   string           `json:"activity_kind"`
	ConversationID int64            `json:"conversation_id"`
	RecentEvents   []stageEvent     `json:"recent_events"`
	StatusCard     *stageStatusCard `json:"status_card"`
	Place          string           `json:"place"`
	Avatar         string           `json:"avatar"`
}

// apiStage returns the live snapshot for the 3D Studio view: coworkers with live tool
// activity, masked recent run events, active status cards, recent peer handoffs, and
// recent service calls.
func (s *Server) apiStage(w http.ResponseWriter, r *http.Request) {
	nowT := s.now()
	day := nowT.Add(-24 * time.Hour).Unix()
	recentCutoff := nowT.Add(-stageRecentWindow).Unix()
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())

	rows, err := s.S.DB.Query(`SELECT c.id, c.name, c.paused_at != 0,
		coalesce(vc.cfg->>'harness', ''),
		coalesce(vc.cfg->>'sandbox', ''),
		coalesce(nullif(vc.cfg->>'model', ''), c.turn_model),
		coalesce(vc.cfg->>'place', ''),
		coalesce(vc.cfg->>'avatar', ''),
		coalesce(a.running, 0), coalesce(a.queued, 0), coalesce(a.runs, 0),
		coalesce(a.cost, 0), greatest(coalesce(q.at, 0), coalesce(f.at, 0)),
		coalesce(p.v, ''),
		coalesce(c.group_id, 0),
		coalesce(lr.id, 0),
		coalesce(lr.conversation, 0),
		coalesce(lr.state, ''),
		coalesce(lr.attempts, 0),
		coalesce(lr.launch_attempt, 0),
		coalesce(lr.created_at, 0),
		coalesce(lr.started_at, 0),
		coalesce(lr.title, ''),
		coalesce(lr.conv_kind, ''),
		coalesce(lr.asker, '')
		FROM coworkers c
		LEFT JOIN revisions v ON v.coworker = c.id AND v.n = c.revision
		LEFT JOIN LATERAL (SELECT tahoma_config_jsonb_lenient(v.config) AS cfg) vc ON true
		LEFT JOIN kv p ON p.k = 'slack.picture.' || c.slack_bot_user
		LEFT JOIN (SELECT coworker,
			count(*) FILTER (WHERE state = 'running') AS running,
			count(*) FILTER (WHERE state = 'queued') AS queued,
			count(*) FILTER (WHERE created_at > ?) AS runs,
			sum(cost_usd) FILTER (WHERE created_at > ?) AS cost
			FROM runs WHERE created_at > ? OR state IN ('queued', 'running') GROUP BY coworker) a ON a.coworker = c.id
		LEFT JOIN LATERAL (SELECT created_at AS at FROM runs WHERE coworker = c.id ORDER BY id DESC LIMIT 1) q ON true
		LEFT JOIN LATERAL (SELECT ended_at AS at FROM runs WHERE coworker = c.id ORDER BY ended_at DESC LIMIT 1) f ON true
		LEFT JOIN LATERAL (
			SELECT r.id, r.conversation, r.state, r.attempts, r.launch_attempt, r.created_at, r.started_at,
				coalesce(cv.title, '') AS title,
				coalesce(cv.kind, '') AS conv_kind,
				coalesce(
					(SELECT p.coworker FROM delegations d JOIN runs p ON p.id = d.parent_run WHERE d.conversation = r.conversation ORDER BY d.id DESC LIMIT 1),
					CASE WHEN r.trigger_kind = 'peer' THEN r.trigger_user ELSE '' END
				) AS asker
			FROM runs r
			LEFT JOIN conversations cv ON cv.id = r.conversation
			WHERE r.coworker = c.id
			ORDER BY (r.state = 'running') DESC, (r.state = 'queued') DESC, r.id DESC
			LIMIT 1
		) lr ON true
		WHERE c.kind = 'permanent' AND c.archived_at = 0
		ORDER BY c.created_at, c.id`, day, day, day)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer rows.Close()

	type cwRun struct {
		run      Run
		title    string
		convKind string
		asker    string
	}
	coworkers := []stageCoworker{}
	latestRuns := make(map[string]cwRun)
	var runIDs []int64

	for rows.Next() {
		var cw stageCoworker
		var paused bool
		var lr Run
		var title, convKind, asker string
		if err := rows.Scan(&cw.ID, &cw.Name, &paused,
			&cw.Harness, &cw.Sandbox, &cw.Model, &cw.Place, &cw.Avatar,
			&cw.Running, &cw.Queued, &cw.Runs24h, &cw.Cost24h, &cw.LastActive,
			&cw.Picture, &cw.Group,
			&lr.ID, &lr.Conversation, &lr.State, &lr.Attempts, &lr.LaunchAttempt,
			&lr.CreatedAt, &lr.StartedAt, &title, &convKind, &asker); err != nil {
			s.apiError(w, r, err)
			return
		}
		cw.State = coworkerState(paused, cw.Running, cw.Queued)
		cw.ConversationID = lr.Conversation
		cw.RecentEvents = []stageEvent{}
		coworkers = append(coworkers, cw)
		if lr.ID > 0 {
			lr.Coworker = cw.ID
			latestRuns[cw.ID] = cwRun{run: lr, title: title, convKind: convKind, asker: asker}
		}
	}
	if err := rows.Err(); err != nil {
		s.apiError(w, r, err)
		return
	}

	hiddenRuns := map[string]bool{}
	for i := range coworkers {
		info, hasRun := latestRuns[coworkers[i].ID]
		if !hasRun || info.run.ID == 0 {
			continue
		}
		if scoped && info.run.Conversation != 0 && !scope.canViewConversationID(r.Context(), info.run.Conversation) {
			hiddenRuns[coworkers[i].ID] = true
			coworkers[i].ConversationID = 0
			continue
		}
		runIDs = append(runIDs, info.run.ID)
	}

	rawGroups, err := s.S.Groups()
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	groups := make([]stageGroup, 0, len(rawGroups))
	for _, g := range rawGroups {
		groups = append(groups, stageGroup{ID: g.ID, Name: g.Name})
	}

	// Lazy per-coworker secret scanners (read once per coworker when needed).
	baseScanners := map[string]*scanner{}
	baseScanner := func(coworker string) *scanner {
		sc, ok := baseScanners[coworker]
		if !ok {
			sc = newScanner(s.injectedSecrets(coworker))
			baseScanners[coworker] = sc
		}
		return sc
	}
	type scannerKey struct {
		coworker, extra string
		runID           int64
	}
	scanners := map[scannerKey]*scanner{}
	scannerFor := func(coworker string, runID int64, extra ...string) (*scanner, error) {
		k := scannerKey{coworker: coworker, extra: strings.Join(extra, "\x00"), runID: runID}
		if cached, ok := scanners[k]; ok {
			return cached, nil
		}
		base := baseScanner(coworker)
		var issued map[string]string
		if runID > 0 {
			var err error
			issued, err = s.issuedToChecked(runID)
			if err != nil {
				return nil, err
			}
		}
		var extras []*scanner
		for _, other := range extra {
			if other != "" && other != coworker {
				extras = append(extras, baseScanner(other))
			}
		}
		if len(issued) == 0 && len(extras) == 0 {
			scanners[k] = base
			return base, nil
		}
		combined := newScanner(nil)
		for v, name := range base.values {
			combined.values[v] = name
		}
		for _, esc := range extras {
			for v, name := range esc.values {
				combined.values[v] = name
			}
		}
		for v, name := range issued {
			combined.add(name, v)
		}
		scanners[k] = combined
		return combined, nil
	}

	// Status cards: top card per coworker by urgency (stuck > waiting > moving), newest first,
	// without StatusBoard's global per-light cap so busy coworkers never hide another's waiting card.
	board, err := s.stageStatusCards(r.Context(), nowT.Add(-statusBoardAge).Unix(), scope, scoped)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	askTargets := map[int64][]*string{}
	convRun := map[int64]int64{}
	for i := range board {
		if board[i].Kind == ConvAsk && board[i].Title != "" {
			askTargets[board[i].ID] = append(askTargets[board[i].ID], &board[i].Title)
		}
	}
	for i := range coworkers {
		if hiddenRuns[coworkers[i].ID] {
			continue
		}
		if coworkers[i].State == "running" || coworkers[i].State == "queued" {
			if info, ok := latestRuns[coworkers[i].ID]; ok && info.convKind == ConvAsk && info.title != "" {
				coworkers[i].Doing = info.title
				askTargets[info.run.Conversation] = append(askTargets[info.run.Conversation], &coworkers[i].Doing)
				convRun[info.run.Conversation] = info.run.ID
			}
		}
	}
	if _, err := s.maskAskConvTitlesWith(r.Context(), askTargets, func(convID int64, targetCW, asker string) (*scanner, error) {
		return scannerFor(targetCW, convRun[convID], asker)
	}); err != nil {
		s.apiError(w, r, err)
		return
	}
	team := s.S.KV("slack.team")
	cardsByCoworker := map[string]*stageStatusCard{}
	for _, b := range board {
		if _, seen := cardsByCoworker[b.Coworker]; seen {
			continue
		}
		stops := make([]stageStatusStop, 0, len(b.Status.Stops))
		for _, st := range b.Status.Stops {
			stops = append(stops, stageStatusStop{
				Title: st.Title,
				Sub:   st.Sub,
				State: st.State,
			})
		}
		title := b.Title
		if title != "" {
			sc, err := scannerFor(b.Coworker, 0)
			if err != nil {
				s.apiError(w, r, err)
				return
			}
			title, _ = sc.maskText(title)
		}
		c := Conversation{Channel: b.Channel, Thread: b.Thread, Kind: b.Kind}
		cardsByCoworker[b.Coworker] = &stageStatusCard{
			ConversationID: b.ID,
			Title:          title,
			Light:          b.Status.Light,
			Headline:       b.Status.Headline,
			Needs:          b.Status.Needs,
			Next:           b.Status.Next,
			Who:            b.Status.Who,
			Stops:          stops,
			Since:          b.StatusSince,
			UpdatedAt:      b.StatusAt,
			InSlack:        c.SlackThread() != "",
			SlackWhere:     s.replyWhere(c),
			SlackLink:      slackThreadLink(team, c),
		}
	}

	// Recent events for all coworkers' active/latest runs in one query.
	rawEventsByRun, err := s.stageRawEvents(runIDs)
	if err != nil {
		s.apiError(w, r, err)
		return
	}

	for i := range coworkers {
		cw := &coworkers[i]
		cw.StatusCard = cardsByCoworker[cw.ID]
		if hiddenRuns[cw.ID] {
			switch cw.State {
			case "paused", "idle":
				cw.Activity, cw.ActivityKind = "", "idle"
			case "queued":
				cw.Activity, cw.ActivityKind = "Waiting to start", "waiting"
			default:
				cw.Activity, cw.ActivityKind = "Thinking", "thinking"
			}
			continue
		}
		info, hasRun := latestRuns[cw.ID]
		activity, kind := s.liveActivity(cw.State, info.run)
		cw.Activity = activity
		cw.ActivityKind = kind

		if cw.State == "running" || cw.State == "queued" {
			if title := cmp.Or(cw.Doing, info.title); title != "" {
				sc, err := scannerFor(cw.ID, info.run.ID, info.asker)
				if err != nil {
					s.apiError(w, r, err)
					return
				}
				cw.Doing, _ = sc.maskText(title)
			}
		}
		if cw.Activity != "" {
			sc, err := scannerFor(cw.ID, info.run.ID, info.asker)
			if err != nil {
				s.apiError(w, r, err)
				return
			}
			cw.Activity, _ = sc.maskText(cw.Activity)
		}
		if hasRun {
			if evRows := rawEventsByRun[info.run.ID]; len(evRows) > 0 {
				sc, err := scannerFor(cw.ID, info.run.ID, info.asker)
				if err != nil {
					s.apiError(w, r, err)
					return
				}
				cw.RecentEvents = formatStageEvents(evRows, sc)
			}
		}
	}

	handoffs, err := s.stageHandoffs(r.Context(), recentCutoff, func(from, to string, runID int64) (*scanner, error) {
		return scannerFor(from, runID, to)
	}, scope, scoped)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	services, err := s.stageServices(recentCutoff)
	if err != nil {
		s.apiError(w, r, err)
		return
	}

	me, _ := signedIn(r)
	writeJSON(w, stageResponse{
		Coworkers: coworkers,
		Groups:    groups,
		Handoffs:  handoffs,
		Services:  services,
		Voice:     s.Set.OpenAIKey != "",
		AssetsURL: cmp.Or(strings.TrimRight(s.Set.StudioAssetsURL, "/"), "/studio-assets"),
		Auth:      s.Set.AuthMode(),
		Version:   s.BuildVersion(),
		Tag:       s.BuildTag(),
		Commit:    s.BuildCommit(),
		Me: stageMe{
			Email:   me.Email,
			Name:    me.Name,
			Picture: me.Picture,
		},
	})
}

type stageRawEvent struct {
	Kind string
	Data string
	AtMs int64
}

func (s *Server) stageRawEvents(runIDs []int64) (map[int64][]stageRawEvent, error) {
	out := map[int64][]stageRawEvent{}
	if len(runIDs) == 0 {
		return out, nil
	}
	rows, err := s.S.DB.Query(`SELECT e.run, e.kind, e.data, e.at
		FROM unnest(?::bigint[]) AS r(id)
		CROSS JOIN LATERAL (
			SELECT run, id, kind, data, at
			FROM events
			WHERE run = r.id
			ORDER BY id DESC
			LIMIT ?
		) e
		ORDER BY e.run, e.id ASC`, runIDs, stageFetchEvents)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var runID int64
		var ev stageRawEvent
		if err := rows.Scan(&runID, &ev.Kind, &ev.Data, &ev.AtMs); err != nil {
			return nil, err
		}
		out[runID] = append(out[runID], ev)
	}
	return out, rows.Err()
}

func formatStageEvents(raws []stageRawEvent, sc *scanner) []stageEvent {
	toolByID := map[string]string{}
	out := make([]stageEvent, 0, len(raws))
	for _, r := range raws {
		var ev harness.Event
		_ = json.Unmarshal([]byte(r.Data), &ev)
		kind := cmp.Or(r.Kind, ev.Kind)
		switch kind {
		case harness.KindToolCall, harness.KindToolResult, harness.KindText, harness.KindStatus, harness.KindResult, harness.KindError:
		default:
			continue
		}
		if kind == harness.KindStatus && ev.Quiet {
			continue
		}
		tool := ev.Tool
		if kind == harness.KindToolCall && ev.ToolID != "" && tool != "" {
			toolByID[ev.ToolID] = tool
		} else if kind == harness.KindToolResult && tool == "" && ev.ToolID != "" {
			tool = toolByID[ev.ToolID]
		}
		summary := summarizeStageEvent(kind, ev, tool, sc)
		out = append(out, stageEvent{
			Kind:    kind,
			Tool:    tool,
			Summary: summary,
			At:      r.AtMs / 1000,
		})
	}
	if len(out) > stageMaxEvents {
		out = out[len(out)-stageMaxEvents:]
	}
	return out
}

func summarizeStageEvent(kind string, ev harness.Event, tool string, sc *scanner) string {
	var raw string
	switch kind {
	case harness.KindToolCall:
		raw = toolCallSummary(tool, ev.Input)
	case harness.KindToolResult:
		raw = ev.Text
		if strings.TrimSpace(raw) == "" && ev.IsError {
			raw = "error"
		}
	case harness.KindError:
		raw = cmp.Or(ev.Text, ev.ErrorKind)
	default:
		raw = ev.Text
	}
	return maskAndTruncate(sc, raw, stageEventSummaryMax)
}

func toolCallSummary(tool, input string) string {
	trimmed := strings.TrimSpace(input)
	if trimmed != "" && trimmed != "{}" {
		var fields map[string]any
		if json.Unmarshal([]byte(trimmed), &fields) == nil {
			str := func(keys ...string) string {
				for _, k := range keys {
					if v, ok := fields[k].(string); ok && strings.TrimSpace(v) != "" {
						return v
					}
				}
				return ""
			}
			if cmd := str("command", "cmd"); cmd != "" {
				return cmd
			}
			if fp := str("file_path", "path"); fp != "" {
				if pat := str("pattern"); pat != "" {
					return pat + " in " + fp
				}
				return fp
			}
			if pat := str("pattern", "query", "url"); pat != "" {
				return pat
			}
			if q := str("question"); q != "" {
				if target := str("name", "coworker", "to"); target != "" {
					return target + ": " + q
				}
				return q
			}
			if hl := str("headline"); hl != "" {
				if light := str("light"); light != "" {
					return light + ": " + hl
				}
				return hl
			}
			if msg := str("message", "text", "description", "prompt"); msg != "" {
				return msg
			}
		}
		return trimmed
	}
	if tool != "" {
		return slackActivity(tool, input)
	}
	return ""
}

// maskAndTruncate masks secrets in text before collapsing whitespace and truncating to
// about limit bytes, using the same split-secret-safe prefix check as scanner.preview.
func maskAndTruncate(sc *scanner, text string, limit int) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	reach := 256
	if sc != nil {
		for v := range sc.values {
			reach = max(reach, len(v))
		}
	}
	stretch, _ := sc.maskText(headBytes(text, limit+reach))
	head := headBytes(text, limit)
	if head == text {
		out := strings.Join(strings.Fields(stretch), " ")
		if len(out) > limit+32 {
			return headBytes(out, limit) + "…"
		}
		return out
	}
	cut, _ := sc.maskText(head)
	n := 0
	for n < len(cut) && n < len(stretch) && cut[n] == stretch[n] {
		n++
	}
	out := strings.Join(strings.Fields(headBytes(cut, n)), " ")
	if out == "" {
		out = strings.Join(strings.Fields(headBytes(stretch, limit)), " ")
	} else if len(out) > limit+32 {
		out = headBytes(out, limit)
	}
	return out + "…"
}

// liveActivity returns the coworker's human-readable live activity and semantic
// activity_kind, matching Server.doing's tool detection for running turns.
func (s *Server) liveActivity(state string, r Run) (activity, kind string) {
	switch state {
	case "paused", "idle":
		return "", "idle"
	case "queued":
		if r.Attempts == 0 {
			return "Waiting to start", "waiting"
		}
		return "Waiting to retry", "waiting"
	}
	if r.ID == 0 {
		return "Thinking", "thinking"
	}
	attempt := cmp.Or(r.LaunchAttempt, r.Attempts)
	q := `SELECT kind, coalesce(data::json->>'tool_id', ''), CASE WHEN kind = ? THEN data ELSE '' END
		FROM events WHERE run = ? AND attempt = ? AND kind IN (?, ?, ?) ORDER BY seq DESC LIMIT 50`
	args := []any{harness.KindToolCall, r.ID, attempt, harness.KindToolCall, harness.KindToolResult, harness.KindText}
	if attempt == 0 {
		q = `SELECT kind, coalesce(data::json->>'tool_id', ''), CASE WHEN kind = ? THEN data ELSE '' END
			FROM events WHERE run = ? AND kind IN (?, ?, ?) ORDER BY attempt DESC, seq DESC LIMIT 50`
		args = []any{harness.KindToolCall, r.ID, harness.KindToolCall, harness.KindToolResult, harness.KindText}
	}
	dbRows, err := s.S.DB.Query(q, args...)
	if err != nil {
		return "Thinking", "thinking"
	}
	defer dbRows.Close()

	answered, calls, running := map[string]bool{}, false, ""
	for dbRows.Next() {
		var evKind, id, data string
		if dbRows.Scan(&evKind, &id, &data) != nil {
			break
		}
		if evKind == harness.KindToolCall {
			calls = true
			if !answered[id] {
				running = data
			}
		} else if evKind == harness.KindToolResult && !calls {
			answered[id] = true
		} else {
			break
		}
	}
	if running == "" {
		return "Thinking", "thinking"
	}
	var ev harness.Event
	_ = json.Unmarshal([]byte(running), &ev)
	return slackActivity(ev.Tool, ev.Input), activityKind(state, ev.Tool)
}

// activityKind maps a coworker's state and active tool name to one of the studio's
// animation/activity categories.
func activityKind(state, tool string) string {
	switch state {
	case "paused", "idle":
		return "idle"
	case "queued":
		return "waiting"
	}
	if tool == "" {
		return "thinking"
	}
	lower := strings.ToLower(tool)
	base := lower
	if i := strings.LastIndex(base, "__"); i >= 0 {
		base = base[i+2:]
	} else if i := strings.LastIndex(base, "."); i >= 0 {
		base = base[i+1:]
	}
	switch base {
	case "ask_coworker":
		return "peer"
	case "bash", "shell", "terminal", "exec", "command":
		return "terminal"
	case "read", "edit", "write", "multiedit", "notebookedit":
		return "code"
	case "grep", "glob", "websearch", "webfetch":
		return "search"
	}
	if strings.HasPrefix(lower, "mcp__") || strings.Contains(lower, "__") || strings.Contains(lower, ".") {
		return "service"
	}
	return "thinking"
}

func (s *Server) stageHandoffs(ctx context.Context, since int64, scannerFor func(from, to string, runID int64) (*scanner, error), scope *viewerScope, scoped bool) ([]stageHandoff, error) {
	q := `SELECT id, from_cw, to_cw, title, state, kind, conv_id, updated_at, mask_run, prompt FROM (
			SELECT d.id AS id, p.coworker AS from_cw, c.coworker AS to_cw, c.title AS title,
				d.state AS state, 'delegation' AS kind, c.id AS conv_id, d.updated_at AS updated_at,
				coalesce(d.child_run, 0) AS mask_run,
				coalesce((SELECT r.prompt FROM runs r WHERE r.conversation = c.id AND r.trigger_kind = 'peer' ORDER BY r.id ASC LIMIT 1), '') AS prompt
			FROM delegations d
			JOIN runs p ON p.id = d.parent_run
			JOIN conversations c ON c.id = d.conversation
			WHERE d.state NOT IN ('returned', 'failed') OR d.updated_at >= ?
			UNION ALL
			SELECT -r.id AS id, r.trigger_user AS from_cw, r.coworker AS to_cw, c.title AS title,
				CASE r.state
					WHEN 'queued' THEN 'asked'
					WHEN 'running' THEN 'answering'
					WHEN 'succeeded' THEN 'returned'
					ELSE 'failed'
				END AS state,
				'mention' AS kind, c.id AS conv_id,
				greatest(r.created_at, r.started_at, r.ended_at, r.updated_at / 1000) AS updated_at,
				r.id AS mask_run,
				'' AS prompt
			FROM (
				SELECT DISTINCT ON (r.trigger_user, r.coworker, r.conversation)
					r.id, r.trigger_user, r.coworker, r.conversation, r.state,
					r.created_at, r.started_at, r.ended_at, r.updated_at
				FROM runs r
				JOIN coworkers src ON src.id = r.trigger_user AND src.kind = 'permanent' AND src.archived_at = 0
				WHERE r.trigger_kind = 'peer'
					AND r.trigger_user <> ''
					AND r.trigger_user <> r.coworker
					AND (r.state IN ('queued', 'running') OR greatest(r.created_at, r.started_at, r.ended_at, r.updated_at / 1000) >= ?)
					AND NOT EXISTS (SELECT 1 FROM delegations d WHERE d.conversation = r.conversation)
				ORDER BY r.trigger_user, r.coworker, r.conversation, r.id DESC
			) r
			JOIN conversations c ON c.id = r.conversation
		) h
		ORDER BY (state NOT IN ('returned', 'failed')) DESC, updated_at DESC, id DESC`
	args := []any{since, since}
	if !scoped {
		q += ` LIMIT ?`
		args = append(args, stageMaxHandoffs)
	}
	rows, err := s.S.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	type rawHandoff struct {
		h       stageHandoff
		maskRun int64
		prompt  string
	}
	var raw []rawHandoff
	for rows.Next() {
		var item rawHandoff
		if err := rows.Scan(&item.h.ID, &item.h.From, &item.h.To, &item.h.Title, &item.h.State, &item.h.Kind, &item.h.ConversationID, &item.h.UpdatedAt, &item.maskRun, &item.prompt); err != nil {
			rows.Close()
			return nil, err
		}
		raw = append(raw, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	out := []stageHandoff{}
	for _, item := range raw {
		h := item.h
		if scoped && !scope.canViewConversationID(ctx, h.ConversationID) {
			continue
		}
		if h.Title != "" {
			sc, err := scannerFor(h.From, h.To, item.maskRun)
			if err != nil {
				return nil, err
			}
			h.Title = maskAskTitle(sc, h.From, h.Title, item.prompt)
		}
		out = append(out, h)
		if len(out) >= stageMaxHandoffs {
			break
		}
	}
	return out, nil
}

func (s *Server) stageServices(since int64) ([]stageService, error) {
	rows, err := s.S.DB.Query(`SELECT coworker, substr(action, 6) AS service, at
		FROM audit
		WHERE at >= ? AND action LIKE 'call %'
		ORDER BY at DESC, id DESC
		LIMIT ?`, since, stageMaxServices)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []stageService{}
	for rows.Next() {
		var svc stageService
		if err := rows.Scan(&svc.Coworker, &svc.Service, &svc.At); err != nil {
			return nil, err
		}
		out = append(out, svc)
	}
	return out, rows.Err()
}

// stageStatusCards returns at most one status card per coworker: the most urgent
// (stuck > waiting > moving), newest first, with no global cross-coworker limit.
func (s *Server) stageStatusCards(ctx context.Context, since int64, scope *viewerScope, scoped bool) ([]StatusRow, error) {
	prefix := `SELECT DISTINCT ON (c.coworker) `
	if scoped {
		prefix = `SELECT `
	}
	rows, err := s.S.DB.Query(prefix+`c.id, c.coworker, w.name, c.title, c.status, c.status_at, c.status_since, c.channel, c.thread_ts, c.kind
		FROM conversations c JOIN coworkers w ON w.id = c.coworker
		CROSS JOIN LATERAL (SELECT CASE c.status->>'light' WHEN 'stuck' THEN 0 WHEN 'waiting' THEN 1 ELSE 2 END AS rank) l
		WHERE w.kind = 'permanent' AND w.archived_at = 0
			AND c.status IS NOT NULL AND (l.rank < 2
			OR c.status_at > ? AND coalesce(c.status->'stops'->-1->>'state', '') != 'done')
		ORDER BY c.coworker, l.rank, c.status_at DESC, c.id DESC`, since)
	if err != nil {
		return nil, err
	}
	var raw []StatusRow
	for rows.Next() {
		var x StatusRow
		var rawStatus sql.NullString
		if err := rows.Scan(&x.ID, &x.Coworker, &x.Name, &x.Title, &rawStatus, &x.StatusAt, &x.StatusSince, &x.Channel, &x.Thread, &x.Kind); err != nil {
			rows.Close()
			return nil, err
		}
		if st := parseStatus(rawStatus); st != nil {
			x.Status = *st
			raw = append(raw, x)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if !scoped {
		if raw == nil {
			return []StatusRow{}, nil
		}
		return raw, nil
	}
	out := []StatusRow{}
	seen := map[string]bool{}
	for _, x := range raw {
		if seen[x.Coworker] {
			continue
		}
		if !scope.canViewConversation(ctx, Conversation{
			ID:       x.ID,
			Coworker: x.Coworker,
			Channel:  x.Channel,
			Thread:   x.Thread,
			Kind:     x.Kind,
		}) {
			continue
		}
		seen[x.Coworker] = true
		out = append(out, x)
	}
	return out, nil
}

// studioAssetMIME returns the explicit Content-Type for the allowlisted 3D Studio asset
// extensions. Anything outside this allowlist (such as .html or .svg) is refused with 404
// so user-controlled or downloaded studio assets can never serve active content on the origin.
func studioAssetMIME(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".glb":
		return "model/gltf-binary"
	case ".gltf":
		return "model/gltf+json"
	case ".hdr", ".exr", ".bin":
		return "application/octet-stream"
	case ".ktx2":
		return "image/ktx2"
	case ".wasm":
		return "application/wasm"
	case ".json":
		return "application/json"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	}
	return ""
}

func (s *Server) handleStudioAssets(w http.ResponseWriter, r *http.Request) {
	fsys := s.studioAssetsFS()
	if fsys == nil {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/studio-assets/")
	if rel == "" || strings.HasSuffix(rel, "/") || !fs.ValidPath(rel) {
		http.NotFound(w, r)
		return
	}
	ct := studioAssetMIME(rel)
	if ct == "" {
		http.NotFound(w, r)
		return
	}
	info, err := fs.Stat(fsys, rel)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.StripPrefix("/studio-assets/", http.FileServerFS(fsys)).ServeHTTP(w, r)
}
