package tahoma

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sageox/tahoma/internal/sandbox"
)

// Each coworker is its own Slack app. Every app's events arrive at the one
// /slack/events endpoint and are routed by api_app_id; the app's signing secret and
// bot token are Tahoma secrets named slack.signing_secret and slack.bot_token.

// slackCall calls a Slack Web API method with form parameters.
func (s *Server) slackCall(method, token string, params url.Values) (map[string]any, error) {
	return s.slackSend(method, token, "application/x-www-form-urlencoded", strings.NewReader(params.Encode()))
}

// slackUpload calls a Slack Web API method that takes a file in the field "file", such as
// apps.icon.set, as multipart form data.
func (s *Server) slackUpload(method, token string, params url.Values, filename string, data []byte) (map[string]any, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, vs := range params {
		for _, v := range vs {
			mw.WriteField(k, v)
		}
	}
	fw, _ := mw.CreateFormFile("file", filename)
	fw.Write(data)
	mw.Close()
	return s.slackSend(method, token, mw.FormDataContentType(), &body)
}

func (s *Server) slackSend(method, token, contentType string, body io.Reader) (map[string]any, error) {
	return s.slackSendContext(context.Background(), method, token, contentType, body)
}

// slackCallContext is slackCall bounded by ctx, for a call a request waits on.
func (s *Server) slackCallContext(ctx context.Context, method, token string, params url.Values) (map[string]any, error) {
	return s.slackSendContext(ctx, method, token, "application/x-www-form-urlencoded", strings.NewReader(params.Encode()))
}

func (s *Server) slackSendContext(ctx context.Context, method, token, contentType string, body io.Reader) (map[string]any, error) {
	req, _ := http.NewRequestWithContext(ctx, "POST", s.Set.SlackAPI+method, body)
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		httpErr := &upstreamHTTPError{op: "slack " + method, host: sanitizedHost(s.Set.SlackAPI), status: resp.StatusCode, err: err}
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &slackRateLimitError{after: retryAfter(resp), err: httpErr}
		}
		return nil, httpErr
	}
	if ok, _ := out["ok"].(bool); !ok {
		code, _ := out["error"].(string)
		ans := &slackAnswer{
			method: method,
			code:   code,
			msg:    fmt.Sprintf("slack %s: %v %v", method, out["error"], out["errors"]),
		}
		if resp.StatusCode == http.StatusTooManyRequests || code == "ratelimited" {
			return out, &slackRateLimitError{after: retryAfter(resp), err: ans}
		}
		return out, &slackAPIError{err: ans, status: resp.StatusCode}
	}
	return out, nil
}

const (
	manifestUpdatePace   = 3 * time.Second
	slackRateLimitWait   = 15 * time.Second
	maxSlackSyncAttempts = 8
	slackManifestAfterKV = "slack.manifest_after"
)

// slackAPIError is Slack's answer refusing a call (a slackAnswer), with the HTTP status it came with.
type slackAPIError struct {
	err    error
	status int
}

func (e *slackAPIError) Error() string { return e.err.Error() }
func (e *slackAPIError) Unwrap() error { return e.err }

type slackRateLimitError struct {
	after time.Duration
	err   error
}

func (e *slackRateLimitError) Error() string { return e.err.Error() }
func (e *slackRateLimitError) Unwrap() error { return e.err }

type slackPaceError struct {
	until time.Time
}

func (e slackPaceError) Error() string { return "slack apps.manifest.update cooling down" }

func retryAfter(resp *http.Response) time.Duration {
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return slackRateLimitWait
}

// slackMayRetry says whether a call that failed with err may succeed if sent again: no
// answer came, the answer wasn't Slack's (a 5xx from its edge), Slack rate-limited it, or
// Slack says it failed on its side: a 5xx, whatever error it names, or such an error. Slack may have acted on such a call.
func slackMayRetry(err error) bool {
	var apiErr *slackAPIError
	var answer *slackAnswer
	if !errors.As(err, &apiErr) || apiErr.status >= 500 || !errors.As(err, &answer) {
		return true
	}
	switch answer.code {
	case "internal_error", "fatal_error", "service_unavailable", "request_timeout":
		return true
	}
	return false
}

func (s *Server) botToken(coworker string) (string, error) {
	t, ok := s.S.Secret(coworker, "slack.bot_token")
	if !ok || coworker == "" {
		return "", fmt.Errorf("%s has no Slack bot token", coworker)
	}
	return t, nil
}

// slackPost posts text, which harnesses write as standard Markdown, in markdown
// blocks: Slack renders those itself, while plain text would show Markdown such as
// **bold** literally. The same text goes in "text" for notifications. A block holds
// 12,000 characters, so a longer answer becomes several messages (slackParts); the first
// one's ts is returned.
func (s *Server) slackPost(coworker, channel, thread, text string) (string, error) {
	tok, err := s.botToken(coworker)
	if err != nil {
		return "", err
	}
	var first string
	for _, part := range s.slackParts(coworker, text) {
		ts, err := s.slackPostPart(tok, channel, thread, part)
		if err != nil {
			return first, err
		}
		first = cmp.Or(first, ts)
	}
	return first, nil
}

// slackParts is text cut into the messages slackPost posts, with the coworker's settings
// applied (outboundText). The same text always gives the same parts.
func (s *Server) slackParts(coworker, text string) []string {
	return s.slackPartsWith(coworker, text, "")
}

// slackPartsWith is slackParts with line, when not "", ending the last part, as a
// paragraph of its own outside any code fence. Cutting a long text leaves room for it, so
// the line is posted whatever the text's length.
func (s *Server) slackPartsWith(coworker, text, line string) []string {
	text, limit := s.outboundText(coworker, text), 39000
	if line != "" {
		line = "\n\n" + s.outboundText(coworker, line)
		limit -= utf8.RuneCountInString(line)
	}
	if utf8.RuneCountInString(text) > limit {
		text = closeFence(runePrefix(text, limit)) + "\n… (truncated; full answer in the Tahoma dashboard)"
	} else if line != "" {
		text = closeFence(strings.TrimRight(text, "\n"))
	}
	return splitMarkdown(text+line, 12000)
}

// slackPostPart posts one of slackParts' messages and returns its ts.
func (s *Server) slackPostPart(tok, channel, thread, part string) (string, error) {
	blocks, _ := json.Marshal([]map[string]string{{"type": "markdown", "text": part}})
	p := url.Values{"channel": {channel}, "text": {runePrefix(part, 3000)}, "blocks": {string(blocks)}}
	if thread != "" && thread != "dm" {
		p.Set("thread_ts", thread)
	}
	out, err := s.slackCall("chat.postMessage", tok, p)
	if err != nil {
		return "", err
	}
	ts, _ := out["ts"].(string)
	return ts, nil
}

// runePrefix is text's first n characters.
func runePrefix(text string, n int) string {
	for i := range text {
		if n == 0 {
			return text[:i]
		}
		n--
	}
	return text
}

// broadcastMention matches Slack's channel-wide mentions, with or without a label:
// <!here>, <!channel>, <!everyone>, <!here|here>.
var broadcastMention = regexp.MustCompile(`<!(here|channel|everyone)(?:\|[^>]*)?>`)

// neutralizeBroadcasts replaces each channel-wide mention with its bare word, which
// notifies no one. <@U…> mentions are untouched. It repeats until nothing changes, so a
// nested form such as <!<!here>here> cannot leave a live mention behind.
func neutralizeBroadcasts(text string) string {
	for {
		out := broadcastMention.ReplaceAllString(text, "$1")
		if out == text {
			return out
		}
		text = out
	}
}

// outboundText is text a coworker's Slack message is about to carry, with the coworker's
// own settings applied. Every text a coworker's own words put in a Slack message goes
// through it: slackPost (replies, and the first file comment of a scheduled run), askChoice's
// question, and postFile's comment. Tahoma's own messages (DMs, private prompts) carry
// no model text and do not.
func (s *Server) outboundText(coworker, text string) string {
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return neutralizeBroadcasts(text) // the setting cannot be read: fail closed
	}
	cfg, err := s.S.Config(coworker, cw.Revision)
	if err != nil || cfg.NoBroadcastPings {
		return neutralizeBroadcasts(text)
	}
	return text
}

// splitMarkdown cuts text into pieces of at most max characters, at paragraph breaks where
// it can, else at line breaks, else anywhere between two characters, preferring a break
// outside a code fence. A fence cut in two is closed at the end of one piece and reopened
// at the start of the next, so each piece renders on its own.
func splitMarkdown(text string, max int) []string {
	var parts []string
	for utf8.RuneCountInString(text) > max {
		cut, open := splitAt(text, max)
		if open != "" {
			// Room for the fence that closes the piece.
			cut, open = splitAt(text, max-1-len(fenceMarker(open)))
		}
		part, rest := strings.TrimSpace(text[:cut]), strings.TrimLeft(text[cut:], "\n")
		if open != "" {
			part, rest = part+"\n"+fenceMarker(open), reopenFence(open)+"\n"+rest
		}
		if cut <= 0 || utf8.RuneCountInString(rest) >= utf8.RuneCountInString(text) {
			// The fence's opening line fills the piece: reopening it would not get shorter.
			cut = len(runePrefix(text, max))
			part, rest = text[:cut], text[cut:]
		}
		parts, text = append(parts, part), rest
	}
	return append(parts, text)
}

// reopenFence is the line that reopens fence in the next piece: the fence itself, or a bare
// one when its opening line is long, so each piece's room goes to the code it continues.
func reopenFence(fence string) string {
	if utf8.RuneCountInString(fence) > 40 {
		return fenceMarker(fence)
	}
	return fence
}

// fenceMarker is the backticks that close a piece of fence and reopen it in the next: those it
// opened with, or three when they're many, so each piece's room goes to the code it continues.
func fenceMarker(fence string) string {
	if m := backticks(fence); len(m) <= 40 {
		return m
	}
	return "```"
}

// backticks is the backticks that start line.
func backticks(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, "`"))]
}

// nextFence is the code fence open after line l, given fence open before it: a fence closes
// at a line of only at least as many backticks as it opened with.
func nextFence(fence, l string) string {
	t := strings.TrimLeft(l, " ")
	m := backticks(t)
	switch {
	case len(m) < 3:
		return fence
	case fence == "":
		return t
	case len(m) >= len(backticks(fence)) && strings.TrimSpace(t[len(m):]) == "":
		return ""
	}
	return fence
}

// splitAt is where splitMarkdown cuts text's next piece of at most max characters off,
// and the fence open there.
func splitAt(text string, max int) (cut int, open string) {
	head := len(runePrefix(text, max))
	if cut, open = markdownCut(text[:head]); cut <= 0 {
		cut, open = head, fenceAt(text, head)
	}
	return cut, open
}

// markdownCut is where to cut text's last piece off: the last paragraph break outside a
// code fence, else the last line break outside one, else the last paragraph or line break,
// with the fence (its opening line) open there; 0 for none.
func markdownCut(text string) (cut int, open string) {
	var para, line, anyPara, anyLine int
	var paraOpen, lineOpen string
	fence := ""
	for i := 0; i < len(text); {
		end := strings.IndexByte(text[i:], '\n')
		if end < 0 {
			break
		}
		l := text[i : i+end]
		was := fence
		fence = nextFence(fence, l)
		opens := was == "" && fence != ""
		at := i + end
		blank := at+1 < len(text) && text[at+1] == '\n'
		if fence == "" {
			line = at
			if blank {
				para = at
			}
		} else if !opens { // a cut after the opening line only: before it, the next piece reopens the fence
			anyLine, lineOpen = at, fence
			if blank {
				anyPara, paraOpen = at, fence
			}
		}
		i = at + 1
	}
	switch {
	case para > 0:
		return para, ""
	case line > 0:
		return line, ""
	case anyPara > 0:
		return anyPara, paraOpen
	case anyLine > 0:
		return anyLine, lineOpen
	}
	return 0, ""
}

// fenceAt is the opening line of the code fence open at byte i of text, or "".
func fenceAt(text string, i int) string {
	fence := ""
	for _, l := range strings.Split(text[:i], "\n") {
		fence = nextFence(fence, l)
	}
	return fence
}

// closeFence is text with a code fence it leaves open closed.
func closeFence(text string) string {
	if fence := fenceAt(text, len(text)); fence != "" {
		return text + "\n" + fenceMarker(fence)
	}
	return text
}

// slackWorking shows that the coworker is on a message, or stops showing it. In a
// thread it sets Slack's assistant thread status, which shows "<app> is thinking…"
// with a loading indicator under the thread (for an agent, Slack's own "is working"),
// and doing, when set, as the loading message Slack shows there. Where Slack refuses
// that, and with no thread to show it in ("", as for a watch turn or a legacy
// unthreaded DM), it reacts with 👀. Slack
// drops the status after two minutes without a message, so a running turn sets it
// again (slackStillWorking). agents.sessions.setStatus, its successor, takes no loading
// message.
func (s *Server) slackWorking(coworker, channel, thread, msgTS string, on bool, doing string) {
	tok, err := s.botToken(coworker)
	if err != nil {
		return
	}
	if thread != "" {
		p := url.Values{"channel_id": {channel}, "thread_ts": {thread}, "status": {""}}
		if on {
			p.Set("status", "is thinking…")
		}
		if on && doing != "" {
			b, _ := json.Marshal([]string{doing})
			p.Set("loading_messages", string(b))
		}
		_, err := s.slackCall("assistant.threads.setStatus", tok, p)
		if err == nil && on {
			return
		}
		if on {
			s.Log.Info("slack thinking status unavailable; reacting instead", "coworker", coworker, "err", err)
		}
	}
	method := "reactions.remove"
	if on {
		method = "reactions.add"
	}
	s.slackCall(method, tok, url.Values{"channel": {channel}, "timestamp": {msgTS}, "name": {"eyes"}})
}

// slackStillWorking renews the thinking status of a Slack-started run, with what it is
// doing once its harness has called a tool (slackActivity). A watch turn reacted with
// 👀 instead (onSlackMessage), which doesn't expire.
func (s *Server) slackStillWorking(r Run, doing string) {
	if r.SourceTS == "" || r.TriggerKind == "watch" {
		return
	}
	if conv, err := s.S.ConversationByID(r.Conversation); err == nil && conv.SlackThread() != "" {
		s.slackWorking(r.Coworker, conv.Channel, conv.SlackThread(), r.SourceTS, true, doing)
	}
}

// slackActivity is what a harness's tool call shows in the coworker's Slack status. It
// takes nothing from the call's input but a file's base name: everyone in the thread
// sees the status, and a command or a query can hold anything.
func slackActivity(tool, input string) string {
	var in struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	json.Unmarshal([]byte(input), &in)
	file := "files"
	if p := cmp.Or(in.FilePath, in.Path); p != "" {
		file = path.Base(p)
	}
	switch strings.ToLower(tool) {
	case "bash", "shell":
		return "Running a command"
	case "read":
		return "Reading " + file
	case "edit", "multiedit", "write", "notebookedit":
		return "Editing " + file
	case "grep", "glob":
		return "Searching files"
	case "websearch":
		return "Searching the web"
	case "webfetch":
		return "Reading a web page"
	case "task", "agent":
		return "Working with a subagent"
	case "todowrite":
		return "Planning"
	}
	// Unknown names may be free-form ACP titles containing secrets, not tool identifiers.
	return "Using a tool"
}

// slackDM sends text to a person in their DM with the coworker's app. Not as an
// ephemeral message in the channel: Slack drops those on reload, does not show them on
// the person's other devices, and delivers them only to a person active in Slack at
// that moment (docs.slack.dev/reference/methods/chat.postEphemeral), while a link must
// still be there when the person gets to it.
func (s *Server) slackDM(coworker, user, text string) error {
	tok, err := s.botToken(coworker)
	if err != nil {
		return err
	}
	id, err := s.openDM(tok, user)
	if err != nil {
		return err
	}
	_, err = s.slackCall("chat.postMessage", tok, url.Values{"channel": {id}, "text": {text}})
	return err
}

// slackDMButtons is slackDM with buttons under text, for a question that waits for its
// person (askApproval); summary is the message's text where blocks don't show.
func (s *Server) slackDMButtons(coworker, user, summary, text string, buttons ...map[string]any) error {
	tok, err := s.botToken(coworker)
	if err != nil {
		return err
	}
	id, err := s.openDM(tok, user)
	if err != nil {
		return err
	}
	blocks, _ := json.Marshal([]map[string]any{
		{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": text}},
		{"type": "actions", "elements": buttons},
	})
	_, err = s.slackCall("chat.postMessage", tok, url.Values{"channel": {id}, "text": {summary}, "blocks": {string(blocks)}})
	return err
}

// slackDMMarkdown is slackDM for text in Markdown, which it posts as slackPost does. It
// returns the DM's channel and the message's ts.
func (s *Server) slackDMMarkdown(coworker, user, text string) (channel, ts string, err error) {
	tok, err := s.botToken(coworker)
	if err != nil {
		return "", "", err
	}
	if channel, err = s.openDM(tok, user); err != nil {
		return "", "", err
	}
	ts, err = s.slackPost(coworker, channel, "", text)
	return channel, ts, err
}

// slackUpdate replaces the text of a message coworker's app posted with slackPost.
func (s *Server) slackUpdate(coworker, channel, ts, text string) error {
	tok, err := s.botToken(coworker)
	if err != nil {
		return err
	}
	text = s.outboundText(coworker, text)
	blocks, _ := json.Marshal([]map[string]string{{"type": "markdown", "text": text}})
	_, err = s.slackCall("chat.update", tok, url.Values{"channel": {channel}, "ts": {ts}, "text": {runePrefix(text, 3000)}, "blocks": {string(blocks)}})
	return err
}

// openDM returns the id of user's DM with the app whose bot token is tok.
func (s *Server) openDM(tok, user string) (string, error) {
	out, err := s.slackCall("conversations.open", tok, url.Values{"users": {user}})
	if err != nil {
		return "", err
	}
	ch, _ := out["channel"].(map[string]any)
	id, _ := ch["id"].(string)
	return id, nil
}

// slackAttribution names who asked for a message outgoing sends: a Slack user, or a
// verified dashboard user's email; AG-UI and local dev login name no proven human.
func slackAttribution(run Run) string {
	if run.TriggerKind != "human" || run.TriggerUser == aguiUser || strings.HasPrefix(run.TriggerUser, "dev:") {
		return ""
	}
	if who, ok := dashboardActorEmail(run.TriggerUser); ok {
		return "at " + who + "'s request"
	}
	return "at <@" + run.TriggerUser + ">'s request"
}

// outgoing returns the coworker's bot token and text, which a turn has the coworker send
// outside the turn's conversation, as a DM (sendDM) or a post in a channel (postMessage).
// The text is scanned as askChoice scans its question. A line starts it with who asked,
// when a person started the run, since the message's readers can't see where the person
// asked, and, when the run's conversation is a thread in a channel, a link to that
// thread. Placing the line first ensures notification previews (which show the start of
// the message) lead with Tahoma's attribution instead of letting model text forge one
// above the real line, and prevents a trailing "<!here|" in model text from matching
// across into "<@U…>" in the attribution line when outboundText runs neutralizeBroadcasts
// over the combined string under no_broadcast_pings. The message is one Slack message,
// line included: slackPost would split a longer text into several and cut it at 39,000
// characters, which would leave later parts without the line.
func (s *Server) outgoing(run Run, token, text string) (string, string, error) {
	sc, err := s.toolScanner(run, token)
	if err != nil {
		return "", "", err
	}
	if _, hits := sc.maskText(text); len(hits) > 0 {
		s.flag(run, hits)
		return "", "", forUser(errors.New("the message contains a credential; nothing was sent"))
	}
	tok, err := s.botToken(run.Coworker)
	if err != nil {
		return "", "", err
	}
	var from []string
	if attr := slackAttribution(run); attr != "" {
		from = append(from, attr)
	}
	// Not a DM's link, which only its own person can open. A DM channel's id starts with
	// D; a reply in a thread within a DM keeps its thread's ts, not "dm" (onSlackMessage).
	conv, err := s.S.ConversationByID(run.Conversation)
	if err == nil && conv.SlackThread() != "" && !strings.HasPrefix(conv.Channel, "D") {
		out, err := s.slackCall("chat.getPermalink", tok, url.Values{"channel": {conv.Channel}, "message_ts": {conv.Thread}})
		if link, _ := out["permalink"].(string); link != "" {
			from = append(from, "from [a Slack thread]("+link+")")
		} else {
			s.Log.Warn("a message goes without its thread's link", "coworker", run.Coworker, "run", run.ID, "err", err)
		}
	}
	if len(from) > 0 {
		text = "Sent " + strings.Join(from, ", ") + ":\n\n" + text
	}
	return tok, text, nil
}

// sendDM is the send_dm tool: it sends text, the coworker's Markdown, to user in their
// DM with the run's coworker's app, and returns the name Slack gives them. Only a full
// member of Tahoma's workspace gets one, as only one starts a turn: not a guest, a bot,
// or someone from another organization in a shared channel.
func (s *Server) sendDM(run Run, token string, in dmIn) (string, error) {
	user := in.User
	tok, text, err := s.outgoing(run, token, in.Text)
	if err != nil {
		return "", err
	}
	if !s.slackMember(run.Coworker, user, false) {
		return "", forUserf("%q is not the Slack user id (U…) of a full member of this workspace; guests, bots, deactivated accounts and people from other organizations can't be sent a DM", user)
	}
	name, err := s.deliverSlackTool(run, token, tok, text, slackToolMessage{
		tool: "send_dm", target: user, original: in.Text, deliveryID: in.DeliveryID,
		label: slackLabel(user, s.S.KV("slack.name."+user)),
	})
	return name, slackDeliveryRefusal(err)
}

// postMessage is the post_message tool: it posts text, the coworker's Markdown, in channel,
// given by id or #name, as a new message from the run's coworker's app, and returns the
// channel's label. The app joins a public channel it isn't in, as bringMentioned does. A
// private channel needs the app invited, and its id: channelID finds only public channels.
// Slack checks only the app's membership, so a person who isn't a manager may have it
// post only in one of the workspace's public channels (lookupConversationType): not in a
// private one they may be outside of, nor one shared with another organization, and not
// where the lookup fails. A post names who asked, so a turn with no one to name
// (slackAttribution) can't post.
func (s *Server) postMessage(run Run, token string, in postIn) (string, error) {
	channel := in.Channel
	id, name := strings.TrimPrefix(strings.TrimSpace(channel), "#"), ""
	if id == "" {
		return "", forUser(errors.New("give the channel: its #name, or its id (C…)"))
	}
	// A refusal names the channel, and Tahoma's log keeps refusals, so it is scanned as
	// the text is, before any lookup.
	sc, err := s.toolScanner(run, token)
	if err != nil {
		return "", err
	}
	if _, hits := sc.maskText(channel); len(hits) > 0 {
		s.flag(run, hits)
		return "", forUser(errors.New("the channel holds a credential; nothing was sent"))
	}
	if slackAttribution(run) == "" {
		return "", forUser(errors.New("a post names the person who asked for it, and this turn has none to name: AG-UI clients share one user, and a local dev login is unverified"))
	}
	tok, text, err := s.outgoing(run, token, in.Text)
	if err != nil {
		return "", err
	}
	if !isChannelID(id) {
		name = "#" + id
		if id, err = s.channelID(tok, id); err != nil {
			return "", err
		}
	}
	if _, manager, _ := run.Person(s.Set.Managers); !manager {
		// One refusal for every kind that isn't public, so it tells a person nothing about
		// a channel they may not see.
		if s.lookupConversationType(run.Coworker, id) != "public" {
			return "", forUserf("only a manager can have you post in %s; non-managers can post only in this workspace's public channels", cmp.Or(name, id))
		}
	}
	where, err := s.deliverSlackTool(run, token, tok, text, slackToolMessage{
		tool: "post_message", target: id, original: in.Text, deliveryID: in.DeliveryID,
		label: slackLabel(id, cmp.Or(s.S.KV("slack.channel."+id), name)),
	})
	var answer *slackAnswer
	if isPrivateChannelJoinRefusal(err) || errors.As(err, &answer) && answer.code == "channel_not_found" {
		return "", forUserf("no channel %s that you are in or can join: a private channel needs your app invited first", cmp.Or(name, id))
	}
	return where, slackDeliveryRefusal(err)
}

type slackToolMessage struct {
	tool, target, label  string
	original, deliveryID string
}

const slackUnresolved = "Slack delivery is unresolved. The message may already have been sent. Check Slack before sending again."

// Only the caller that commits the intent may post. A crash leaves it unresolved,
// even if it happened just before the post. Only a definite refusal permits another
// try. Authorization, membership and credential checks precede even a replay.
func (s *Server) deliverSlackTool(run Run, token, bot, text string, m slackToolMessage) (string, error) {
	// Use the resolved destination and original Markdown: the attribution, thread
	// link, bearer token and harness attempt can all change across retries.
	request, _ := json.Marshal([2]string{m.target, m.original})
	digest := HashToken(string(request))
	key := digest
	if id := strings.TrimSpace(m.deliveryID); id != "" {
		key = "id:" + HashToken(id)
	}
	// The thread link may have appeared since a previous send. An oversized
	// message can still replay that outcome, but cannot claim a new send.
	tooLong := len(text) > 12000
	// Lock the run only while admitting the send, so clearing its token at finish
	// fences new intents. No transaction spans the Slack call.
	var claimed bool
	var err error
	if !tooLong {
		claimed, err = s.S.execAffectedOne(`INSERT INTO slack_tool_deliveries AS d
			(run, tool, delivery_key, request_hash, target, label, state)
			SELECT id, ?, ?, ?, ?, ?, 'unresolved' FROM runs
			WHERE id = ? AND state = 'running' AND mcp_token = ? FOR UPDATE
			ON CONFLICT (run, tool, delivery_key) DO UPDATE SET state = 'unresolved', label = excluded.label
			WHERE d.state = 'refused' AND d.request_hash = excluded.request_hash`,
			m.tool, key, digest, m.target, m.label, run.ID, HashToken(token))
		if err != nil {
			return "", err
		}
	}
	if !claimed {
		var prev, state, label string
		err := s.S.DB.QueryRow(`SELECT d.request_hash, d.state, d.label FROM slack_tool_deliveries d
			JOIN runs r ON r.id = d.run WHERE d.run = ? AND d.tool = ? AND d.delivery_key = ?
			AND r.state = 'running' AND r.mcp_token = ?`, run.ID, m.tool, key, HashToken(token)).Scan(&prev, &state, &label)
		if tooLong && (errors.Is(err, sql.ErrNoRows) || state == "refused") {
			return "", forUserf("the message would be %d bytes; it must fit in one Slack message, 12,000 bytes with the line tahoma adds. Shorten it and put the details in your answer", len(text))
		}
		if errors.Is(err, sql.ErrNoRows) {
			return "", forUserf("invalid or expired token")
		}
		if err != nil {
			return "", err
		}
		if prev != digest {
			return "", forUserf("this delivery_id was already used for a different destination or message")
		}
		if state == "posted" {
			return label, nil
		}
		return "", forUserf(slackUnresolved)
	}

	// Only chat.postMessage can leave a message behind. Even a lost answer to
	// conversations.open or conversations.join is safe to retry.
	channel := m.target
	if m.tool == "send_dm" {
		channel, err = s.openDM(bot, m.target)
	}
	var ts string
	for joined := false; err == nil; joined = true {
		ts, err = s.slackPostPart(bot, channel, "", s.outboundText(run.Coworker, text))
		if err == nil && ts != "" {
			break
		}
		var limited *slackRateLimitError
		var answer *slackAnswer
		if errors.As(err, &limited) {
			break
		}
		if !errors.As(err, &answer) || answer.code == "" || slackMayRetry(err) {
			s.logInternalErrorFor(run.Coworker, "unresolved Slack delivery", err, "run", run.ID, "tool", m.tool)
			return "", forUserf(slackUnresolved)
		}
		if joined || m.tool != "post_message" || answer.code != "not_in_channel" {
			break
		}
		_, err = s.slackCall("conversations.join", bot, url.Values{"channel": {channel}})
		if err == nil {
			s.Log.Info("joined a channel to post a message", "coworker", run.Coworker, "channel", channel, "run", run.ID)
		}
	}
	state := "posted"
	if err != nil {
		state = "refused"
	}
	if ok, writeErr := s.S.execAffectedOne(`UPDATE slack_tool_deliveries SET state = ?, ts = ?
		WHERE run = ? AND tool = ? AND delivery_key = ? AND state = 'unresolved'`, state, ts, run.ID, m.tool, key); writeErr != nil || !ok {
		s.Log.Warn("could not record Slack delivery", "run", run.ID, "tool", m.tool, "err", writeErr)
		return "", forUserf(slackUnresolved)
	}
	if err != nil {
		return "", err
	}
	if m.tool == "send_dm" {
		s.S.Audit(run.Coworker, run.Coworker, "dm", fmt.Sprintf("to %s (run %d)", m.label, run.ID))
	} else {
		s.S.Audit(run.TriggerUser, run.Coworker, "post", fmt.Sprintf("in %s (run %d)", m.label, run.ID))
	}
	return m.label, nil
}

// --- events ----------------------------------------------------------------

func verifySlack(h http.Header, body []byte, secret string) bool {
	ts := h.Get("X-Slack-Request-Timestamp")
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(n, 0)).Abs() > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "v0:%s:%s", ts, body)
	want := "v0=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(h.Get("X-Slack-Signature")))
}

// slackTeamOK reports whether every non-empty Slack workspace id given is Tahoma's
// own: the workspace auth.test reported for the app AttachSlackApp attached (the root
// app, from SLACK_APP_ID). Callers pass the ids Slack sends (an event's team_id and
// user_team, a presser's team_id, an install's team), so an app installed in another
// workspace, or a member of another organization in a shared channel, cannot start a
// turn, answer a button, or complete an install. While no workspace is known, every
// request is refused.
func (s *Server) slackTeamOK(teams ...string) bool {
	own := s.S.KV("slack.team")
	if own == "" {
		s.Log.Error("refusing a Slack request: Tahoma's workspace is unknown until auth.test succeeds for the root app (SLACK_APP_ID) at startup")
		return false
	}
	for _, t := range teams {
		if t != "" && t != own {
			s.Log.Warn("slack request from another workspace", "team", t)
			return false
		}
	}
	return true
}

// slackEmailKey is where slackMember keeps user's email as coworker's app last read it.
func slackEmailKey(coworker, user string) string { return "slack.email." + coworker + "." + user }

// slackMember reports whether user is a full member of Tahoma's own Slack workspace,
// as users.info tells the coworker's app: not a guest, a bot, a deactivated account,
// or a person from another organization in a shared channel. With bot set, user must
// instead be a bot user of that workspace, an app's, and not deactivated. Only these
// start turns, and only members press a coworker's buttons; a lookup that fails counts
// as neither. The user's real name (else display name) is kept as "slack.name.<user>",
// used in Tahoma-Asker stamps and dashboard identity labels. Their email, which users.info gives
// only to an app granted users:read.email, is kept as "slack.email.<coworker>.<user>"
// for the Tahoma-Asker stamp (askerStamp), so signing one makes no Slack call. It is
// kept per coworker app, and dropped when that app's lookup has none: a person's
// consent to the scope on one app must not quietly put their email in every coworker's
// stamps.
func (s *Server) slackMember(coworker, user string, bot bool) bool {
	if err := s.lookupMember(coworker, user, bot, true); err != nil {
		s.Log.Warn("ignoring a Slack user who is not a member of Tahoma's workspace", "user", user, "err", err)
		return false
	}
	return true
}

// slackUser is the fields Tahoma reads from Slack's users.info and users.lookupByEmail.
type slackUser struct {
	ID                string `json:"id"`
	TeamID            string `json:"team_id"`
	RealName          string `json:"real_name"`
	Deleted           bool   `json:"deleted"`
	IsBot             bool   `json:"is_bot"`
	IsRestricted      bool   `json:"is_restricted"`       // a multi-channel guest
	IsUltraRestricted bool   `json:"is_ultra_restricted"` // a single-channel guest
	Profile           struct {
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
	} `json:"profile"`
}

func (u slackUser) checkWorkspaceMember(ownTeam string, bot bool) error {
	if ownTeam == "" || u.TeamID == "" || u.TeamID != ownTeam || u.Deleted || u.IsBot != bot || u.IsRestricted || u.IsUltraRestricted {
		// Named fields only: u also holds the person's name and email, which stay out of the log.
		return dropReason(fmt.Sprintf("not a member of Tahoma's workspace: team_id=%q deleted=%t is_bot=%t is_restricted=%t is_ultra_restricted=%t",
			u.TeamID, u.Deleted, u.IsBot, u.IsRestricted, u.IsUltraRestricted))
	}
	return nil
}

// slackChannelInfo holds the fields Tahoma reads from Slack's conversations.info.
type slackChannelInfo struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	User               string `json:"user"`
	IsChannel          bool   `json:"is_channel"`
	IsGroup            bool   `json:"is_group"`
	IsPrivate          bool   `json:"is_private"`
	IsIM               bool   `json:"is_im"`
	IsMPIM             bool   `json:"is_mpim"`
	IsExtShared        bool   `json:"is_ext_shared"`
	IsPendingExtShared bool   `json:"is_pending_ext_shared"`
}

func (s *Server) fetchChannelInfo(ctx context.Context, tok, channel string) (slackChannelInfo, map[string]any, error) {
	out, err := s.slackCallContext(ctx, "conversations.info", tok, url.Values{"channel": {channel}})
	if err != nil {
		return slackChannelInfo{}, out, err
	}
	raw, ok := out["channel"].(map[string]any)
	if !ok {
		return slackChannelInfo{}, out, errors.New("slack conversations.info: missing channel")
	}
	b, _ := json.Marshal(raw)
	var ch slackChannelInfo
	if err := json.Unmarshal(b, &ch); err != nil {
		return slackChannelInfo{}, out, err
	}
	return ch, out, nil
}

// lookupMember is slackMember's lookup: nil for a member, a dropReason for anyone else
// (users.info found them, or found no such user), or the error of a lookup that failed,
// which says nothing about them. The name and email are written only when they change,
// and the email only for a sender, who starts a turn or presses a button: a thread
// history's author (sender false) never signed a Tahoma-Asker stamp that needs it.
func (s *Server) lookupMember(coworker, user string, bot, sender bool) error {
	tok, err := s.botToken(coworker)
	var u slackUser
	if err == nil {
		var out map[string]any
		if out, err = s.slackCall("users.info", tok, url.Values{"user": {user}}); err == nil {
			b, _ := json.Marshal(out["user"])
			err = json.Unmarshal(b, &u)
		} else if out["error"] == "user_not_found" {
			return dropReason("users.info: user_not_found")
		}
	}
	if err != nil {
		return err
	}
	if err := u.checkWorkspaceMember(s.S.KV("slack.team"), bot); err != nil {
		return err
	}
	if name := cmp.Or(u.RealName, u.Profile.DisplayName); name != "" && s.S.KV("slack.name."+user) != name {
		s.S.SetKV("slack.name."+user, name)
	}
	if k := slackEmailKey(coworker, user); sender && u.Profile.Email != "" {
		if s.S.KV(k) != u.Profile.Email {
			s.S.SetKV(k, u.Profile.Email)
		}
	} else if sender && s.S.KV(k) != "" {
		s.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, k)
	}
	return nil
}

// slackSender returns the coworker whose app sent a request, which must be signed
// with that app's signing secret; otherwise it answers the request with the error.
func (s *Server) slackSender(w http.ResponseWriter, r *http.Request, body []byte, appID string) (Coworker, bool) {
	cw, err := s.S.CoworkerByApp(appID)
	if err != nil {
		http.Error(w, "unknown app", 404)
		return cw, false
	}
	secret, _ := s.S.Secret(cw.ID, "slack.signing_secret")
	if secret == "" || !verifySlack(r.Header, body, secret) {
		http.Error(w, "bad signature", 401)
		return cw, false
	}
	return cw, true
}

type slackEvent struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	User        string `json:"user"`
	BotID       string `json:"bot_id"`
	AppID       string `json:"app_id"` // the app that posted it, for an app's message
	Text        string `json:"text"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
	UserTeam    string `json:"user_team"` // the sender's workspace, set in channels shared with other organizations
	// ExtShared is the envelope's is_ext_shared_channel: the channel is shared with
	// another organization (Slack Connect). Set by handleSlackEvents, not Slack's event.
	ExtShared bool `json:"-"`
	// eventID is the event's slack_events row, set by slackEventOutcome; "" for a message
	// handed to a coworker another way (bringMentioned).
	eventID string
	// eventTime is when Slack says the event happened (the envelope's event_time).
	eventTime int64
	// Files posted with the message. Such a message may come with the subtype file_share,
	// which Slack's docs call phased out but still send.
	Files []Attachment `json:"files"`
}

func cleanMeta(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

func slackEventMeta(cw Coworker, env slackEnvelope) (coworker, channel, threadTS, ts, eventType, subtype string) {
	var ev slackEvent
	_ = json.Unmarshal(env.Event, &ev)
	return cleanMeta(cw.ID), cleanMeta(ev.Channel), cleanMeta(ev.ThreadTS), cleanMeta(ev.TS), cleanMeta(ev.Type), cleanMeta(ev.Subtype)
}

func (s *Server) handleSlackEvents(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad body", 400)
		return
	}
	var env slackEnvelope
	if json.Unmarshal(body, &env) != nil {
		http.Error(w, "bad json", 400)
		return
	}
	// Slack checks the request URL while creating an app, before Tahoma knows its
	// signing secret.
	if env.Type == "url_verification" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, env.Challenge)
		return
	}
	cw, ok := s.slackSender(w, r, body, env.AppID)
	if !ok {
		return
	}
	if env.Type != "event_callback" || env.EventID == "" {
		return
	}
	// Stored before Slack is answered, so an event Tahoma stops handling is retried from
	// here (retrySlackEvents), not lost.
	coworker, channel, threadTS, ts, eventType, subtype := slackEventMeta(cw, env)
	res, err := s.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state, coworker, channel, thread_ts, ts, event_type, subtype)
		VALUES (?, ?, ?, 'received', ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		env.EventID, now(), string(body), coworker, channel, threadTS, ts, eventType, subtype)
	if err != nil {
		http.Error(w, "store", 500)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return // Slack's retry of an event Tahoma has; the reaper retries it if unfinished
	}
	// Answer within Slack's 3 s window; the rest happens after.
	w.WriteHeader(200)
	s.takeSlackEvent(cw, env.EventID, env)
}

// onSessionStopped cancels the turns of the conversation in the thread whose stop button
// a person pressed. Slack leaves the thread's status set after a press: the cancelled
// turn's "Cancelled." clears it (deliver), and with no turn left to cancel this does.
func (s *Server) onSessionStopped(cw Coworker, ev slackEvent) error {
	if err := s.lookupMember(cw.ID, ev.User, false, true); err != nil {
		return err
	}
	// A press retried after a failed lookup spares the turns asked for since. A request's
	// continuation was asked for when its first run was.
	runs, err := s.S.ActiveRunsInThreadBefore(cw.ID, ev.Channel, ev.ThreadTS, cmp.Or(ev.eventTime, now()))
	if err != nil {
		return fmt.Errorf("runs to stop: %w", err)
	}
	var failed error // retried: the runs stopped meanwhile are no longer queued or running
	for _, r := range runs {
		if err := s.Cancel(r.ID); err != nil {
			failed = errors.Join(failed, fmt.Errorf("cancel run %d: %w", r.ID, err))
			continue
		}
		s.S.Audit(ev.User, cw.ID, "cancel", fmt.Sprintf("run %d (was %s), with Slack's stop button", r.ID, r.State))
	}
	if len(runs) == 0 {
		// A retried press keeps the status of a turn asked for since it.
		var busy bool
		if err := s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs WHERE state IN ('queued', 'running') AND conversation IN
			(SELECT id FROM conversations WHERE coworker = ? AND channel = ? AND thread_ts = ?))`, cw.ID, ev.Channel, ev.ThreadTS).Scan(&busy); err != nil {
			return fmt.Errorf("runs in the thread: %w", err)
		}
		if !busy {
			s.slackWorking(cw.ID, ev.Channel, ev.ThreadTS, ev.ThreadTS, false, "")
			if s.goalsServing() {
				if gerr := s.stopSlackThreadGoal(cw, ev); gerr != nil {
					return gerr
				}
			}
		}
	}
	return failed
}

// maxAppTurns is the default number of turns apps (other coworkers and other bots) may
// start in a Slack thread before a coworker an app mentions stops answering there, until
// a person writes: two apps that keep mentioning each other would otherwise go on, at a
// model turn's cost each, until someone noticed. Each mention checks the count without
// reserving a turn, so one message that mentions several coworkers can take a thread a
// few turns past it. Overridden per deployment by TAHOMA_MAX_APP_TURNS and per
// coworker by Config.MaxAppTurns.
const maxAppTurns = 10

const appTurnWarningText = "2 AI turns left before I pause this thread. A person's reply resets it."

// onSlackMessage decides whether the coworker should answer and enqueues the turn.
// A coworker answers its own mentions, DMs, and threads it is already in. An app's
// message wakes it only by mentioning it: another coworker's starts the turn as that
// coworker (peer), a bot's on the coworker's alert_bots list as an alert, and any other
// app's as that app (bot). In a channel the coworker watches, a message that would wake it
// no other way starts a watch turn: a person's, or an app's that is not a reply in a
// thread, if a mention from that app would wake it. None of these turns has a person's
// authority, which the management tools and request_secret need.
//
// It returns nil once the turn is queued, a dropReason when the coworker doesn't answer,
// and any other error when it could not tell or could not queue the turn, which the
// reaper retries.
func (s *Server) onSlackMessage(cw Coworker, ev slackEvent) error {
	if handled, err := s.onLabSlack(cw, ev); handled { // row 0
		return err
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	in := routeInput{Coworker: cw.ID, BotUser: cw.SlackBotUser, Ev: ev, Cfg: cfg, MaxAppTurns: s.maxAppTurns(cfg)}
	from, ok, err := s.slackCoworker(ev)
	if err != nil {
		return fmt.Errorf("sender coworker: %w", err)
	}
	if ok {
		in.From = from.ID
	}
	mentioned := cw.SlackBotUser != "" && strings.Contains(ev.Text, "<@"+cw.SlackBotUser+">")
	reply := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	if ev.BotID == "" && ev.Type == "message" && (ev.Subtype == "" || ev.Subtype == "file_share") && ev.User != "" && ev.User != cw.SlackBotUser && !mentioned {
		watched := slices.Contains(in.Cfg.Watch, ev.Channel)
		if reply && watched {
			in.InThread, err = s.S.inThread(cw.ID, ev.Channel, ev.ThreadTS)
			if err != nil {
				return fmt.Errorf("in thread: %w", err)
			}
		}
		if ev.ThreadTS != "" && ev.ChannelType != "im" && (!watched || (reply && in.InThread)) {
			in.ThreadExists, err = s.S.threadExists(cw.ID, ev.Channel, ev.ThreadTS)
			if err != nil {
				return fmt.Errorf("thread exists: %w", err)
			}
		}
	}
	d := route(in)
	if d.BringMentioned {
		if err := s.bringMentioned(cw, ev); err != nil {
			return err
		}
	}
	if d.Drop != "" {
		return dropReason(d.Drop)
	}
	if d.Marker != "" {
		if err := s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM slack_events WHERE event_id = ?)`, d.Marker).Scan(&in.Seen); err != nil {
			return fmt.Errorf("mention dedupe: %w", err)
		}
		if in.Seen {
			d = route(in)
			return dropReason(d.Drop)
		}
	}
	if d.Member != "" {
		if err := s.slackMembership(cw.ID, ev.User, d.Member == "app", true); err != nil {
			return err // a guest, or an app from another workspace, say
		}
	}
	if d.Kind == "peer" || d.Kind == "bot" {
		n, err := s.S.AppTurns(ev.Channel, d.Thread)
		if err != nil {
			return fmt.Errorf("app turns: %w", err)
		}
		in.AppTurns = n
		d = route(in)
	}
	if d.Notice != "" {
		s.slackPost(cw.ID, ev.Channel, d.Thread, d.Notice)
	}
	if d.Drop != "" {
		return dropReason(d.Drop)
	}
	if s.goalsServing() {
		if handled, err := s.interceptSlackGoalMessage(cw, ev, d); err != nil || handled {
			return err
		}
	}
	// The turn is shown what it missed of the thread: all of it, for a coworker new to the
	// thread, or what others wrote since its last turn's message, for one in it (a DM's
	// every message wakes it). A turn that gets the coworker's aws_role is steered by its
	// alert alone, not by what others wrote since.
	known, last, err := s.S.ThreadLastTurn(cw.ID, ev.Channel, d.Thread)
	if err != nil {
		return fmt.Errorf("thread runs: %w", err)
	}
	var history string
	var earlier []Attachment
	switch {
	case d.Thread == ev.TS:
	case !known:
		history, earlier, err = s.threadSoFar(cw, in.Cfg, ev.Channel, d.Thread, "", ev.TS)
	case !d.Watch && alertAWSAccess(d.Kind, in.Cfg, s.Set.AuthMode() == "dev").assume:
	case ev.ChannelType != "im":
		// The catch-up names the files posted since but doesn't copy them: a turn's files
		// go along with each question it asks with the ask_coworker tool.
		history, _, err = s.threadSoFar(cw, in.Cfg, ev.Channel, d.Thread, cmp.Or(last, d.Thread), ev.TS)
	}
	if err != nil {
		return fmt.Errorf("thread history: %w", err)
	}
	thread, kind, user, quiet, marker := d.Thread, d.Kind, d.User, d.Quiet, d.Marker
	var watchApp string
	if d.Watch {
		if d.Kind == "peer" || d.Kind == "bot" {
			watchApp = d.Kind
		}
		kind = "watch" // stored as before; watch.app.<run> records peer/bot for AppTurns
		if ev.BotID != "" && ev.User != "" {
			// An app's bot user looks like a person's, and slackMember keeps its name as one;
			// this tells the presence feed it names no person.
			s.S.SetKV("slack.bot."+ev.User, ev.BotID)
		}
	}
	mention := "<@" + cw.SlackBotUser + ">"
	text := strings.TrimSpace(strings.ReplaceAll(ev.Text, mention, ""))
	prompt, files := text+history, append(earlier, ev.Files...)
	// A watch turn shows 👀, not the thinking status, which would tell the channel an
	// answer is coming in the thread: most watched messages get none.
	statusThread := thread
	if kind == "watch" {
		statusThread = ""
	}
	// The status goes up before the turn is queued, so a quick turn's reply can't clear it
	// first and leave it up; with no Slack call between it and the queue, a press of the
	// stop button it shows finds the turn (onSessionStopped).
	if !s.slackEventPending(ev.eventID) { // a retry of an event another try has handled
		return dropReason("already-handled: a retry of an event another try has handled")
	}
	s.slackWorking(cw.ID, ev.Channel, statusThread, ev.TS, true, "")
	// The turn runs under the revision it was routed by, as a queued turn keeps its
	// revision: one saved since that gave the coworker an aws_role, say, would give AWS
	// credentials to a turn whose prompt holds the catch-up.
	userBytes := len(text)
	nr := NewRun{Coworker: cw.ID, Revision: cw.Revision, TriggerKind: kind, TriggerUser: user, WatchApp: watchApp, Prompt: prompt, PromptUserBytes: &userBytes, SourceTS: ev.TS, MessageTS: ev.TS, Files: files, Quiet: quiet}
	if ev.ExtShared {
		nr.ConversationType = "ext_shared" // a Tahoma-Asker stamp says so without asking Slack (conversationType)
	}
	conv, qm, err := s.queueSlackTurnMeta(ev.eventID, marker, nr, cw.SlackAppID, ev.Channel, thread, trimTitle(cmp.Or(text, fileNames(ev.Files))))
	if err != nil {
		appLoop := isAppLoopDrop(err)
		if !isDrop(err) || appLoop {
			s.slackWorking(cw.ID, ev.Channel, statusThread, ev.TS, false, "") // no turn will take it away
		}
		if appLoop && !d.Watch {
			s.slackPost(cw.ID, ev.Channel, thread, appLoopNotice(cmp.Or(qm.Limit, in.MaxAppTurns, maxAppTurns)))
		}
		return err
	}
	if qm.Warn {
		if _, err := s.slackPost(cw.ID, ev.Channel, thread, appTurnWarningText); err != nil {
			if s.Log != nil {
				s.Log.Warn("app turn warning post failed", "coworker", cw.ID, "channel", ev.Channel, "thread", thread, "err", err)
			}
			s.S.revertKV(qm.WarnKey, qm.WarnVal, qm.PrevWarn, qm.HadPrevWarn)
		}
	}
	s.Wake()
	// Slack titles the thread with it in the Agent sessions of the people in it.
	if tok, err := s.botToken(cw.ID); err == nil && !known && statusThread != "" && conv.Title != "" {
		s.slackCall("assistant.threads.setTitle", tok, url.Values{"channel_id": {ev.Channel}, "thread_ts": {statusThread}, "title": {conv.Title}})
	}
	// A new conversation names its channel for the dashboard, once per conversation so a
	// renamed channel is picked up by the next one; after Wake, so the turn doesn't wait.
	if !known {
		s.rememberChannel(cw.ID, ev.Channel)
	}
	return nil
}

// slackCoworker returns the coworker whose Slack app posted ev, if one did.
func (s *Server) slackCoworker(ev slackEvent) (Coworker, bool, error) {
	if ev.BotID == "" {
		return Coworker{}, false, nil
	}
	cws, err := s.S.Coworkers()
	if err != nil {
		return Coworker{}, false, err
	}
	for _, c := range cws {
		if (ev.AppID != "" && c.SlackAppID == ev.AppID) || (ev.User != "" && c.SlackBotUser == ev.User) {
			return c, true, nil
		}
	}
	return Coworker{}, false, nil
}

// bringMentioned adds each coworker that cw's message mentions to the message's public
// channel and hands it the message: Slack sends an app no events from a channel it isn't
// in, so the coworker would never hear of the mention. conversations.join's warning
// already_in_channel doesn't mean the coworker has the message, since another mention may
// have brought it in after this one was posted, so it gets the message either way; when
// Slack sent it the message too, onSlackMessage's dedupe starts one turn for both.
// Private channels and DMs can't be joined. A coworker that could not tell whether to
// answer, or could not queue its turn, fails cw's event, so the reaper's retry brings
// it again; its turn's marker keeps the coworkers already answering from a second.
func (s *Server) bringMentioned(cw Coworker, ev slackEvent) error {
	if ev.ChannelType != "channel" {
		return nil
	}
	ev.eventID = ""
	var failed error
	cws, _ := s.S.Coworkers()
	for _, c := range cws {
		if c.ID == cw.ID || c.SlackBotUser == "" || !strings.Contains(ev.Text, "<@"+c.SlackBotUser+">") {
			continue
		}
		// A failure is retried with the message. One that already has its turn is not
		// joined again: a moderator may have removed it since.
		var taken bool
		if err := s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM slack_events WHERE event_id = ?)`, "alert:"+c.ID+":"+ev.Channel+":"+ev.TS).Scan(&taken); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", c.ID, err))
			continue
		}
		if taken {
			continue
		}
		tok, err := s.botToken(c.ID)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", c.ID, err))
			continue
		}
		out, err := s.slackCall("conversations.join", tok, url.Values{"channel": {ev.Channel}})
		if err != nil {
			s.Log.Warn("could not join a channel to answer a coworker's mention", "coworker", c.ID, "by", cw.ID, "channel", ev.Channel, "err", err)
			failed = errors.Join(failed, fmt.Errorf("%s joining %s: %w", c.ID, ev.Channel, err))
			continue
		}
		if out["warning"] != "already_in_channel" {
			s.Log.Info("joined a channel to answer a coworker's mention", "coworker", c.ID, "by", cw.ID, "channel", ev.Channel)
		}
		if err := s.onSlackMessage(c, ev); err != nil && !isDrop(err) {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", c.ID, err))
		}
	}
	return failed
}

// threadSoFar is what others wrote in a Slack thread before ts that the coworker has not
// seen, with the last maxThreadFiles files posted there: the whole thread when oldest is
// "", for a coworker new to the thread, which would otherwise see only the message that
// woke it, or what came after oldest, the message of its last turn there. Replies come
// oldest first, so it reads the pages before ts, at most maxThreadPages, and keeps the
// last 20,000 bytes. What a person or app outside Tahoma's workspace wrote is left out
// with its files (slackMembership): one that can't start a turn doesn't reach one through
// the thread either. A failed read or lookup that may succeed if sent again
// (slackMayRetry) is returned, so the event is retried rather than the turn missing part of
// the thread. A read Slack refuses for good, or rate-limits, stops reading, keeping what
// came before; a lookup Slack refuses for good, or rate-limits, leaves its author out, as a
// non-member is, so that no later reply waits on it and no retry spends more of the
// users.info quota that senders' own checks need. cfg is the config the message was
// routed by, whose revision its turn runs under.
func (s *Server) threadSoFar(cw Coworker, cfg Config, channel, thread, oldest, ts string) (string, []Attachment, error) {
	coworker := cw.ID
	tok, err := s.botToken(coworker)
	if err != nil {
		return "", nil, err
	}
	after, _ := strconv.ParseFloat(oldest, 64)
	var entries []string // one per message, oldest first
	var files []Attachment
	cursor := ""
pages:
	for page := 0; ; page++ {
		if page == maxThreadPages {
			s.Log.Warn("slack thread history: stopped reading a long thread", "coworker", coworker, "channel", channel, "thread", thread, "pages", page)
			break
		}
		p := url.Values{"channel": {channel}, "ts": {thread}, "latest": {ts}, "inclusive": {"false"}, "limit": {"200"}}
		if oldest != "" {
			p.Set("oldest", oldest)
		}
		if cursor != "" {
			p.Set("cursor", cursor)
		}
		// A rate limit stops reading, as a refusal does, rather than failing the event: the
		// reaper's retries would hold the coworker's replies in its other threads behind
		// the same limit, and drop them once they ran out.
		out, err := s.slackCall("conversations.replies", tok, p)
		var limited *slackRateLimitError
		if err != nil && slackMayRetry(err) && !errors.As(err, &limited) {
			return "", nil, err
		} else if err != nil {
			s.Log.Warn("slack thread history", "coworker", coworker, "err", err)
			break
		}
		msgs, _ := out["messages"].([]any)
		for _, m := range msgs {
			msg, _ := m.(map[string]any)
			if msg["ts"] == ts {
				break pages
			}
			who, _ := msg["user"].(string)
			// Slack's docs don't say whether a thread's parent comes back when it is older
			// than oldest, so what is older is skipped. After oldest, so are the coworker's
			// own messages: its answers, which its session holds, and Tahoma's notices.
			at, _ := strconv.ParseFloat(fmt.Sprint(msg["ts"]), 64)
			if oldest != "" && (at <= after || who != "" && who == cw.SlackBotUser) {
				continue
			}
			if who != "" {
				bot, _ := msg["bot_id"].(string)
				err := s.slackMembership(coworker, who, bot != "", false)
				var limited *slackRateLimitError
				if err != nil && !isDrop(err) && slackMayRetry(err) && !errors.As(err, &limited) {
					return "", nil, err
				} else if err != nil {
					continue
				}
				who = "<@" + who + ">"
			} else if bot, _ := msg["bot_id"].(string); oldest != "" && !slices.Contains(cfg.AlertBots, bot) {
				// An incoming webhook has no user to check. Only one on alert_bots starts a
				// turn, so a catch-up keeps no other's message; a first turn keeps it, since
				// whoever brought the coworker into the thread may be asking about it.
				continue
			} else if who, _ = msg["username"].(string); who == "" {
				who = "an app"
			}
			text, _ := msg["text"].(string)
			var posted []Attachment
			if raw, err := json.Marshal(msg["files"]); err == nil {
				json.Unmarshal(raw, &posted)
			}
			if len(posted) > 0 {
				text = strings.TrimSpace(text + " [" + fileNames(posted) + "]")
				files = append(files, posted...)
			}
			entries = append(entries, fmt.Sprintf("%s: %s\n\n", who, text))
		}
		meta, _ := out["response_metadata"].(map[string]any)
		if cursor, _ = meta["next_cursor"].(string); cursor == "" {
			break
		}
	}
	files = files[max(0, len(files)-maxThreadFiles):]
	// After oldest, the first message is not the thread's root. Others' words go into the
	// turn's stored prompt, so a credential in them is masked, as in run output.
	hist := trimThreadHistory(entries, oldest == "" && cfg.KeepThreadRoot, maxThreadHistory)
	hist, _ = newScanner(s.injectedSecrets(coworker)).maskText(hist)
	if hist == "" {
		return "", files, nil
	}
	if oldest != "" {
		return "\n\nOthers wrote in this Slack thread since your last turn's message:\n\n" + hist, files, nil
	}
	return "\n\nEarlier in this Slack thread, before you were mentioned:\n\n" + hist, files, nil
}

// maxThreadPages is the most pages of a thread (200 messages each) threadSoFar reads.
const maxThreadPages = 20

// maxThreadHistory is the most bytes of a thread's earlier messages a first turn is given.
const maxThreadHistory = 20000

// trimThreadHistory joins a thread's messages, oldest first, into at most budget bytes
// (plus the "…" or marker that says some were left out). Normally the newest bytes are
// kept and the oldest go, the thread's first message among them. With keepRoot the first
// message stays, then a marker saying how many were left out, then as many of the newest
// messages, whole, as fit; if even the newest does not fit whole, its end is kept. A root
// over half the budget is cut to half, so the newest messages get about half.
func trimThreadHistory(entries []string, keepRoot bool, budget int) string {
	hist := strings.TrimSpace(strings.Join(entries, ""))
	if len(hist) <= budget {
		return hist
	}
	if !keepRoot {
		return "…" + tailBytes(hist, budget)
	}
	if len(entries) < 2 { // only the root: keep its start
		return headBytes(hist, budget-len("…")) + "…"
	}
	root := strings.TrimSpace(entries[0])
	if len(root) > budget/2 {
		root = headBytes(root, budget/2) + "…"
	}
	// Room for the root, the marker at its longest (five digits) and the blank lines.
	avail := budget - len(root) - len("[… 99999 earlier messages left out …]") - 4
	rest := entries[1:]
	var kept []string
	used := 0
	for i := len(rest) - 1; i >= 0 && used+len(rest[i]) <= avail; i-- {
		used += len(rest[i])
		kept = append([]string{rest[i]}, kept...)
	}
	if len(kept) == 0 { // the newest message alone is too big: keep its end
		kept = []string{"…" + tailBytes(strings.TrimSpace(rest[len(rest)-1]), max(avail-1, 0))}
	}
	left := len(rest) - len(kept)
	body := strings.TrimSpace(strings.Join(kept, ""))
	if left == 0 {
		return root + "\n\n" + body
	}
	noun := "messages"
	if left == 1 {
		noun = "message"
	}
	return root + "\n\n" + fmt.Sprintf("[… %d earlier %s left out …]", left, noun) + "\n\n" + body
}

// tailBytes is the last n bytes of s, from a rune boundary.
func tailBytes(s string, n int) string {
	cut := max(len(s)-n, 0)
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}

// headBytes is the first n bytes of s, ending on a rune boundary.
func headBytes(s string, n int) string {
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// maxThreadFiles is how many of the files posted in a thread before a coworker was
// mentioned there its first turn copies; each is a download and a copy into its sandbox.
const maxThreadFiles = 10

// fileNames lists files by name: the title of a conversation whose first message is only
// files, and the files of each message in a thread's history.
func fileNames(files []Attachment) string {
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = cmp.Or(f.Name, f.ID)
	}
	return strings.Join(names, ", ")
}

// maxAttachment is the largest file a turn copies into its sandbox.
const maxAttachment = 20 << 20

// slackDownload fetches a file posted in Slack with the coworker's bot token, which needs
// files:read. Slack's docs say to send the token over HTTPS to a Slack file host only:
// another app's remote file has that app's link as its url_private. Go's client also
// drops the token on a redirect to a host outside files.slack.com.
func (s *Server) slackDownload(token string, f Attachment) ([]byte, error) {
	u, err := url.Parse(f.URL)
	api, _ := url.Parse(s.Set.SlackAPI)
	// The host Tahoma sends API calls to gets the token with every call anyway; in
	// tests it is the fake Slack, which serves the files too.
	slackHost := err == nil && (u.Scheme == "https" && u.Host == "files.slack.com" || u.Scheme == api.Scheme && u.Host == api.Host)
	if f.External || !slackHost {
		return nil, errors.New("Slack does not keep it; it is a link to another service")
	}
	req, _ := http.NewRequest("GET", f.URL, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Slack refused the download (%s)", resp.Status)
	}
	// A download Slack refuses, as without files:read, can come back as its HTML
	// sign-in page instead of an error status.
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") && f.Mimetype != "text/html" {
		return nil, errors.New("Slack sent a web page instead of the file; the coworker's Slack app may need reinstalling to grant files:read")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAttachment+1))
	if err == nil && len(data) > maxAttachment {
		err = fmt.Errorf("it is over %d MB", maxAttachment>>20)
	}
	return data, err
}

func trimTitle(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if len(s) <= 80 {
		return s
	}
	return headBytes(s, 80) + "…"
}

// --- buttons -------------------------------------------------------------------

// handleSlackInteraction receives presses of the buttons Tahoma posts: a coworker's
// question (askChoice), and the approvals a turn asks for (askApproval).
func (s *Server) handleSlackInteraction(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad body", 400)
		return
	}
	form, _ := url.ParseQuery(string(body))
	var p struct {
		Type  string `json:"type"`
		AppID string `json:"api_app_id"`
		User  struct {
			ID     string `json:"id"`
			TeamID string `json:"team_id"`
		} `json:"user"`
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
		Container struct {
			ChannelID string `json:"channel_id"`
			MessageTS string `json:"message_ts"`
		} `json:"container"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
		ResponseURL string `json:"response_url"`
	}
	if json.Unmarshal([]byte(form.Get("payload")), &p) != nil {
		http.Error(w, "bad payload", 400)
		return
	}
	cw, ok := s.slackSender(w, r, body, p.AppID)
	if !ok {
		return
	}
	if p.Type != "block_actions" || len(p.Actions) != 1 || !s.slackTeamOK(p.User.TeamID) {
		return
	}
	a := p.Actions[0]
	// Answer within Slack's 3 s window; the rest happens after, and deleting can take
	// minutes.
	w.WriteHeader(200)
	s.Go("slack button", func() {
		// A press by anyone else is ignored rather than answered: an answer would
		// replace the question for everyone in the thread.
		if !s.slackMember(cw.ID, p.User.ID, false) {
			return
		}
		if strings.HasPrefix(a.ActionID, "choice-") || strings.HasPrefix(a.ActionID, "answer-") {
			s.onChoice(p.User.ID, a.Value, p.Container.MessageTS, p.ResponseURL)
		} else if s.goalsServing() && strings.HasPrefix(a.ActionID, "goal_") {
			s.handleGoalSlackAction(cw.ID, p.User.ID, cmp.Or(p.Channel.ID, p.Container.ChannelID), p.Container.MessageTS, a.ActionID, a.Value, p.ResponseURL)
		} else if yes, ok := approvalPress(a.ActionID); ok {
			s.answerInSlack(cw.ID, p.User.ID, a.Value, p.ResponseURL, yes)
		}
	})
}

// respond replaces the message whose button was pressed.
func (s *Server) respond(responseURL, text string) {
	s.respondWith(responseURL, map[string]any{"replace_original": true, "text": text})
}

// respondBeside answers a press with a message of its own, leaving the pressed one and its
// buttons as they were.
func (s *Server) respondBeside(responseURL, text string) {
	s.respondWith(responseURL, map[string]any{"replace_original": false, "text": text})
}

func (s *Server) respondWith(responseURL string, answer map[string]any) {
	b, _ := json.Marshal(answer)
	resp, err := s.httpClient().Post(responseURL, "application/json", bytes.NewReader(b))
	if err != nil {
		s.Log.Warn("slack response_url", "err", err)
		return
	}
	resp.Body.Close()
}

// choiceButton is a Slack button; a press sends handleSlackInteraction its action and
// value.
func choiceButton(action, label, value string) map[string]any {
	return map[string]any{"type": "button", "action_id": action, "value": value,
		"text": map[string]string{"type": "plain_text", "text": label}}
}

// postPrivately posts text with buttons in the run's thread, seen only by the person
// who started the run.
func (s *Server) postPrivately(run Run, summary, text string, buttons ...map[string]any) error {
	tok, err := s.botToken(run.Coworker)
	if err != nil {
		return err
	}
	conv, err := s.S.ConversationByID(run.Conversation)
	if err != nil {
		return err
	}
	blocks, _ := json.Marshal([]map[string]any{
		{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": text}},
		{"type": "actions", "elements": buttons},
	})
	p := url.Values{"channel": {conv.Channel}, "user": {run.TriggerUser}, "text": {summary}, "blocks": {string(blocks)}}
	if t := conv.SlackThread(); t != "" {
		p.Set("thread_ts", t)
	}
	_, err = s.slackCall("chat.postEphemeral", tok, p)
	return err
}

// choice is a question askChoice posted, kept in pending_actions (kind='choice')
// until the first press answers it or it expires after 7 days. Trigger, Asker and
// Manager record the asking turn's trigger kind, requester and manager authority,
// capping the answer's authority (answerKind).
type choice struct {
	Conversation int64    `json:"conversation"`
	Question     string   `json:"question"`
	Options      []string `json:"options"`
	Trigger      string   `json:"trigger,omitempty"`
	Asker        string   `json:"asker,omitempty"`
	Manager      bool     `json:"manager,omitempty"`
}

// answerKind is the trigger kind of the turn a press starts. A press never grants more
// authority than the turn that asked or borrows another person's authority: only the
// same person pressing their own human turn's question stays human (and only with
// manager authority if the asking turn had it). Any other press — from another person,
// on a non-human question, or on a question stored before Asker/Manager were — is a
// choice turn, which keeps the presser for attribution while every check that wants a
// person refuses it.
func (c choice) answerKind(user string, presserIsManager bool) string {
	if c.Trigger == "human" && c.Asker != "" && c.Asker == user && (!presserIsManager || c.Manager) {
		return "human"
	}
	return "choice"
}

// askChoice posts a question with a button per option in the run's Slack
// conversation; onChoice handles the first press. token is the run's bearer token.
func (s *Server) askChoice(run Run, token, question string, options []string) error {
	if len(options) < 2 || len(options) > 5 {
		return forUser(errors.New("give 2 to 5 options"))
	}
	for _, o := range options {
		if n := utf8.RuneCountInString(o); n == 0 || n > 75 {
			return forUserf("option %q: a button holds 1 to 75 characters", o)
		}
	}
	conv, err := s.S.ConversationByID(run.Conversation)
	if err != nil {
		return err
	}
	if conv.Channel == "" {
		return forUser(errors.New("buttons need a Slack conversation; ask in plain text here"))
	}
	// The model's text goes to Slack as it is, so it is scanned like the turn's output,
	// including for the turn's own token, and withheld rather than masked.
	sc, err := s.toolScanner(run, token)
	if err != nil {
		return err
	}
	if _, hits := sc.maskText(question + "\n" + strings.Join(options, "\n")); len(hits) > 0 {
		s.flag(run, hits)
		return forUser(errors.New("the question or an option contains a credential; nothing was posted"))
	}
	tok, err := s.botToken(run.Coworker)
	if err != nil {
		return err
	}
	question = s.outboundText(run.Coworker, question) // before it is stored: the answer's rewrite reuses it
	key, _ := RandomToken()
	key = run.Coworker + "." + key
	c := choice{
		Conversation: conv.ID,
		Question:     question,
		Options:      options,
		Trigger:      run.TriggerKind,
		Asker:        run.TriggerUser,
		Manager:      run.TriggerKind == "human" && s.isManager(run.TriggerUser),
	}
	if err := s.S.putPendingAction(context.Background(), pendingChoice, key, run.Coworker, run.TriggerUser, c, time.Now().Add(choiceExpiry).Unix()); err != nil {
		return err
	}
	// Every new question uses answer- buttons so a pre-upgrade replica ignores presses
	// rather than bypassing Trigger/Asker/Manager checks; during a deploy the press is
	// pressed again.
	var buttons []map[string]any
	for i, o := range options {
		buttons = append(buttons, choiceButton(fmt.Sprintf("answer-%d", i), o, fmt.Sprintf("%s %d", key, i)))
	}
	blocks, _ := json.Marshal([]map[string]any{{"type": "markdown", "text": question}, {"type": "actions", "elements": buttons}})
	p := url.Values{"channel": {conv.Channel}, "text": {question}, "blocks": {string(blocks)}}
	// A scheduled run's conversation has a placeholder thread until its first post,
	// which this question becomes.
	scheduled := conv.isScheduledPlaceholder()
	if t := conv.SlackThread(); t != "" {
		p.Set("thread_ts", t)
	}
	out, err := s.slackCall("chat.postMessage", tok, p)
	if err != nil {
		// Stored first so a press the instant the buttons appear finds it. When Slack
		// answered and refused the post (out holds its answer), no buttons appeared, so the
		// question goes: it would otherwise stay stored forever. When no answer came (the
		// connection dropped, or the reply wasn't Slack's), the buttons may be in the
		// thread, so the question stays for their press.
		if out != nil {
			if _, derr := s.S.DB.Exec(`DELETE FROM pending_actions WHERE token_hash = ? AND kind = ?`, HashToken(key), pendingChoice); derr != nil {
				s.Log.Warn("ask_choice: unposted question not deleted", "coworker", run.Coworker, "err", derr)
			}
		}
		return slackDeliveryRefusal(err)
	}
	if ts, _ := out["ts"].(string); scheduled && ts != "" {
		if thread, err := s.S.AdoptThread(conv.ID, conv.Thread, ts); err == nil && thread != ts {
			s.Log.Warn("ask_choice: another post started the scheduled run's thread", "run", run.ID, "thread", thread)
		}
	}
	if run.TriggerKind == "watch" {
		s.S.SetKV(fmt.Sprintf("posted.%d", conv.ID), "1") // InThread
	}
	return nil
}

// onChoice answers a question with its first press: the buttons give way to the
// answer, which reaches the coworker as a message from the person who pressed, with no
// more authority than the turn that asked (answerKind). The question is spent in the transaction
// that queues the answer, so a press is never taken without its answer.
func (s *Server) onChoice(user, value, msgTS, responseURL string) {
	key, n, _ := strings.Cut(value, " ")
	tx, err := s.S.DB.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	// Lock the coworker row before spending pending_actions so DeleteCoworker
	// and RenameCoworker (which lock coworkers before pending_actions) cannot deadlock.
	var cwID string
	if err := tx.QueryRow(`SELECT id FROM coworkers WHERE id = (SELECT coworker FROM pending_actions WHERE token_hash = ? AND kind = ?) FOR SHARE`,
		HashToken(key), pendingChoice).Scan(&cwID); err != nil {
		return
	}
	pa, err := s.S.takePendingAction(context.Background(), tx, pendingChoice, key, time.Now().Unix())
	if err != nil {
		return // already answered or expired
	}
	var c choice
	i, err := strconv.Atoi(n)
	if json.Unmarshal(pa.Payload, &c) != nil || err != nil || i < 0 || i >= len(c.Options) {
		return
	}
	conv, err := s.S.ConversationByID(c.Conversation)
	if err != nil {
		return
	}
	if _, err := enqueue(tx, NewRun{Conversation: conv.ID, Coworker: conv.Coworker, TriggerKind: c.answerKind(user, s.isManager(user)), TriggerUser: user,
		Prompt: fmt.Sprintf("Chose %q, answering your question: %s", c.Options[i], c.Question), SourceTS: msgTS}); err != nil {
		s.Log.Error("enqueue", "err", err)
		return
	}
	if tx.Commit() != nil {
		return
	}
	s.S.touch(conv.ID)
	s.respond(responseURL, fmt.Sprintf("%s\n<@%s> chose *%s*", c.Question, user, c.Options[i]))
	s.slackWorking(conv.Coworker, conv.Channel, conv.SlackThread(), msgTS, true, "")
	s.Wake()
}

// --- creating and installing a coworker's app --------------------------------

// Manifest is the Slack app manifest for a coworker with config cfg. The bot's display
// name, which Slack shows above its messages, is the handle's slug, or the name's
// without one. Slack makes the bot's @handle from that at the app's first install and
// keeps it after, so cfg.DisplayName takes its place only once the app is installed.
//
// The app is a Slack agent (agent_view): Slack lists it under Agents & tools and labels
// it an agent once its install grants assistant:write, and shows a stop button on a
// running turn because it subscribes to agent_session_stopped (onSessionStopped). Slack
// asks an agent to subscribe to app_home_opened, which Tahoma ignores.
func (s *Server) Manifest(cw Coworker, cfg Config) map[string]any {
	bot := botDisplayName(cw, cfg)
	desc := trimTitle(cfg.Instructions)
	return map[string]any{
		"display_information": map[string]any{"name": cw.Name, "description": desc, "background_color": "#1f2430"},
		"features": map[string]any{
			"bot_user": map[string]any{"display_name": bot, "always_online": true},
			// Slack's Tasks tab is off: Tahoma has schedules of its own, and Slack's docs
			// don't say how a task reaches the app.
			"app_home":   map[string]any{"messages_tab_enabled": true, "messages_tab_read_only_enabled": false, "agent_tasks_enabled": false},
			"agent_view": map[string]any{"agent_description": cmp.Or(desc, cw.Name)},
		},
		"oauth_config": map[string]any{
			"redirect_urls": []string{s.Set.PublicURL + "/slack/oauth"},
			"scopes":        map[string]any{"bot": s.botScopesFor(cfg)},
		},
		"settings": map[string]any{
			"event_subscriptions": map[string]any{
				"request_url": s.Set.PublicURL + "/slack/events",
				"bot_events": []string{"app_mention", "message.channels", "message.groups", "message.im", "message.mpim",
					"app_home_opened", "agent_session_stopped"},
			},
			// Presses of the buttons Tahoma posts (handleSlackInteraction).
			"interactivity":      map[string]any{"is_enabled": true, "request_url": s.Set.PublicURL + "/slack/interactions"},
			"org_deploy_enabled": false, "socket_mode_enabled": false, "token_rotation_enabled": false,
		},
	}
}

// botDisplayName is the display name Manifest gives the coworker's bot.
func botDisplayName(cw Coworker, cfg Config) string {
	if cw.SlackBotUser != "" && cfg.DisplayName != "" {
		return cfg.DisplayName
	}
	return Slug(cmp.Or(cfg.Handle, cw.Name))
}

// configToken returns a valid app configuration token, rotating it when it is within
// an hour of expiry. The rotated pair is stored before use: a refresh token works
// once, so losing the new one would need a person to make a fresh pair.
func (s *Server) configToken() (string, error) {
	fresh := func() (tok, refresh string, ok bool, err error) {
		// One query, so a rotation committing between reads can't pair one token with
		// another's expiry.
		var expS string
		if err := s.S.DB.QueryRow(`SELECT coalesce(max(v) FILTER (WHERE k = 'slack.config_token'), ''),
			coalesce(max(v) FILTER (WHERE k = 'slack.config_refresh'), ''), coalesce(max(v) FILTER (WHERE k = 'slack.config_exp'), '')
			FROM kv WHERE k IN ('slack.config_token', 'slack.config_refresh', 'slack.config_exp')`).Scan(&tok, &refresh, &expS); err != nil {
			return "", "", false, err
		}
		exp, _ := strconv.ParseInt(expS, 10, 64)
		// An unknown expiry (exp 0) is how a token from SLACK_CONFIG_TOKEN starts, and it
		// may be close to its 12 hours; rotating at once records the real expiry.
		return tok, refresh, tok != "" && exp != 0 && s.now().Before(time.Unix(exp, 0).Add(-time.Hour)), nil
	}
	if tok, _, ok, err := fresh(); err != nil {
		return "", err
	} else if ok {
		return tok, nil
	}
	var tok string
	err := s.withSlackClaim(slackTokenClaim, func() error {
		t, refresh, ok, err := fresh() // another process may have rotated it meanwhile
		if err != nil {
			return err
		}
		if ok || refresh == "" {
			if t == "" {
				return errors.New("no Slack app configuration token; set SLACK_CONFIG_TOKEN and SLACK_CONFIG_REFRESH_TOKEN")
			}
			tok = t
			return nil
		}
		usedRefresh := refresh
		out, err := s.slackCall("tooling.tokens.rotate", "", url.Values{"refresh_token": {usedRefresh}})
		if err != nil {
			return err
		}
		tok, _ = out["token"].(string)
		refresh, _ = out["refresh_token"].(string)
		expF, _ := out["exp"].(float64)
		// The three together: a token stored with another token's expiry would be used
		// past its own, or rotated away before it.
		tx, err := s.S.DB.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// Fence on the exact refresh token sent to Slack rather than lease ownership: Slack
		// refresh tokens are single-use, so if a stalled holder resumes after a failed
		// takeover, discarding the new pair would permanently lose credentials. Abort only
		// if slack.config_refresh was already replaced by another caller or operator.
		var curRefresh string
		err = tx.QueryRow(`SELECT v FROM kv WHERE k = 'slack.config_refresh' FOR UPDATE`).Scan(&curRefresh)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && curRefresh != usedRefresh) {
			return errSlackBusy
		}
		if err != nil {
			return err
		}
		for k, v := range map[string]string{"slack.config_token": tok, "slack.config_refresh": refresh, "slack.config_exp": strconv.FormatInt(int64(expF), 10)} {
			if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?,?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, k, v); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	return tok, err
}

// CreateSlackApp creates the coworker's Slack app and returns the link that installs
// it. Installing needs one click by a person (Slack has no install API). It holds
// slackAppsClaim and reads the coworker and its config under it, so a rename
// (renameCoworker) waits for the app and then renames it, rather than finding no app
// while this makes one with the old name.
func (s *Server) CreateSlackApp(id string) (link string, err error) {
	err = s.withSlackClaimHeld(slackAppsClaim, func(claim slackClaim) error {
		link, err = s.createSlackApp(claim, id)
		return err
	})
	return link, err
}

func (s *Server) createSlackApp(claim slackClaim, id string) (string, error) {
	cw, err := s.S.Coworker(id)
	if err != nil {
		return "", coworkerErr(id, err)
	}
	from := SlackInstallState(cw.SlackState)
	if err := slackInstallLifecycle.Check(from, SlackCreated); err != nil {
		return "", err
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return "", err
	}
	tok, err := s.configToken()
	if err != nil {
		return "", err
	}
	if _, err := claim.stillValid(); err != nil {
		return "", err
	}
	m, _ := json.Marshal(s.Manifest(cw, cfg))
	out, err := s.slackCall("apps.manifest.create", tok, url.Values{"manifest": {string(m)}})
	if err != nil {
		return "", err
	}
	appID, _ := out["app_id"].(string)
	creds, _ := out["credentials"].(map[string]any)
	// Write credentials, app id and manifest hash in one transaction fenced by the lease,
	// so a stalled caller that lost its lease cannot overwrite a newer holder's app id
	// or mismatch the signing secret.
	tx, err := s.S.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := claim.check(tx); err != nil {
		return "", err
	}
	var prevAppID string
	if err := tx.QueryRow(`SELECT coalesce(slack_app_id, '') FROM coworkers WHERE id = ? FOR UPDATE`, cw.ID).Scan(&prevAppID); err != nil {
		return "", coworkerErr(id, err)
	}
	for _, k := range []string{"client_id", "client_secret", "signing_secret"} {
		v, _ := creds[k].(string)
		if err := s.S.setSecret(tx, cw.ID, "slack."+k, v); err != nil {
			return "", err
		}
	}
	ok, err := s.S.CreateCoworkerSlackApp(tx, cw.ID, from, appID, s.nowUnix())
	if err != nil {
		return "", err
	}
	if !ok {
		var exists bool
		_ = tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM coworkers WHERE id = ?)`, cw.ID).Scan(&exists)
		if !exists {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("slack install state changed concurrently for %s", cw.ID)
	}
	if prevAppID != "" && prevAppID != appID {
		if _, err := tx.Exec(`DELETE FROM kv WHERE k IN (?, ?)`, "slack.manifest."+prevAppID, "slack.scopes."+prevAppID); err != nil {
			return "", err
		}
		if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, '1') ON CONFLICT (k) DO NOTHING`, "slack.retire."+prevAppID); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?,?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`,
		"slack.manifest."+appID, HashToken(string(m))); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if prevAppID != "" && prevAppID != appID {
		s.retireSlackBusy.Lock()
		s.retireSlackApp(prevAppID, tok)
		s.retireSlackBusy.Unlock()
	}
	s.S.Audit("slack", cw.ID, "slack-app", appID)
	return s.Set.PublicURL + "/slack/install/" + cw.ID, nil
}

func isSlackAppGone(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "app_not_found") || strings.Contains(err.Error(), "invalid_app_id"))
}

func (s *Server) retireSlackApp(appID, tok string) {
	if appID == "" || tok == "" {
		return
	}
	var inUse bool
	if err := s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM coworkers WHERE slack_app_id = ?)`, appID).Scan(&inUse); err != nil {
		return
	}
	if inUse {
		_, _ = s.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, "slack.retire."+appID)
		return
	}
	_, err := s.slackCall("apps.manifest.delete", tok, url.Values{"app_id": {appID}})
	if err == nil || isSlackAppGone(err) {
		_, _ = s.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, "slack.retire."+appID)
		return
	}
	if s.Log != nil {
		s.Log.Warn("retiring superseded Slack app failed", append([]any{"app_id", appID}, logErrorAttrs(err)...)...)
	}
}

func (s *Server) retirePendingSlackApps() {
	rows, err := s.S.DB.Query(`SELECT k FROM kv WHERE k LIKE 'slack.retire.%' ORDER BY k`)
	if err != nil {
		return
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(keys) == 0 {
		return
	}
	tok, err := s.configToken()
	if err != nil {
		return
	}
	for _, k := range keys {
		s.retireSlackApp(strings.TrimPrefix(k, "slack.retire."), tok)
	}
}

// SyncSlackApps brings the Slack apps Tahoma created up to date with Manifest, so a
// change to it (scopes, events, interactivity) reaches coworkers that already exist.
// serve runs it at start, so a deploy carries the change. Each app's manifest is
// remembered as "slack.manifest.<app>" (a sha256), and only apps whose manifest
// differs are updated; a failed update is tried again at the next start. Permissions
// it adds take effect only once a person reinstalls the app (needsReinstall). The
// root app, made by hand, is left alone.
func (s *Server) SyncSlackApps() {
	if s.S.KV("slack.config_token") == "" {
		return
	}
	cws, err := s.S.Coworkers()
	if err != nil {
		s.Log.Warn("slack app sync", "err", err)
		return
	}
	type item struct {
		id       string
		attempts int
		readyAt  time.Time
	}
	var queue []item
	for _, c := range cws {
		if _, _, stale, _ := s.staleManifest(c.ID); stale {
			queue = append(queue, item{id: c.ID})
		}
	}
	for len(queue) > 0 {
		if s.stopping != nil && s.stopping.Err() != nil {
			return
		}
		best := 0
		for i := 1; i < len(queue); i++ {
			if queue[i].readyAt.Before(queue[best].readyAt) {
				best = i
			}
		}
		cur := queue[best]
		queue = append(queue[:best], queue[best+1:]...)

		waitUntil := cur.readyAt
		if after := s.slackManifestAfter(); after.After(waitUntil) {
			waitUntil = after
		}
		if wait := waitUntil.Sub(s.now()); wait > 0 {
			if !s.sleepSlack(wait) {
				return
			}
		}

		// Read again under the claim: a change made while the sync waited is sent as it is now.
		err := s.syncSlackApp(cur.id)
		if err == nil {
			continue
		}
		var pace slackPaceError
		var rl *slackRateLimitError
		switch {
		case errors.As(err, &pace):
			cur.readyAt = pace.until
			queue = append(queue, cur)
			continue
		case errors.As(err, &rl):
			cur.attempts++
			if cur.attempts < maxSlackSyncAttempts {
				cur.readyAt = s.now().Add(rl.after)
				if after := s.slackManifestAfter(); after.After(cur.readyAt) {
					cur.readyAt = after
				}
				queue = append(queue, cur)
				continue
			}
		case errors.Is(err, errSlackBusy):
			cur.attempts++
			if cur.attempts < maxSlackSyncAttempts {
				backoff := min(5*time.Second<<uint(cur.attempts-1), slackClaimWait)
				cur.readyAt = s.now().Add(backoff)
				queue = append(queue, cur)
				continue
			}
		}
		s.Log.Warn("slack app not updated; trying again at the next start", "coworker", cur.id, "err", err)
	}
}

func (s *Server) sleepSlack(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	if s.stopping == nil {
		<-s.clock().After(d)
		return true
	}
	select {
	case <-s.stopping.Done():
		return false
	case <-s.clock().After(d):
		return true
	}
}

func (s *Server) slackManifestAfter() time.Time {
	ms, err := strconv.ParseInt(s.S.KV(slackManifestAfterKV), 10, 64)
	if err != nil || ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func bumpManifestAfterSQL(q sqlExecer, at time.Time) error {
	_, err := q.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)
		ON CONFLICT (k) DO UPDATE SET v = GREATEST(COALESCE(NULLIF(kv.v, ''), '0')::bigint, excluded.v::bigint)::text`,
		slackManifestAfterKV, strconv.FormatInt(at.UnixMilli(), 10))
	return err
}

// syncSlackApp sends the coworker id's Slack app its manifest, under the apps claim, if
// Tahoma last sent it another.
func (s *Server) syncSlackApp(id string) error {
	return s.withSlackClaimHeld(slackAppsClaim, func(claim slackClaim) error {
		cw, m, stale, err := s.staleManifest(id)
		if err != nil || !stale {
			return err
		}
		if after := s.slackManifestAfter(); s.now().Before(after) {
			return slackPaceError{until: after}
		}
		if err := s.updateSlackApp(claim, cw, m); err != nil {
			return err
		}
		s.reconcileSlackScopes(&cw, false)
		if s.needsReinstall(cw) {
			s.Log.Warn("slack app needs reinstalling for its new permissions", "coworker", cw.ID, "link", s.Set.PublicURL+"/slack/install/"+cw.ID)
		}
		return nil
	})
}

// staleManifest is the manifest of the coworker id's Slack app, and whether Tahoma made
// that app and last sent it another manifest.
func (s *Server) staleManifest(id string) (Coworker, []byte, bool, error) {
	cw, err := s.S.Coworker(id)
	if err != nil {
		return cw, nil, false, err
	}
	// Apps made with apps.manifest.create have a client id; the root's has none.
	if _, ok := s.S.Secret(cw.ID, "slack.client_id"); !ok || cw.SlackAppID == "" {
		return cw, nil, false, nil
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return cw, nil, true, err
	}
	m, _ := json.Marshal(s.Manifest(cw, cfg))
	var hash string
	err = s.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, "slack.manifest."+cw.SlackAppID).Scan(&hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return cw, nil, true, err
	}
	return cw, m, hash != HashToken(string(m)), nil
}

func (s *Server) reconcileSlackScopes(cw *Coworker, reloadOnConflict bool) {
	if cw.SlackState == string(SlackInstalled) && s.lacksScopes(*cw) {
		if ok, err := s.S.MarkSlackNeedsReinstall(cw.ID, SlackInstalled, s.nowUnix()); err == nil && ok {
			cw.SlackState = string(SlackNeedsReinstall)
		} else if reloadOnConflict {
			if reloaded, rerr := s.S.Coworker(cw.ID); rerr == nil {
				*cw = reloaded
			}
		}
	} else if cw.SlackState == string(SlackNeedsReinstall) && !s.lacksScopes(*cw) && s.S.KV("slack.scopes."+cw.SlackAppID) != "" {
		if ok, err := s.S.InstallCoworkerSlackApp(s.S.DB, cw.ID, SlackNeedsReinstall, cw.SlackBotUser, s.nowUnix()); err == nil && ok {
			cw.SlackState = string(SlackInstalled)
		} else if reloadOnConflict {
			if reloaded, rerr := s.S.Coworker(cw.ID); rerr == nil {
				*cw = reloaded
			}
		}
	}
}

func (s *Server) clearSlackManifest(appID string) {
	if _, err := s.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, "slack.manifest."+appID); err != nil {
		s.Log.Warn("clear cached slack manifest failed", "app_id", appID, "err", err)
	}
}

// slackAnswer is Slack's own refusal of a call (ok: false), which names what Slack
// objected to and nothing of Tahoma's.
type slackAnswer struct {
	method string
	code   string
	msg    string
}

func (e *slackAnswer) Error() string { return e.msg }

// slackManifestRefusal maps known apps.manifest.update validation codes to fixed messages
// written here. Other Slack methods (such as tooling.tokens.rotate) and non-validation
// errors return ("", false) so internal/auth/ops errors are logged and hidden.
func slackManifestRefusal(err error) (string, bool) {
	var answer *slackAnswer
	if !errors.As(err, &answer) || answer.method != "apps.manifest.update" {
		return "", false
	}
	switch answer.code {
	case "invalid_manifest":
		return "Slack refused the app manifest (invalid_manifest)", true
	}
	return "", false
}

// slackDeliveryRefusal marks explicit Slack channel/message/file delivery validation
// error codes as safe refusals for the caller; auth, rate-limit, and internal Slack
// failures remain unmarked so callers log and hide them behind request IDs.
func slackDeliveryRefusal(err error) error {
	var answer *slackAnswer
	if !errors.As(err, &answer) {
		return err
	}
	switch answer.code {
	case "is_archived", "channel_not_found", "not_in_channel", "msg_too_long", "too_many_attachments",
		"restricted_action", "user_not_found", "cant_dm_bot", "cannot_dm_bot", "file_uploads_disabled",
		"invalid_blocks", "invalid_blocks_format", "no_text", "too_many_users", "user_disabled":
		return forUserf("Slack refused %s (%s)", answer.method, answer.code)
	}
	return err
}

// updateSlackApp sends the manifest m to the coworker's Slack app, and remembers it as
// "slack.manifest.<app>". It checks lease ownership before calling Slack, bounds the
// request to the remaining lease, and clears any cached manifest hash if a write may
// have reached Slack after lease loss or connection failure so startup sync repairs it.
func (s *Server) updateSlackApp(claim slackClaim, cw Coworker, m []byte) error {
	if _, err := claim.stillValid(); err != nil {
		return err
	}
	tok, err := s.configToken()
	var ctx context.Context
	if err == nil {
		var cancel context.CancelFunc
		ctx, cancel, err = claim.context()
		if err == nil {
			defer cancel()
			_, err = s.slackCallContext(ctx, "apps.manifest.update", tok, url.Values{"app_id": {cw.SlackAppID}, "manifest": {string(m)}})
		}
	}
	if err != nil {
		var rl *slackRateLimitError
		if errors.As(err, &rl) {
			_ = bumpManifestAfterSQL(s.S.DB, s.now().Add(rl.after))
		}
		var apiErr *slackAPIError
		if ctx != nil && !errors.As(err, &apiErr) && rl == nil {
			s.clearSlackManifest(cw.SlackAppID)
		}
		if ctx != nil && errors.Is(context.Cause(ctx), errSlackBusy) {
			return errSlackBusy
		}
		return err
	}
	tx, err := s.S.DB.Begin()
	if err != nil {
		s.clearSlackManifest(cw.SlackAppID)
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			s.clearSlackManifest(cw.SlackAppID)
		}
	}()
	if err := claim.check(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?,?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`,
		"slack.manifest."+cw.SlackAppID, HashToken(string(m))); err != nil {
		return err
	}
	if err := bumpManifestAfterSQL(tx, s.now().Add(manifestUpdatePace)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	s.S.Audit("slack", cw.ID, "slack-app-update", cw.SlackAppID)
	return nil
}

// setSlackDisplayName sends the coworker's Slack app its manifest with the display name
// name, then saves the name as a revision by author, so a name Slack refuses is never
// saved. It holds slackAppsClaim, and reads the config under it.
func (s *Server) setSlackDisplayName(id, name, author string, run int64) error {
	return s.withSlackClaimHeld(slackAppsClaim, func(claim slackClaim) error {
		return s.setSlackDisplayNameClaimed(claim, id, name, author, run)
	})
}

func (s *Server) setSlackDisplayNameClaimed(claim slackClaim, id, name, author string, run int64) error {
	cw, err := s.S.Coworker(id)
	if err != nil {
		return coworkerErr(id, err)
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return err
	}
	cfg.DisplayName = name
	if err := validate(cfg); err != nil {
		return err
	}
	m, _ := json.Marshal(s.Manifest(cw, cfg))
	if err := s.updateSlackApp(claim, cw, m); err != nil {
		if msg, ok := slackManifestRefusal(err); ok {
			return forUserf("Slack did not take the display name: %s", msg)
		}
		return fmt.Errorf("Slack app update: %w", err)
	}
	if _, err := s.S.ReviseFrom(cw.ID, author, "display name "+name, cfg, cw.Revision, run); err != nil {
		return fmt.Errorf("Slack shows the new name, but saving it failed: %w", err)
	}
	return nil
}

// renamed is cfg, cw's config, as renaming cw to name with the Slack handle handle (none
// when empty) leaves it: a rename is a fresh identity, so it replaces any earlier handle
// and display name (as Store.Rename saves it). err is why cw can't be so renamed; whether
// another coworker has the name is nameTaken's to say.
func renamed(cw Coworker, cfg Config, name, handle string) (next Config, err error) {
	if cw.ID == "tahoma" {
		return cfg, forUser(errors.New("The root Slack app was made by hand and its config is in code: it can't be renamed"))
	}
	if Slug(name) == "" {
		return cfg, forUserf("name %q has no letters or digits", name)
	}
	if name == cw.Name && cfg.Handle == handle && cfg.DisplayName == "" {
		return cfg, forUserf("%s already has that name", cw.Name)
	}
	cfg.Handle, cfg.DisplayName = handle, ""
	return cfg, validate(cfg)
}

// renameCoworker gives the coworker id the name, and the Slack handle handle (none
// when empty), keeping its id (renamed), and returns what to tell the person. As
// setSlackDisplayName does, it sends the coworker's Slack app, if Tahoma made it, the
// new manifest before saving, so a name Slack refuses is never saved; a coworker
// without one takes the new name when CreateSlackApp makes it.
func (s *Server) renameCoworker(id, name, handle, author string, run int64) (msg string, err error) {
	err = s.withSlackClaimHeld(slackAppsClaim, func(claim slackClaim) error {
		msg, err = s.renameCoworkerClaimed(claim, id, name, handle, author, run)
		return err
	})
	return msg, err
}

func (s *Server) renameCoworkerClaimed(claim slackClaim, id, name, handle, author string, run int64) (string, error) {
	cw, err := s.S.Coworker(id)
	if err != nil {
		return "", coworkerErr(id, err)
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return "", err
	}
	name, handle = strings.TrimSpace(name), strings.TrimSpace(handle)
	next, err := renamed(cw, cfg, name, handle)
	if err != nil {
		return "", err
	}
	// Checked before Slack is, so Slack is rarely given a name Rename then refuses.
	if err := nameTaken(s.S.DB, name, cw.ID); err != nil {
		return "", err
	}
	old := cw.Name
	cw.Name = name
	_, ok := s.S.Secret(cw.ID, "slack.client_id")
	told := ok && cw.SlackAppID != ""
	var sent []byte
	if told {
		sent, _ = json.Marshal(s.Manifest(cw, next))
		if err := s.updateSlackApp(claim, cw, sent); err != nil {
			if msg, ok := slackManifestRefusal(err); ok {
				return "", forUserf("Slack did not take the name: %s", msg)
			}
			return "", fmt.Errorf("Slack app update: %w", err)
		}
	}
	// Slack shows the new name from here; SyncSlackApps puts back the saved one at the next
	// start if saving fails. The name and the identity settings are saved together, on top
	// of any revision saved while Slack was asked (Rename).
	saved, cfg, err := s.S.Rename(cw.ID, name, handle, author, "renamed from "+old, run)
	if err != nil {
		return "", fmt.Errorf("Slack may show the new name, but saving it failed: %w", err)
	}
	// A revision saved meanwhile may have changed what else the manifest holds (the
	// description, scopes): send the saved one, or SyncSlackApps does at the next start.
	if told {
		if m, _ := json.Marshal(s.Manifest(saved, cfg)); !bytes.Equal(m, sent) {
			if err := s.updateSlackApp(claim, saved, m); err != nil {
				s.Log.Warn("slack app not updated after rename; trying again at the next start", append([]any{"coworker", cw.ID}, s.logErrorAttrsFor(cw.ID, err)...)...)
			}
		}
	}
	s.S.Audit(author, cw.ID, "rename", old+" → "+name)
	msg := fmt.Sprintf("Renamed %s to %s.", old, name)
	if name == old { // only the handle or display name changed
		msg = fmt.Sprintf("%s's Slack display name will be %s.", name, botDisplayName(cw, next))
		if told {
			msg = fmt.Sprintf("%s's Slack display name is now %s.", name, botDisplayName(cw, next))
		}
	}
	if told {
		msg += " Slack shows it within a minute."
	}
	return msg, nil
}

// runFile reads the file at p, at most maxAttachment bytes, in the sandbox of the run's
// turn, for a tool that sends it to Slack (update_profile's picture, post_file).
func (s *Server) runFile(ctx context.Context, run Run, p string) ([]byte, error) {
	sb, err := s.runSandbox(ctx, run)
	if err != nil {
		return nil, err
	}
	return readFile(ctx, sb, p, maxAttachment)
}

// runSandbox is the sandbox of the run's turn: the one the turn recorded, which is the old
// one while a move to another provider waits. For a run in a dedicated goal placement, it
// resolves the pinned goal_placements row directly so a mid-goal coworker config change
// never redirects tool calls to the permanent coworker's sandbox or new provider.
func (s *Server) runSandbox(ctx context.Context, run Run) (sandbox.Sandbox, error) {
	cfg, err := s.S.Config(run.Coworker, run.Revision)
	if err != nil {
		return nil, err
	}
	if run.GoalID != 0 {
		if gp, found, gerr := s.S.GoalPlacement(run.GoalID, run.Coworker, run.PlacementIndex); gerr != nil {
			return nil, gerr
		} else if found {
			p, err := s.provider(gp.Provider)
			if err != nil {
				return nil, err
			}
			return p.Ensure(ctx, sandbox.Spec{
				Name:  cmp.Or(run.Sandbox, gp.ExternalName),
				Image: gp.Image,
				Keep:  cfg.keep(),
			})
		}
	}
	name := run.Sandbox
	if name == "" {
		cw, err := s.S.Coworker(run.Coworker)
		if err != nil {
			return nil, err
		}
		name = s.externalName(cw)
	}
	_, sb, err := s.current(ctx, run.Coworker, run.SandboxID, cfg, sandbox.Spec{Name: name, Image: cfg.Image, Keep: cfg.keep()})
	return sb, err
}

// postFile posts the file at p in the run's sandbox to the run's Slack conversation, with
// comment, in Slack's three steps: an upload URL, the bytes sent there, then the share.
// token is the run's bearer token.
func (s *Server) postFile(ctx context.Context, run Run, token, p, comment string) error {
	conv, err := s.S.ConversationByID(run.Conversation)
	if err != nil {
		return err
	}
	if conv.Channel == "" {
		return forUser(errors.New("this conversation is not in Slack"))
	}
	data, err := s.runFile(ctx, run, p)
	if err != nil {
		return err
	}
	name := path.Base(p)
	// What goes to Slack is scanned as askChoice scans its question, the turn's own token
	// included: the file's name, the comment, and the file when it is text. A hit is
	// withheld and, unless it is only the turn's own token, flags the run.
	sc, err := s.toolScanner(run, token)
	if err != nil {
		return err
	}
	scanned := name + "\n" + comment
	if utf8.Valid(data) {
		scanned += "\n" + string(data)
	}
	if _, hits := sc.maskText(scanned); len(hits) > 0 {
		msg := fmt.Sprintf("not posted: it holds a credential (%s)", strings.Join(hits, ", "))
		if s.flag(run, hits) {
			msg += "; a person should decide whether to revoke it"
		}
		return forUser(errors.New(msg))
	}
	tok, err := s.botToken(run.Coworker)
	if err != nil {
		return err
	}
	comment = s.outboundText(run.Coworker, comment)
	thread := conv.SlackThread()
	// A scheduled run's conversation has a placeholder thread until its first post, which
	// becomes the thread, as askChoice's question does, so the files after it and the
	// answer go there. The first file's comment, or its name, is that post.
	if conv.isScheduledPlaceholder() {
		ts, err := s.slackPost(run.Coworker, conv.Channel, "", cmp.Or(comment, name))
		if err != nil {
			return slackDeliveryRefusal(err)
		}
		// Another post may have started the thread meanwhile: the file goes there.
		if thread, err = s.S.AdoptThread(conv.ID, conv.Thread, ts); err != nil {
			return err
		}
		comment = ""
	}
	out, err := s.slackCall("files.getUploadURLExternal", tok, url.Values{"filename": {name}, "length": {strconv.Itoa(len(data))}})
	if err != nil {
		return slackDeliveryRefusal(err)
	}
	uploadURL, _ := out["upload_url"].(string)
	id, _ := out["file_id"].(string)
	resp, err := s.httpClient().Post(uploadURL, "application/octet-stream", bytes.NewReader(data))
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("Slack refused the upload (%s)", resp.Status)
	}
	files, _ := json.Marshal([]map[string]string{{"id": id, "title": name}})
	params := url.Values{"files": {string(files)}, "channel_id": {conv.Channel}}
	if thread != "" {
		params.Set("thread_ts", thread)
	}
	if comment != "" {
		params.Set("initial_comment", comment)
	}
	_, err = s.slackCall("files.completeUploadExternal", tok, params)
	if err == nil && run.TriggerKind == "watch" {
		s.S.SetKV(fmt.Sprintf("posted.%d", conv.ID), "1") // InThread
	}
	return slackDeliveryRefusal(err)
}

// setSlackPicture makes the picture at p in the run's sandbox the icon of the coworker's
// Slack app, which Slack shows beside its messages.
func (s *Server) setSlackPicture(ctx context.Context, run Run, cw Coworker, p string) error {
	data, err := s.runFile(ctx, run, p)
	if err != nil {
		return err
	}
	icon, err := slackIcon(data)
	if err != nil {
		return err
	}
	tok, err := s.configToken()
	if err == nil {
		_, err = s.slackUpload("apps.icon.set", tok, url.Values{"app_id": {cw.SlackAppID}}, "icon.png", icon)
	}
	if err != nil {
		return err
	}
	s.S.Audit("slack", cw.ID, "slack-app-icon", cw.SlackAppID)
	s.rememberPicture(cw.ID, cw.SlackBotUser)
	return nil
}

// rememberPicture stores the link to the picture Slack shows for a coworker's bot user,
// users.info's image_192, as "slack.picture.<bot user>"; the dashboard shows it beside the
// coworker's name. At 192 pixels square, the 72-pixel picture on the coworker's page
// stays sharp on a 2x screen.
func (s *Server) rememberPicture(coworker, botUser string) {
	tok, err := s.botToken(coworker)
	var out map[string]any
	if err == nil {
		out, err = s.slackCall("users.info", tok, url.Values{"user": {botUser}})
	}
	u, _ := out["user"].(map[string]any)
	p, _ := u["profile"].(map[string]any)
	if link, _ := p["image_192"].(string); link != "" {
		s.S.SetKV("slack.picture."+botUser, link)
	} else {
		s.Log.Warn("Slack gave no picture for a coworker", "coworker", coworker, "err", err)
	}
}

// maxPicturePixels bounds the pictures slackIcon decodes. Decoding takes memory by the
// pixel, not by the size of the file, and a small PNG can claim a huge picture.
const maxPicturePixels = 40_000_000

// slackIcon makes a PNG, JPEG or GIF into what apps.icon.set takes, a square of 512 to
// 2000 pixels: its middle square, scaled to 512.
func slackIcon(data []byte) ([]byte, error) {
	conf, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, forUserf("not a PNG, JPEG or GIF picture (%v)", err)
	}
	if conf.Width*conf.Height > maxPicturePixels {
		return nil, forUserf("the picture is %dx%d; scale it under %d million pixels first", conf.Width, conf.Height, maxPicturePixels/1_000_000)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, forUserf("the picture could not be read (%v)", err)
	}
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	x0, y0 := b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2
	const n = 512
	dst := image.NewRGBA64(image.Rect(0, 0, n, n))
	// Each pixel is the mean of the source pixels it covers, at least one of them.
	for y := range n {
		sy0, sy1 := y0+y*side/n, y0+max((y+1)*side/n, y*side/n+1)
		for x := range n {
			sx0, sx1 := x0+x*side/n, x0+max((x+1)*side/n, x*side/n+1)
			var r, g, bl, a, c uint64
			for sy := sy0; sy < sy1; sy++ {
				for sx := sx0; sx < sx1; sx++ {
					pr, pg, pb, pa := src.At(sx, sy).RGBA()
					r, g, bl, a, c = r+uint64(pr), g+uint64(pg), bl+uint64(pb), a+uint64(pa), c+1
				}
			}
			dst.SetRGBA64(x, y, color.RGBA64{R: uint16(r / c), G: uint16(g / c), B: uint16(bl / c), A: uint16(a / c)})
		}
	}
	var out bytes.Buffer
	err = png.Encode(&out, dst)
	return out.Bytes(), err
}

// lacksScopes reports whether an app's recorded granted scopes lack any scope in botScopesFor(cfg).
// An app with no recorded scopes counts as complete when ScopeConversations is off
// (legacy installs before scope tracking), but requires reinstall when ScopeConversations
// is enabled so managed coworker apps without recorded grants can obtain the scoping scopes.
func (s *Server) lacksScopes(cw Coworker) bool {
	raw := strings.TrimSpace(s.S.KV("slack.scopes." + cw.SlackAppID))
	if raw == "" {
		if s.Set.ScopeConversations && cw.SlackAppID != "" && cw.SlackInstalled() {
			_, hasClient := s.S.Secret(cw.ID, "slack.client_id")
			return hasClient
		}
		return false
	}
	granted := strings.Split(raw, ",")
	cfg, _ := s.S.Config(cw.ID, cw.Revision)
	for _, sc := range s.botScopesFor(cfg) {
		if !slices.Contains(granted, sc) {
			return true
		}
	}
	return false
}

// needsReinstall reports whether an installed app was granted fewer bot scopes than
// Manifest asks for now; only a person reinstalling it grants the rest. handleOAuth
// records the scopes each install granted; an app with no record counts as complete
// unless its persisted slack_state is explicitly needs_reinstall.
func (s *Server) needsReinstall(cw Coworker) bool {
	if !cw.SlackInstalled() {
		return false
	}
	if cw.SlackState == string(SlackNeedsReinstall) && s.S.KV("slack.scopes."+cw.SlackAppID) == "" {
		return true
	}
	return s.lacksScopes(cw)
}

func installOriginMismatch(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	return err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host)
}

// installCrossSite reports whether r looks cross-site (Fetch Metadata or Origin mismatch)
// so browsers' ambient ALB cookies on third-party pages cannot spend a user's install quota.
func installCrossSite(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return true
	}
	return installOriginMismatch(r)
}

// installBlockedSubresource blocks non-navigation cross-site subresource loads (e.g. <img>, fetch)
// and cross-origin Fetch/XHR calls before they spend quota or consume/allocate state.
func installBlockedSubresource(r *http.Request) bool {
	if installOriginMismatch(r) {
		return true
	}
	mode := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")))
	return installCrossSite(r) && mode != "" && mode != "navigate"
}

// handleInstall redirects to Slack's consent page with a state bound to the coworker.
func (s *Server) handleInstall(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	if installBlockedSubresource(r) {
		http.Error(w, "cross-site install request blocked", http.StatusForbidden)
		return
	}
	id := r.PathValue("coworker")
	if id == "" || len(id) > 128 || !validLookupText(id) {
		http.Error(w, "unknown coworker", http.StatusBadRequest)
		return
	}
	var installer string
	if !installCrossSite(r) {
		switch s.Set.AuthMode() {
		case "alb":
			if r.Header.Get("X-Amzn-Oidc-Data") != "" {
				if !s.installOIDCLookups.allow(s.installClientKey(r), 120, 1200, time.Now()) {
					w.Header().Set("Retry-After", "60")
					http.Error(w, "too many install attempts; try again in a minute", http.StatusTooManyRequests)
					return
				}
				releaseVerify, verifyOK := s.installVerifyGate.acquire(16)
				if !verifyOK {
					w.Header().Set("Retry-After", "5")
					http.Error(w, "too many concurrent install attempts; try again in a moment", http.StatusServiceUnavailable)
					return
				}
				u, authErr := s.cachedAlbUser(r)
				releaseVerify()
				if authErr == nil && u.Email != "" {
					installer = u.Email
				}
			}
		case "oidc":
			if c, err := r.Cookie(s.oidcSessionCookieName()); err == nil && c.Value != "" {
				if u, authErr := s.oidcSessionUser(r); authErr == nil && u.Email != "" {
					installer = u.Email
				}
			}
		}
	}
	var allowed bool
	if installer != "" {
		allowed = s.authInstallInit.allow(installer, 40, 200, time.Now())
	} else {
		allowed = s.installInitiations.allow(s.installClientKey(r), 20, 240, time.Now())
	}
	if !allowed {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many install attempts; try again in a minute", http.StatusTooManyRequests)
		return
	}
	var releaseInstallGate func()
	var gateOK bool
	if installer != "" {
		releaseInstallGate, gateOK = s.authInstallTxGate.acquire(16)
	} else {
		releaseInstallGate, gateOK = s.installTxGate.acquire(16)
	}
	if !gateOK {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many concurrent install attempts; try again in a moment", http.StatusServiceUnavailable)
		return
	}
	defer releaseInstallGate()
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	cw, err := s.S.CoworkerContext(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "this coworker has no Slack app", http.StatusNotFound)
			return
		}
		s.hideOrSkipCanceled(w, r, "could not look up coworker", err)
		return
	}
	clientID, ok, err := s.S.secretWithContext(ctx, cw.ID, "slack.client_id")
	if err != nil {
		s.hideOrSkipCanceled(w, r, "could not look up coworker", err)
		return
	}
	if !ok {
		http.Error(w, "this coworker has no Slack app", http.StatusNotFound)
		return
	}
	cfg, err := s.S.ConfigContext(ctx, cw.ID, cw.Revision)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.hideOrSkipCanceled(w, r, "could not look up coworker", err)
		return
	}
	exp := time.Now().Add(30 * time.Minute).Unix()
	state, _ := RandomToken()
	if installer != "" {
		// Sign authenticated install states (with expiry + opaque actor id) so /slack/oauth
		// can reject expired replays and isolate lookup quota without touching Postgres.
		state = s.signAuthInstallState(state, exp, installer)
	}
	// Anyone can open an install link, so its state expires and is reaped (sched.go).
	// When started cleanly by a signed-in user, bind that account to the state so the
	// callback charges the initiating account rather than ambient callback cookies.
	if err := s.S.putPendingAction(ctx, pendingSlackInstall, state, cw.ID, installer, map[string]any{"app_id": cw.SlackAppID}, exp); err != nil {
		s.hideOrSkipCanceled(w, r, "could not start Slack install", err)
		return
	}
	q := url.Values{"client_id": {clientID}, "scope": {strings.Join(s.botScopesFor(cfg), ",")},
		"redirect_uri": {s.Set.PublicURL + "/slack/oauth"}, "state": {state}}
	http.Redirect(w, r, "https://slack.com/oauth/v2/authorize?"+q.Encode(), http.StatusFound)
}

// botScopesFor returns the bot scopes a coworker's app asks for under this server's settings.
func (s *Server) botScopesFor(cfg Config) []string {
	return botScopesWith(cfg, s != nil && s.Set.ScopeConversations)
}

// botScopes are the bot scopes a coworker's app asks for with config cfg.
func botScopes(cfg Config) []string {
	return botScopesWith(cfg, false)
}

func botScopesWith(cfg Config, scopeConversations bool) []string {
	sc := []string{
		// assistant:write: without it Slack doesn't label the app an agent (Manifest).
		"app_mentions:read", "assistant:write", "chat:write", "channels:history", "channels:join", "channels:read",
		// Downloads the files people post (attachFiles) and posts a coworker's (postFile).
		"files:read", "files:write",
		"groups:history", "im:history", "im:read", "im:write", "mpim:history", "reactions:write", "users:read",
	}
	if cfg.hasAsker() || scopeConversations {
		sc = append(sc, askerScopes...)
	}
	return sc
}

// askerScopes are the bot scopes asked for by a coworker with an asker connection or when
// TAHOMA_SCOPE_CONVERSATIONS is enabled: the person's email (users.lookupByEmail / users.info),
// and conversations.info / conversations.members on private channels and group DMs.
var askerScopes = []string{"users:read.email", "groups:read", "mpim:read"}

func (s *Server) handleOAuth(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	// Slack's consent flow redirects via cross-site GET navigation (and may keep Origin: null
	// across its form POST redirect), so only block non-navigation subresource loads here.
	if mode := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode"))); mode != "" && mode != "navigate" {
		http.Error(w, "cross-site install request blocked", http.StatusForbidden)
		return
	}
	if len(r.URL.RawQuery) > 4<<10 {
		http.Error(w, "unknown, used or expired install link", 400)
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" || len(state) > 128 || !validLookupText(state) {
		http.Error(w, "unknown, used or expired install link", 400)
		return
	}
	code := q.Get("code")
	id, expectedAppID, ok := s.claimOAuthState(w, r, state, code, q.Get("error"))
	if !ok {
		return
	}
	installFail := func(err error) {
		s.hideError(w, r, http.StatusBadGateway, slackInstallFailedMsg, err)
	}
	cwPre, err := s.S.Coworker(id)
	if err != nil {
		installFail(err)
		return
	}
	if expectedAppID != "" && cwPre.SlackAppID != expectedAppID {
		s.hideError(w, r, http.StatusConflict, "This install link is for an older Slack app. Install the current one from the coworker's page.",
			fmt.Errorf("oauth install link app %q superseded by %q", expectedAppID, cwPre.SlackAppID))
		return
	}
	clientID, _ := s.S.Secret(id, "slack.client_id")
	clientSecret, _ := s.S.Secret(id, "slack.client_secret")
	out, err := s.slackCall("oauth.v2.access", "", url.Values{"client_id": {clientID}, "client_secret": {clientSecret},
		"code": {code}, "redirect_uri": {s.Set.PublicURL + "/slack/oauth"}})
	if err != nil {
		if reason, routine := slackInstallRejection(err); routine {
			if counts, emit := s.installRefusals.record(reason, time.Now()); emit {
				s.Log.Warn("slack install rejected", "counts", counts)
			}
			http.Error(w, slackInstallFailedMsg, http.StatusBadGateway)
			return
		}
		installFail(err)
		return
	}
	team, _ := out["team"].(map[string]any)
	if teamID, _ := team["id"].(string); !s.slackTeamOK(teamID) {
		http.Error(w, "this app can only be installed in Tahoma's own Slack workspace", http.StatusForbidden)
		return
	}
	tok, _ := out["access_token"].(string)
	botUser, _ := out["bot_user_id"].(string)
	scope, _ := out["scope"].(string)
	cw, err := s.S.Coworker(id)
	if err != nil {
		installFail(err)
		return
	}
	txCtx, txCancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer txCancel()
	tx, err := s.S.DB.BeginTx(txCtx, nil)
	if err != nil {
		installFail(err)
		return
	}
	defer tx.Rollback()
	var curState, curAppID string
	if err := tx.QueryRowContext(txCtx, `SELECT slack_state, coalesce(slack_app_id, '') FROM coworkers WHERE id = ? FOR UPDATE`, id).Scan(&curState, &curAppID); err != nil {
		installFail(err)
		return
	}
	if expectedAppID != "" && curAppID != expectedAppID {
		s.hideError(w, r, http.StatusConflict, "This install link is for an older Slack app. Install the current one from the coworker's page.",
			fmt.Errorf("oauth callback app %q superseded by %q", expectedAppID, curAppID))
		return
	}
	wasInstalled := SlackInstallState(curState) == SlackInstalled || SlackInstallState(curState) == SlackNeedsReinstall
	if err := s.S.setSecret(tx, id, "slack.bot_token", tok); err != nil {
		installFail(err)
		return
	}
	if _, err := tx.ExecContext(txCtx, `INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`,
		"slack.scopes."+cw.SlackAppID, scope); err != nil {
		installFail(err)
		return
	}
	ok, err = s.S.InstallCoworkerSlackApp(tx, id, SlackInstallState(curState), botUser, s.nowUnix())
	if err != nil || !ok {
		installFail(cmp.Or(err, errors.New("slack install state conflict")))
		return
	}
	if err := tx.Commit(); err != nil {
		installFail(err)
		return
	}
	if updated, uerr := s.S.Coworker(id); uerr == nil && s.lacksScopes(updated) {
		_, _ = s.S.MarkSlackNeedsReinstall(id, SlackInstalled, s.nowUnix())
	}
	s.S.Audit("slack", id, "installed", botUser)
	s.rememberPicture(id, botUser)
	cfg, _ := s.S.Config(id, cw.Revision)
	// Reinstalling, to grant new permissions, finds the bot already in its channel;
	// joining would greet the channel again.
	if cfg.Channel != "" && !wasInstalled {
		if err := s.joinChannel(id, cfg.Channel); err != nil {
			s.Log.Warn("join channel", "coworker", id, "err", err)
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "%s is installed. You can close this tab and mention @%s in Slack.", cw.Name, Slug(cmp.Or(cfg.Handle, cw.Name)))
}

// hideOrSkipCanceled skips error-level logs when the HTTP caller disconnected, while still
// logging actual database failures and server-side lookup deadlines.
func (s *Server) hideOrSkipCanceled(w http.ResponseWriter, r *http.Request, msg string, err error) {
	if r.Context().Err() != nil {
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}
	s.hideError(w, r, http.StatusServiceUnavailable, msg, err)
}

func (s *Server) signAuthInstallState(nonce string, exp int64, installer string) string {
	payload := fmt.Sprintf("a.%s.%d.%s", nonce, exp, s.S.SignToken("slack.install.actor", installer)[:16])
	return payload + "." + s.S.SignToken("slack.install.auth", payload)
}

func (s *Server) signedAuthInstallActor(state string, nowUnix int64) (actorID string, signed, expired bool) {
	dot := strings.LastIndexByte(state, '.')
	if dot <= 0 {
		return "", false, false
	}
	payload, sig := state[:dot], state[dot+1:]
	if !strings.HasPrefix(payload, "a.") {
		return "", false, false
	}
	parts := strings.SplitN(payload[2:], ".", 4)
	if len(parts) != 3 || len(parts[0]) != 48 || len(parts[2]) != 16 {
		return "", false, false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || !s.S.VerifyToken("slack.install.auth", payload, sig) {
		return "", false, false
	}
	if nowUnix > exp {
		return "", true, true
	}
	return parts[2], true, false
}

const slackInstallFailedMsg = "Slack did not finish installing the app. Install it again from the coworker's page."

// claimOAuthState serializes state validation, exchange quota admission, and single-use
// consumption under a row lock so duplicate callbacks cannot overcharge shared buckets,
// while rolling back on 429 so the valid state stays retryable.
func (s *Server) claimOAuthState(w http.ResponseWriter, r *http.Request, state, code, queryErr string) (string, string, bool) {
	now := time.Now()
	actorID, signed, expired := s.signedAuthInstallActor(state, now.Unix())
	if expired {
		http.Error(w, "unknown, used or expired install link", 400)
		return "", "", false
	}
	var lookupAdmitted bool
	if signed {
		lookupAdmitted = s.authOAuthLookups.allow(actorID, 60, 1200, now)
	} else {
		lookupAdmitted = s.oauthLookups.allow(s.installClientKey(r), 120, 1200, now)
	}
	if !lookupAdmitted {
		if counts, emit := s.installRefusals.record("rate_limited", now); emit {
			s.Log.Warn("slack install rejected", "counts", counts)
		}
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many Slack install attempts; try again in a minute", http.StatusTooManyRequests)
		return "", "", false
	}
	var releaseTxGate func()
	var gateOK bool
	if signed {
		releaseTxGate, gateOK = s.authOAuthTxGate.acquire(16)
	} else {
		releaseTxGate, gateOK = s.oauthTxGate.acquire(16)
	}
	if !gateOK {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many concurrent Slack install attempts; try again in a moment", http.StatusServiceUnavailable)
		return "", "", false
	}
	defer releaseTxGate()
	failDB := func(err error) (string, string, bool) {
		s.hideOrSkipCanceled(w, r, slackInstallFailedMsg, err)
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return failDB(err)
	}
	defer tx.Rollback()
	stateHash := HashToken(state)
	var id, installer, payloadRaw string
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT coworker, person, expires_at, payload::text FROM pending_actions WHERE token_hash = ? AND kind = ? AND spent_at IS NULL FOR UPDATE`,
		stateHash, pendingSlackInstall).Scan(&id, &installer, &n, &payloadRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "unknown, used or expired install link", 400)
			return "", "", false
		}
		return failDB(err)
	}
	var meta struct {
		AppID string `json:"app_id"`
	}
	_ = json.Unmarshal([]byte(payloadRaw), &meta)
	spendAndCommit := func() bool {
		if _, err := tx.ExecContext(ctx, `UPDATE pending_actions SET spent_at = ? WHERE token_hash = ? AND kind = ? AND spent_at IS NULL`,
			time.Now().Unix(), stateHash, pendingSlackInstall); err != nil {
			failDB(err)
			return false
		}
		if err := tx.Commit(); err != nil {
			failDB(err)
			return false
		}
		return true
	}
	if id == "" || time.Now().Unix() > n {
		if spendAndCommit() {
			http.Error(w, "unknown, used or expired install link", 400)
		}
		return "", "", false
	}
	if code == "" || queryErr != "" {
		if !spendAndCommit() {
			return "", "", false
		}
		reason := "missing_code"
		if queryErr != "" {
			reason = "oauth_denied"
		}
		if counts, emit := s.installRefusals.record(reason, time.Now()); emit {
			s.Log.Warn("slack install rejected", "counts", counts)
		}
		http.Error(w, slackInstallFailedMsg, http.StatusBadGateway)
		return "", "", false
	}
	var admitted bool
	if installer != "" {
		admitted = s.authInstallExchanges.allow(installer, 20, 100, time.Now())
	} else {
		admitted = s.installExchanges.allow(s.installClientKey(r), 10, 120, time.Now())
	}
	if !admitted {
		tx.Rollback()
		if counts, emit := s.installRefusals.record("rate_limited", time.Now()); emit {
			s.Log.Warn("slack install rejected", "counts", counts)
		}
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many Slack install attempts; try again in a minute", http.StatusTooManyRequests)
		return "", "", false
	}
	if !spendAndCommit() {
		return "", "", false
	}
	return id, meta.AppID, true
}

// joinChannel joins a public channel by id or #name, and says hello.
func (s *Server) joinChannel(coworker, channel string) error {
	tok, err := s.botToken(coworker)
	if err != nil {
		return err
	}
	id := strings.TrimPrefix(channel, "#")
	if !isChannelID(id) {
		id, err = s.channelID(tok, id)
		if err != nil {
			return err
		}
	}
	if _, err := s.slackCall("conversations.join", tok, url.Values{"channel": {id}}); err != nil {
		if isPrivateChannelJoinRefusal(err) {
			s.Log.Warn("join channel refused", append([]any{"coworker", coworker, "channel", id}, logErrorAttrs(err)...)...)
			return forUser(errors.New("only public channels can be joined automatically; invite the bot to private ones"))
		}
		return err
	}
	cw, _ := s.S.Coworker(coworker)
	_, err = s.slackPost(coworker, id, "", fmt.Sprintf("Hi, I'm %s. Mention me to ask for something.", cw.Name))
	return err
}

// isChannelID reports whether s is a Slack channel's id (C… or G…, in capitals) rather
// than its name, which Slack keeps in lowercase.
func isChannelID(s string) bool {
	return len(s) > 1 && (s[0] == 'C' || s[0] == 'G') && strings.ToUpper(s) == s
}

func (s *Server) channelID(tok, name string) (string, error) {
	cursor := ""
	for i := 0; i < 20; i++ {
		out, err := s.slackCall("conversations.list", tok, url.Values{"limit": {"1000"}, "exclude_archived": {"true"}, "cursor": {cursor}})
		if err != nil {
			return "", err
		}
		chans, _ := out["channels"].([]any)
		for _, c := range chans {
			m, _ := c.(map[string]any)
			if m["name"] == name {
				return m["id"].(string), nil
			}
		}
		meta, _ := out["response_metadata"].(map[string]any)
		cursor, _ = meta["next_cursor"].(string)
		if cursor == "" {
			break
		}
	}
	return "", forUserf("no public channel #%s; if it is private, invite the bot to it", name)
}

func slackInstallRejection(err error) (string, bool) {
	var answer *slackAnswer
	if !errors.As(err, &answer) || answer.method != "oauth.v2.access" {
		return "", false
	}
	switch answer.code {
	case "invalid_code", "missing_code", "invalid_grant", "bad_redirect_uri", "redirect_uri_mismatch", "bad_verification_code", "invalid_arguments", "code_already_used", "access_denied", "oauth_authorization_url_mismatch":
		return answer.code, true
	}
	return "", false
}

func isPrivateChannelJoinRefusal(err error) bool {
	var answer *slackAnswer
	if !errors.As(err, &answer) || answer.method != "conversations.join" {
		return false
	}
	switch answer.code {
	case "channel_not_found", "method_not_supported_for_channel_type", "not_in_channel", "is_private":
		return true
	}
	return false
}

type inflightGate struct {
	mu     sync.Mutex
	active int
}

func (g *inflightGate) acquire(max int) (func(), bool) {
	g.mu.Lock()
	if g.active >= max {
		g.mu.Unlock()
		return nil, false
	}
	g.active++
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.active--
			g.mu.Unlock()
		})
	}, true
}

type installLimiter struct {
	mu      sync.Mutex
	window  time.Time
	total   int
	byScope map[string]int
}

func (l *installLimiter) allow(scope string, maxPerWindow, maxTotal int, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.window.IsZero() || now.Sub(l.window) >= time.Minute {
		l.window = now
		l.total = 0
		l.byScope = map[string]int{}
	}
	if l.total >= maxTotal || l.byScope[scope] >= maxPerWindow {
		return false
	}
	// Bound cardinality under distributed floods without rejecting new callers' IPs.
	if _, seen := l.byScope[scope]; !seen && len(l.byScope) >= 4096 {
		for k := range l.byScope {
			delete(l.byScope, k)
			break
		}
	}
	l.total++
	l.byScope[scope]++
	return true
}

func (s *Server) installClientKey(r *http.Request) string {
	// Key strictly by TCP peer address so caller-supplied X-Forwarded-For headers cannot
	// forge another client's bucket or evade quotas.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		if ip := net.ParseIP(host); ip != nil {
			return ip.String()
		}
		return host
	}
	return r.RemoteAddr
}

// slackLabel formats a user or channel for plain text. Routing, permissions and
// Slack's native mentions use the original ID.
func slackLabel(id, name string) string {
	if id == "" || id == name {
		return name
	}
	if name == "" {
		return id
	}
	return name + " (" + id + ")"
}

type slackDirectory map[string]string

func (names slackDirectory) label(id string) string { return slackLabel(id, names[id]) }

// slackNames reads the names Tahoma already learned from Slack. User and
// channel IDs have distinct prefixes, so callers can look either up by ID.
func (s *Server) slackNames() slackDirectory {
	names := slackDirectory{}
	rows, err := s.S.DB.Query(`SELECT split_part(k, '.', 3), v FROM kv WHERE k LIKE 'slack.name.%' OR k LIKE 'slack.channel.%'`)
	if err != nil {
		return names
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			names[id] = name
		}
	}
	return names
}

// slackMentionID finds the user and channel IDs in Slack mentions, labeled or not.
var slackMentionID = regexp.MustCompile(`<[@#]([UWCGD][A-Z0-9]{1,40})[|>]`)

// jsonAngles writes a JSON text's escaped < and > (\u003c, \u003e) as they read.
var jsonAngles = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">")

// mentionIDs is the user and channel IDs texts mention, each once, in the order they come. A
// text may be JSON, as a stored event is, with < and > written as \u003c and \u003e. It reads
// at most mentionsRead mentions across texts: a sandbox can fill an event with them, and a
// page needs far fewer names than that. Each ID is a copy, not a piece of the text, so a caller
// that keeps one (the stream remembers what it sent) doesn't keep the text.
func mentionIDs(texts ...string) []string {
	var ids []string
	seen := map[string]bool{}
	left := mentionsRead
	for _, t := range texts {
		if left <= 0 {
			break
		}
		if !strings.Contains(t, "<@") && !strings.Contains(t, "<#") && !strings.Contains(t, `\u003c`) {
			continue
		}
		ms := slackMentionID.FindAllStringSubmatch(jsonAngles.Replace(t), left)
		left -= len(ms)
		for _, m := range ms {
			if !seen[m[1]] {
				id := strings.Clone(m[1])
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// mentionsRead bounds the mentions mentionIDs reads in one call.
const mentionsRead = 2000

// namesOf is the names Tahoma has for ids, users' and channels', read for those ids only, so
// a page that shows texts as Slack does (with names, not IDs) gets the names it needs and not
// the whole directory. An ID Tahoma has no name for is left out.
func (s *Server) namesOf(ids []string) map[string]string {
	out := map[string]string{}
	if len(ids) == 0 {
		return out
	}
	keys := make([]any, 0, 2*len(ids))
	for _, id := range ids {
		keys = append(keys, "slack.name."+id, "slack.channel."+id)
	}
	rows, err := s.S.DB.Query(`SELECT split_part(k, '.', 3), v FROM kv WHERE k IN (`+strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")+`)`, keys...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil && name != "" {
			out[id] = name
		}
	}
	return out
}

// Slack already labels mentions such as <#C123|general>. Add the cached name
// to unlabeled mentions in prompts, keeping Slack's syntax available for replies.
var slackMention = regexp.MustCompile(`<(?:@[UW]|#[CGD])[A-Z0-9]+>`)

func (names slackDirectory) withNames(text string) string {
	return slackMention.ReplaceAllStringFunc(text, func(mention string) string {
		if name := names[mention[2:len(mention)-1]]; name != "" {
			return name + " " + mention
		}
		return mention
	})
}

// rememberChannel asks Slack, with the coworker's app, what the dashboard should call
// channel id, and keeps the answer as "slack.channel.<id>": "#name", "DM" for a direct
// message, or "private channel" when Slack refuses its details because the app lacks
// groups:read or mpim:read, which Manifest doesn't ask for: the channel is private, or a
// group DM. A refusal for another scope says nothing about the channel (an app installed
// before Manifest asked for channels:read, or the root app, made by hand, may lack it),
// so like any other failure it keeps nothing, and a name stored before stays.
func (s *Server) rememberChannel(coworker, id string) {
	if id == "" {
		return
	}
	tok, err := s.botToken(coworker)
	if err != nil {
		return
	}
	ch, out, err := s.fetchChannelInfo(context.Background(), tok, id)
	var name string
	if ch.Name != "" {
		name = "#" + ch.Name
	} else if ch.IsIM {
		name = "DM"
	} else if out["error"] == "missing_scope" && (out["needed"] == "groups:read" || out["needed"] == "mpim:read") {
		name = "private channel"
	} else {
		s.Log.Warn("Slack gave no name for a channel", "coworker", coworker, "channel", id, "err", err)
		return
	}
	s.S.SetKV("slack.channel."+id, name)
}

// BackfillSlackNames asks Slack once about each Slack user and channel the dashboard shows
// that has no stored name: the people in grants, revisions, runs and the audit log
// (users.info, with the root app's token), and the channels of conversations
// (rememberChannel, with the app of each coworker that has a conversation there, until
// one gets an answer). serve runs it at start, which names history from before names
// were stored; a later start asks only about what is still unnamed, such as an id Slack
// doesn't know.
func (s *Server) BackfillSlackNames() {
	// A Slack user id is U or W, then capitals and digits; every other actor (web:<email>, a
	// coworker id, Tahoma, system) starts with a lowercase letter.
	var people []string
	rows, _ := s.S.DB.Query(`SELECT id FROM (SELECT granted_by AS id FROM grants UNION SELECT author FROM revisions
		UNION SELECT trigger_user FROM runs UNION SELECT actor FROM audit) ids
		WHERE id ~ '^[UW][A-Z0-9]+$' AND NOT EXISTS (SELECT 1 FROM kv WHERE k = 'slack.name.' || id)`)
	for rows != nil && rows.Next() {
		var id string
		rows.Scan(&id)
		people = append(people, id)
	}
	if rows != nil {
		rows.Close()
	}
	if tok, err := s.botToken("tahoma"); err == nil {
		for _, id := range people {
			out, err := s.slackCall("users.info", tok, url.Values{"user": {id}})
			u, _ := out["user"].(map[string]any)
			if n, _ := u["real_name"].(string); n != "" {
				s.S.SetKV("slack.name."+id, n)
			} else {
				s.Log.Warn("Slack gave no name for a user", "user", id, "err", err)
			}
		}
	}
	type place struct{ channel, coworker string }
	var places []place
	rows, _ = s.S.DB.Query(`SELECT DISTINCT channel, coworker FROM conversations
		WHERE channel != '' AND NOT EXISTS (SELECT 1 FROM kv WHERE k = 'slack.channel.' || channel) ORDER BY channel, coworker`)
	for rows != nil && rows.Next() {
		var p place
		rows.Scan(&p.channel, &p.coworker)
		places = append(places, p)
	}
	if rows != nil {
		rows.Close()
	}
	for _, p := range places {
		if s.S.KV("slack.channel."+p.channel) == "" {
			s.rememberChannel(p.coworker, p.channel)
		}
	}
}

// RememberSlackPictures stores the Slack picture of each coworker that has a bot user
// (rememberPicture). serve runs it at every start: a picture a person sets at
// api.slack.com, as for the root app, reaches Tahoma no other way.
func (s *Server) RememberSlackPictures() {
	cws, err := s.S.Coworkers()
	if err != nil {
		s.Log.Warn("slack pictures", "err", err)
		return
	}
	for _, cw := range cws {
		if cw.SlackBotUser != "" {
			s.rememberPicture(cw.ID, cw.SlackBotUser)
		}
	}
}

// AttachSlackApp records an app made by hand (the root app) from the environment.
func (s *Server) AttachSlackApp(coworker, appID, botToken, signingSecret string) error {
	if err := func() error {
		s.retireSlackBusy.Lock()
		defer s.retireSlackBusy.Unlock()
		tx, err := s.S.DB.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var curState string
		if err := tx.QueryRow(`SELECT slack_state FROM coworkers WHERE id = ? FOR UPDATE`, coworker).Scan(&curState); err != nil {
			return err
		}
		if err := s.S.setSecret(tx, coworker, "slack.bot_token", botToken); err != nil {
			return err
		}
		if err := s.S.setSecret(tx, coworker, "slack.signing_secret", signingSecret); err != nil {
			return err
		}
		ok, err := s.S.AttachCoworkerSlackApp(tx, coworker, SlackInstallState(curState), appID, s.nowUnix())
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("slack install state changed concurrently for %s", coworker)
		}
		if appID != "" {
			if _, err := tx.Exec(`DELETE FROM kv WHERE k = ?`, "slack.retire."+appID); err != nil {
				return err
			}
		}
		return tx.Commit()
	}(); err != nil {
		return err
	}
	if err := s.slackAuth(coworker, appID, botToken); err != nil {
		s.Log.Warn("slack auth.test failed; the reaper retries it", "coworker", coworker, "err", err)
		s.mu.Lock()
		s.slackAuthPending, s.slackAuthApp, s.slackAuthToken = coworker, appID, botToken
		s.mu.Unlock()
	}
	return nil
}

// errAppReplaced is slackAuth's answer once another app is attached to the coworker.
var errAppReplaced = errors.New("the coworker has another Slack app now")

// slackAuth asks Slack who the coworker's app appID, with bot token tok, is: its bot
// user, and the workspace that becomes Tahoma's own (slackTeamOK). It changes nothing,
// with errAppReplaced, once another app has been attached to the coworker since.
func (s *Server) slackAuth(coworker, appID, tok string) error {
	out, err := s.slackCall("auth.test", tok, url.Values{})
	if err != nil {
		return err
	}
	botUser, _ := out["user_id"].(string)
	res, err := s.S.DB.Exec(`UPDATE coworkers SET slack_bot_user = ? WHERE id = ? AND slack_app_id = ?`, botUser, coworker, appID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errAppReplaced
	}
	if team, _ := out["team_id"].(string); team != "" {
		s.S.SetKV("slack.team", team)
	}
	return nil
}
