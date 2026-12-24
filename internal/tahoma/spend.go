package tahoma

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const dailySpendTopRunsLimit = 5

// checkDailySpend enforces per-coworker UTC daily USD and token limits after a run that
// recorded cost or token usage, and warns managers once per UTC day if USD limits are
// configured while runs report tokens with $0 cost.
func (s *Server) checkDailySpend(r Run) {
	if s == nil || s.S == nil || r.Coworker == "" {
		return
	}
	cw, err := s.S.Coworker(r.Coworker)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("daily spend check: coworker lookup", "coworker", r.Coworker, "err", err)
		}
		return
	}
	if cw.IsAdHoc() {
		return
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("daily spend check: config lookup", "coworker", cw.ID, "err", err)
		}
		return
	}
	hasUSD := cfg.DailyUSDAlert > 0 || cfg.DailyUSDPause > 0
	hasTokens := cfg.DailyTokensAlert > 0 || cfg.DailyTokensPause > 0
	if !hasUSD && !hasTokens {
		return
	}
	utcNow := s.now().UTC()
	dayStart := time.Date(utcNow.Year(), utcNow.Month(), utcNow.Day(), 0, 0, 0, 0, time.UTC)
	dayEnd := dayStart.Add(24 * time.Hour)
	dayKey := dayStart.Format("2006-01-02")
	runTokens := addTokensSaturating(r.TokensIn, r.TokensOut)

	var notify []func()
	if hasUSD {
		if r.CostUSD > 0 {
			if n := s.checkDailyUSDSpend(cw, cfg, r, dayStart, dayEnd, dayKey); n != nil {
				notify = append(notify, n)
			}
		} else if r.CostUSD == 0 && runTokens > 0 {
			total, _, err := s.S.DailySpend(cw.ID, dayStart.Unix(), dayEnd.Unix(), 0)
			if err != nil {
				if s.Log != nil {
					s.Log.Warn("daily spend query failed", "coworker", cw.ID, "err", err)
				}
			} else if total == 0 {
				if n := s.warnUnenforcedUSDLimit(cw, cfg, r, dayKey, runTokens); n != nil {
					notify = append(notify, n)
				}
			}
		}
	}
	if hasTokens && runTokens > 0 {
		if n := s.checkDailyTokenSpend(cw, cfg, r, dayStart, dayEnd, dayKey); n != nil {
			notify = append(notify, n)
		}
	}
	for _, n := range notify {
		n()
	}
}

func (s *Server) checkDailyUSDSpend(cw Coworker, cfg Config, r Run, dayStart, dayEnd time.Time, dayKey string) func() {
	total, top, err := s.S.DailySpend(cw.ID, dayStart.Unix(), dayEnd.Unix(), dailySpendTopRunsLimit)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("daily spend query failed", "coworker", cw.ID, "err", err)
		}
		return nil
	}
	alertTriggered := cfg.DailyUSDAlert > 0 && total >= cfg.DailyUSDAlert
	pauseTriggered := cfg.DailyUSDPause > 0 && total >= cfg.DailyUSDPause
	if !alertTriggered && !pauseTriggered {
		return nil
	}
	pauseActive := false
	if pauseTriggered {
		detail := fmt.Sprintf("daily spend %s reached %s pause limit", formatUSD(total), formatUSD(cfg.DailyUSDPause))
		pauseActive = s.applyDailyPause(cw, r, "daily spend", func() (bool, bool, error) {
			return s.S.claimDailySpendPause(cw.ID, dayKey, cfg.DailyUSDPause, "spend-limit", detail, s.nowUnix())
		}, "total_usd", total, "limit_usd", cfg.DailyUSDPause)
	}
	return func() {
		s.dmThresholdManagers(cw.ID, thresholdDM{
			skipLabel:      "daily spend notification skipped: no manager Slack user IDs configured",
			failLabel:      "daily spend DM failed",
			pausePrefix:    "spend-pause-dm.",
			pauseLabel:     "daily spend pause DM marker failed",
			alertPrefix:    "spend-alert.",
			alertLabel:     "daily spend alert DM marker failed",
			pauseActive:    pauseActive,
			alertTriggered: alertTriggered,
			claimPause: func(k string) (bool, string, string, bool, error) {
				return s.S.claimDailySpendMarkerPrev(k, dayKey, cfg.DailyUSDPause)
			},
			claimAlert: func(k string) (bool, string, string, bool, error) {
				return s.S.claimDailySpendMarkerPrev(k, dayKey, cfg.DailyUSDAlert)
			},
			formatText: func(paused bool) string { return s.formatDailySpendDM(cw, cfg, dayKey, total, top, paused) },
		})
	}
}

func (s *Server) checkDailyTokenSpend(cw Coworker, cfg Config, r Run, dayStart, dayEnd time.Time, dayKey string) func() {
	total, top, err := s.S.DailyTokens(cw.ID, dayStart.Unix(), dayEnd.Unix(), dailySpendTopRunsLimit)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("daily tokens query failed", "coworker", cw.ID, "err", err)
		}
		return nil
	}
	alertTriggered := cfg.DailyTokensAlert > 0 && total >= cfg.DailyTokensAlert
	pauseTriggered := cfg.DailyTokensPause > 0 && total >= cfg.DailyTokensPause
	if !alertTriggered && !pauseTriggered {
		return nil
	}
	pauseActive := false
	if pauseTriggered {
		detail := fmt.Sprintf("daily tokens %s reached %s pause limit", formatTokens(total), formatTokens(cfg.DailyTokensPause))
		pauseActive = s.applyDailyPause(cw, r, "daily tokens", func() (bool, bool, error) {
			return s.S.claimDailyTokensPause(cw.ID, dayKey, cfg.DailyTokensPause, "token-limit", detail, s.nowUnix())
		}, "total_tokens", total, "limit_tokens", cfg.DailyTokensPause)
	}
	return func() {
		s.dmThresholdManagers(cw.ID, thresholdDM{
			skipLabel:      "daily token notification skipped: no manager Slack user IDs configured",
			failLabel:      "daily token DM failed",
			pausePrefix:    "token-pause-dm.",
			pauseLabel:     "daily token pause DM marker failed",
			alertPrefix:    "token-alert.",
			alertLabel:     "daily token alert DM marker failed",
			pauseActive:    pauseActive,
			alertTriggered: alertTriggered,
			claimPause: func(k string) (bool, string, string, bool, error) {
				return s.S.claimDailyIntMarkerPrev(k, dayKey, cfg.DailyTokensPause)
			},
			claimAlert: func(k string) (bool, string, string, bool, error) {
				return s.S.claimDailyIntMarkerPrev(k, dayKey, cfg.DailyTokensAlert)
			},
			formatText: func(paused bool) string { return s.formatDailyTokensDM(cw, cfg, dayKey, total, top, paused) },
		})
	}
}

func (s *Server) applyDailyPause(cw Coworker, r Run, label string, claim func() (bool, bool, error), logAttrs ...any) bool {
	pauseClaimed, pausedNow, err := claim()
	if err != nil {
		if s.Log != nil {
			s.Log.Warn(label+" auto-pause failed", "coworker", cw.ID, "err", err)
		}
		return false
	}
	if pauseClaimed {
		if _, cancelErr := s.S.RequestCancelRunning(cw.ID, r.ID); cancelErr != nil && s.Log != nil {
			s.Log.Warn(label+" cancel running failed", "coworker", cw.ID, "err", cancelErr)
		}
		s.cancels.wake()
		if s.Log != nil {
			attrs := append([]any{"coworker", cw.ID, "paused_now", pausedNow}, logAttrs...)
			s.Log.Info(label+" auto-paused coworker", attrs...)
		}
	}
	return pauseClaimed || cw.PausedAt != 0
}

func (s *Server) warnUnenforcedUSDLimit(cw Coworker, cfg Config, r Run, dayKey string, runTokens int64) func() {
	if s.Log != nil {
		s.Log.Warn("daily USD limit unenforced: run reported tokens without cost",
			"coworker", cw.ID, "run", r.ID, "tokens", runTokens,
			"daily_usd_alert", cfg.DailyUSDAlert, "daily_usd_pause", cfg.DailyUSDPause)
	}
	managers, sender := s.managerDMSender(cw.ID, "daily USD zero-cost warning skipped: no manager Slack user IDs configured")
	if len(managers) == 0 {
		return nil
	}
	var limits []string
	if cfg.DailyUSDAlert > 0 {
		limits = append(limits, "daily_usd_alert: "+formatUSD(cfg.DailyUSDAlert))
	}
	if cfg.DailyUSDPause > 0 {
		limits = append(limits, "daily_usd_pause: "+formatUSD(cfg.DailyUSDPause))
	}
	text := fmt.Sprintf(
		"USD spend limit warning for *%s*: %s reported %s with $0 cost on %s, so configured USD limit(s) (%s) are not enforced. Configure `daily_tokens_alert` or `daily_tokens_pause` to limit runs by token count.",
		slackEscape(cw.Name), s.formatRunLabel(r), formatTokens(runTokens), dayKey, strings.Join(limits, ", "),
	)
	return func() {
		for _, user := range managers {
			var claimed []claimedMarker
			if !s.tryClaimMarker(&claimed, "spend-nocost-warn."+cw.ID+"."+user, "daily USD zero-cost warning marker failed", cw.ID, user,
				func(k string) (bool, string, string, bool, error) { return s.S.claimDailyIntMarkerPrev(k, dayKey, 1) }) {
				continue
			}
			s.sendManagerDM(sender, cw.ID, user, text, "daily USD zero-cost warning DM failed", claimed)
		}
	}
}

func (s *Server) slackManagers() []string {
	var out []string
	for _, m := range s.Set.Managers {
		m = strings.TrimSpace(m)
		if m == "" || m == "*" || strings.Contains(m, "@") {
			continue
		}
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

type claimedMarker struct {
	key, val, prev string
	hadPrev        bool
}

type thresholdDM struct {
	skipLabel      string
	failLabel      string
	pausePrefix    string
	pauseLabel     string
	alertPrefix    string
	alertLabel     string
	pauseActive    bool
	alertTriggered bool
	claimPause     func(key string) (bool, string, string, bool, error)
	claimAlert     func(key string) (bool, string, string, bool, error)
	formatText     func(paused bool) string
}

func (s *Server) managerDMSender(cwID, skipLabel string) ([]string, string) {
	managers := s.slackManagers()
	if len(managers) == 0 {
		if s.Log != nil {
			s.Log.Warn(skipLabel, "coworker", cwID)
		}
		return nil, ""
	}
	sender := cwID
	if _, err := s.botToken(sender); err != nil {
		sender = "tahoma"
	}
	return managers, sender
}

func (s *Server) tryClaimMarker(claimed *[]claimedMarker, key, logLabel, cwID, user string, claim func(string) (bool, string, string, bool, error)) bool {
	ok, val, prev, hadPrev, err := claim(key)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn(logLabel, "coworker", cwID, "manager", user, "err", err)
		}
		return false
	}
	if ok {
		*claimed = append(*claimed, claimedMarker{key: key, val: val, prev: prev, hadPrev: hadPrev})
	}
	return ok
}

func (s *Server) sendManagerDM(sender, cwID, user, text, failLabel string, claimed []claimedMarker) {
	if err := s.slackDM(sender, user, text); err != nil {
		if s.Log != nil {
			s.Log.Warn(failLabel, "coworker", cwID, "sender", sender, "manager", user, "err", err)
		}
		for _, m := range claimed {
			s.S.revertKV(m.key, m.val, m.prev, m.hadPrev)
		}
	}
}

func (s *Server) dmThresholdManagers(cwID string, spec thresholdDM) {
	managers, sender := s.managerDMSender(cwID, spec.skipLabel)
	for _, user := range managers {
		var claimed []claimedMarker
		pauseDMClaimed := spec.pauseActive && s.tryClaimMarker(&claimed, spec.pausePrefix+cwID+"."+user, spec.pauseLabel, cwID, user, spec.claimPause)
		alertClaimed := spec.alertTriggered && s.tryClaimMarker(&claimed, spec.alertPrefix+cwID+"."+user, spec.alertLabel, cwID, user, spec.claimAlert)
		if !alertClaimed && !pauseDMClaimed {
			continue
		}
		s.sendManagerDM(sender, cwID, user, spec.formatText(pauseDMClaimed), spec.failLabel, claimed)
	}
}

func (s *Server) formatRunLabel(run Run) string {
	baseURL := strings.TrimRight(s.Set.PublicURL, "/")
	if baseURL != "" && run.Conversation > 0 {
		return fmt.Sprintf("<%s/conv/%d|run #%d>", slackEscape(baseURL), run.Conversation, run.ID)
	}
	return fmt.Sprintf("run #%d", run.ID)
}

func formatRunTrigger(run Run) string {
	if trig := slackEscape(run.TriggerKind); trig != "" {
		return trig
	}
	return "run"
}

func (s *Server) formatDailySpendDM(cw Coworker, cfg Config, dayKey string, total float64, top []Run, paused bool) string {
	var b strings.Builder
	name := slackEscape(cw.Name)
	var limits []string
	if cfg.DailyUSDAlert > 0 && total >= cfg.DailyUSDAlert {
		limits = append(limits, "alert: "+formatUSD(cfg.DailyUSDAlert))
	}
	if cfg.DailyUSDPause > 0 && total >= cfg.DailyUSDPause {
		limits = append(limits, "pause: "+formatUSD(cfg.DailyUSDPause))
	}
	limitDesc := strings.Join(limits, ", ")
	if paused {
		fmt.Fprintf(&b, "Paused *%s*: daily spend on %s reached %s (%s).", name, dayKey, formatUSD(total), limitDesc)
	} else {
		fmt.Fprintf(&b, "Daily spend alert for *%s* on %s: %s (%s).", name, dayKey, formatUSD(total), limitDesc)
	}
	if len(top) > 0 {
		b.WriteString("\n\nTop runs today (UTC):")
		for _, run := range top {
			fmt.Fprintf(&b, "\n- %s (%s): %s", s.formatRunLabel(run), formatRunTrigger(run), formatUSD(run.CostUSD))
		}
	}
	return b.String()
}

func (s *Server) formatDailyTokensDM(cw Coworker, cfg Config, dayKey string, total int64, top []Run, paused bool) string {
	var b strings.Builder
	name := slackEscape(cw.Name)
	var limits []string
	if cfg.DailyTokensAlert > 0 && total >= cfg.DailyTokensAlert {
		limits = append(limits, "alert: "+formatTokens(cfg.DailyTokensAlert))
	}
	if cfg.DailyTokensPause > 0 && total >= cfg.DailyTokensPause {
		limits = append(limits, "pause: "+formatTokens(cfg.DailyTokensPause))
	}
	limitDesc := strings.Join(limits, ", ")
	if paused {
		fmt.Fprintf(&b, "Paused *%s*: daily tokens on %s reached %s (%s).", name, dayKey, formatTokens(total), limitDesc)
	} else {
		fmt.Fprintf(&b, "Daily token alert for *%s* on %s: %s (%s).", name, dayKey, formatTokens(total), limitDesc)
	}
	if len(top) > 0 {
		b.WriteString("\n\nTop runs today (UTC):")
		for _, run := range top {
			in := max(run.TokensIn, int64(0))
			out := max(run.TokensOut, int64(0))
			fmt.Fprintf(&b, "\n- %s (%s): %s (%s in / %s out)",
				s.formatRunLabel(run), formatRunTrigger(run),
				formatTokens(addTokensSaturating(in, out)), formatInt(in), formatInt(out))
		}
	}
	return b.String()
}

func formatUSD(v float64) string {
	if v > 0 && v < 0.01 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

func formatInt(n int64) string {
	neg := n < 0
	s := strconv.FormatInt(n, 10)
	if neg {
		s = s[1:]
	}
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem == 0 {
		rem = 3
	}
	b.WriteString(s[:rem])
	for i := rem; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func addTokensSaturating(a, b int64) int64 {
	a = max(a, int64(0))
	b = max(b, int64(0))
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func formatTokens(n int64) string {
	if n == 1 {
		return "1 token"
	}
	return formatInt(n) + " tokens"
}
