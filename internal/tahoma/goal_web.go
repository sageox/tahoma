package tahoma

import (
	"cmp"
	"net/http"
	"strconv"
	"strings"
)

func (s *Server) apiTokensList(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	tokens, err := s.ListAccessTokens(r.Context())
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{
		"mcp_url": strings.TrimRight(s.Set.PublicURL, "/") + "/mcp/goals",
		"tokens":  tokens,
	})
}

func (s *Server) apiTokenCreate(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	if !s.goalsCanStart() {
		fail(w, http.StatusForbidden, "creating access tokens is disabled while goals are draining")
		return
	}
	var in struct {
		Name          string `json:"name"`
		ExpiresInDays int    `json:"expires_in_days"`
	}
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	plain, rec, err := s.CreateAccessToken(r.Context(), s.GoalActorFromRequest(r), in.Name, in.ExpiresInDays)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{
		"token":  plain,
		"record": rec,
	})
}

func (s *Server) apiTokenRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	id := pathID(r)
	if id <= 0 {
		fail(w, http.StatusBadRequest, "invalid token id")
		return
	}
	if err := s.RevokeAccessToken(r.Context(), webActor(r), id); err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiGoalsList(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	actor := s.GoalActorFromRequest(r)
	q := r.URL.Query()
	f := GoalFilter{
		State:    strings.TrimSpace(q.Get("state")),
		Coworker: strings.TrimSpace(q.Get("coworker")),
		Query:    strings.TrimSpace(q.Get("q")),
		BeforeID: queryInt(r, "before"),
		Limit:    pageSize,
	}
	if mine := strings.ToLower(strings.TrimSpace(q.Get("mine"))); mine == "1" || mine == "true" {
		f.Owner = actor.Actor
	}
	res, err := s.ListGoals(r.Context(), actor, f)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, res)
}

func (s *Server) apiGoalCreate(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	if !s.goalsCanStart() {
		fail(w, http.StatusForbidden, "starting new goals is disabled while goals are draining")
		return
	}
	var in struct {
		StartGoalInput
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	in.RequestID = cmp.Or(strings.TrimSpace(in.RequestID), strings.TrimSpace(in.IdempotencyKey))
	actor := s.GoalActorFromRequest(r)
	g, _, err := s.StartGoal(r.Context(), actor, in.StartGoalInput)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	detail, err := s.GoalStatus(r.Context(), actor, g.ID)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"goal": detail})
}

func (s *Server) apiGoalDetail(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	id := pathID(r)
	if id <= 0 {
		fail(w, http.StatusBadRequest, "invalid goal id")
		return
	}
	detail, err := s.GoalStatus(r.Context(), s.GoalActorFromRequest(r), id)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, detail)
}

func (s *Server) apiGoalMessage(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	id := pathID(r)
	if id <= 0 {
		fail(w, http.StatusBadRequest, "invalid goal id")
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	runID, err := s.MessageGoal(r.Context(), s.GoalActorFromRequest(r), id, in.Text)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "run": runID})
}

func (s *Server) apiGoalStop(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	id := pathID(r)
	if id <= 0 {
		fail(w, http.StatusBadRequest, "invalid goal id")
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	// Accept an empty {} body as well as {"reason": "..."}.
	if r.Body != nil {
		_ = decode(r, &in)
	}
	g, err := s.StopGoal(r.Context(), s.GoalActorFromRequest(r), id, in.Reason)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "state": string(g.State)})
}

func (s *Server) apiGoalBoard(w http.ResponseWriter, r *http.Request) {
	if !s.goalsServing() {
		http.NotFound(w, r)
		return
	}
	id := pathID(r)
	if id <= 0 {
		fail(w, http.StatusBadRequest, "invalid goal id")
		return
	}
	g, err := s.S.Goal(id)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	if !s.canViewGoal(r.Context(), s.GoalActorFromRequest(r), g) {
		s.apiError(w, r, ErrNotFound)
		return
	}
	after := queryInt(r, "after")
	limit := int(queryInt(r, "limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	posts, err := s.S.GoalPosts(g.ID, after, limit)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	nextAfter := after
	items := make([]GoalBoardPostItem, 0, len(posts))
	for _, p := range posts {
		mentions := p.Mentions
		if mentions == nil {
			mentions = []string{}
		}
		items = append(items, GoalBoardPostItem{
			ID:        p.ID,
			Author:    p.Author,
			Text:      p.Text,
			Mentions:  mentions,
			CreatedAt: p.CreatedAt,
		})
		if p.ID > nextAfter {
			nextAfter = p.ID
		}
	}
	writeJSON(w, GoalBoardResponse{Posts: items, NextAfter: nextAfter})
}

func (s *Server) goalPageHandler(index []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.goalsServing() {
			http.NotFound(w, r)
			return
		}
		if rawID := r.PathValue("id"); rawID != "" {
			if id, err := strconv.ParseInt(rawID, 10, 64); err != nil || id <= 0 {
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(index)
	}
}
