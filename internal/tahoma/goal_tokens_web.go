package tahoma

import (
	"net/http"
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
