package tahoma

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// providerMinLife is how little life a provider's access token may have left when a turn
// starts. Google's last 60 minutes and its refresh tokens do not rotate, so renewing one
// that has less than 55 minutes left costs one request and gives the turn close to a
// full hour; a longer turn asks for a fresh one with the google_access_token tool.
const providerMinLife = 55 * time.Minute

// providerToken is an access token fetchProviderTokens got for a provider connection.
type providerToken struct {
	conn   Connection
	p      oauthProvider
	token  string
	expiry int64 // unix seconds; 0 when the service gave none
}

// fetchProviderTokens starts getting a token for each provider connection of the
// coworker that has a grant, as part of wg. The channel is as big as the connections, so
// a fetch that finishes after the turn stopped waiting does not block, and what arrives
// late is never read: that turn runs without it. A failure but not being signed in
// (which the prompt reports) is logged.
func (s *Server) fetchProviderTokens(wg *sync.WaitGroup, r Run, cfg Config) <-chan providerToken {
	got := make(chan providerToken, len(cfg.Connections))
	if tr, _ := sandbox.TraitsOf(cfg.Sandbox); tr.QueuedEnv {
		return got // see providerAccess
	}
	for _, c := range cfg.Connections {
		p, ok := s.providerOf(c)
		if !ok || !s.connected(r.Coworker, c.ID) {
			continue
		}
		wg.Go(func() {
			s.safely("provider token", func() {
				tok, exp, err := s.oauthToken(r.Coworker, c, "", providerMinLife)
				if errors.Is(err, errNotConnected) {
					return // the grant was dropped as the token was renewed
				}
				if err != nil {
					s.Log.Warn("turn runs without a provider token", "run", r.ID, "coworker", r.Coworker, "connection", c.ID, "err", err)
					return
				}
				got <- providerToken{c, p, tok, exp}
			})
		})
	}
	return got
}

// providerAccess turns the tokens that arrived into the variables to add to the turn's
// launch and what the prompt says about them. The tokens go to the turn's leak scan.
// Like alertAccess's credential they are for this launch alone, not the bootstrap's.
// A connection with a grant but no token (the endpoint was slow or failed) gets a note
// that says so, and none of the variables. A connection whose service has its own MCP
// server also has that server's tools, so the note says when to use the API instead:
// the tools carry a file's content inside the call. A machine sandbox gets nothing and
// the prompt says nothing: validate refuses such a config, but one saved before that
// rule would otherwise queue the token in the database with the machine's command.
func (s *Server) providerAccess(r Run, cfg Config, got <-chan providerToken, scan *scanner) (env map[string]string, note string) {
	if tr, _ := sandbox.TraitsOf(cfg.Sandbox); tr.QueuedEnv {
		return nil, ""
	}
	have := map[string]bool{}
	env = map[string]string{}
	for len(got) > 0 {
		t := <-got
		have[t.conn.ID] = true
		env[t.p.Env] = t.token
		scan.add(t.p.Env, t.token)
		until := ""
		if t.expiry != 0 {
			env[t.p.Env+"_EXPIRES_AT"] = strconv.FormatInt(t.expiry, 10)
			until = " until " + time.Unix(t.expiry, 0).UTC().Format("15:04 UTC")
		}
		note += fmt.Sprintf("You are signed in to %s: its access token is in $%s%s. For work that runs longer, call the tahoma google_access_token tool, which puts a fresh token in a file in the sandbox and answers with its path. Never print the token or put it in an answer.", t.conn.ID, t.p.Env, until)
		if t.p.MCP != "" {
			note += fmt.Sprintf(" You also have the %s tools for finding, reading and creating files. Send large or binary files through the service's API with the token instead, because the tools carry file content inside the call.", t.conn.ID)
		}
		note += "\n\n"
	}
	for _, c := range cfg.Connections {
		p, ok := s.providerOf(c)
		if ok && !have[c.ID] && s.connected(r.Coworker, c.ID) {
			note += fmt.Sprintf("You are signed in to %s, but Tahoma could not get its access token for this turn.", c.ID)
			if p.MCP != "" {
				// The proxy gets a token for each call on its own, so the tools work unless
				// the token endpoint is still failing.
				note += fmt.Sprintf(" Its %s tools may still work.", c.ID)
			}
			note += " You may try the tahoma google_access_token tool once; if that fails too, tell the person.\n\n"
		}
	}
	return env, note
}
