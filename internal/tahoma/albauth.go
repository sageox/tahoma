package tahoma

import (
	"context"
	"net/http"
	"strings"

	"github.com/sageox/tahoma/internal/albauth"
)

type (
	webUserKey struct{}
	devUserKey struct{}
)

// webUser is the signed-in person, from the load balancer's OIDC claims.
type webUser = albauth.User

// dashboardActorEmail extracts the email when actor names a dashboard user
// ("web:<email>" for verified ALB/OIDC sign-in, "dev:<email>" for local dev login).
func dashboardActorEmail(actor string) (string, bool) {
	if email, ok := strings.CutPrefix(actor, "web:"); ok {
		return email, true
	}
	if email, ok := strings.CutPrefix(actor, "dev:"); ok {
		return email, true
	}
	return "", false
}

func isDashboardActor(actor string) bool {
	_, ok := dashboardActorEmail(actor)
	return ok
}

// signedIn returns the person signed into the dashboard, if any. Every reader goes
// through it, so changing what withWebUser stores cannot leave one asserting the
// old type and silently finding nobody.
func signedIn(r *http.Request) (webUser, bool) {
	u, ok := r.Context().Value(webUserKey{}).(webUser)
	return u, ok
}

// webActor names the signed-in person who did something from the dashboard.
func webActor(r *http.Request) string {
	u, _ := signedIn(r)
	if dev, _ := r.Context().Value(devUserKey{}).(bool); dev {
		return "dev:" + u.Email
	}
	return "web:" + u.Email
}

func authRefusalReason(err error) string { return albauth.RefusalReason(err) }

func albRegion(arn string) (string, error) { return albauth.Region(arn) }

func (s *Server) albUser(r *http.Request) (webUser, error) {
	return s.alb.Verify(r.Context(), r.Header.Get("X-Amzn-Oidc-Data"))
}

func (s *Server) cachedAlbUser(r *http.Request) (webUser, error) {
	return s.alb.VerifyCached(r.Header.Get("X-Amzn-Oidc-Data"))
}

func withWebUser(r *http.Request, u webUser) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), webUserKey{}, u))
}

func withDevUser(r *http.Request, u webUser) *http.Request {
	ctx := context.WithValue(r.Context(), webUserKey{}, u)
	return r.WithContext(context.WithValue(ctx, devUserKey{}, true))
}
