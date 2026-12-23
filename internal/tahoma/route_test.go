package tahoma

import (
	"strings"
	"testing"
)

// TestRoute holds the rows of the routing decision table: every routing rule, with no
// database or Slack. Row 0, a lab command, is onLabSlack's, before route.
func TestRoute(t *testing.T) {
	t.Parallel()
	app := func(ev slackEvent) slackEvent { ev.BotID, ev.AppID = "B_APP", "A_APP"; return ev }
	msg := func(text string) slackEvent {
		return slackEvent{Type: "message", ChannelType: "channel", User: "UALICE", Text: text, Channel: "C1", TS: "200.1"}
	}
	inThread := func(ev slackEvent) slackEvent { ev.ThreadTS = "100.1"; return ev }
	base := routeInput{Coworker: "wren", BotUser: "UWREN"}
	with := func(f func(*routeInput)) routeInput { in := base; f(&in); return in }
	cases := []struct {
		name string
		in   routeInput
		want routeDecision
	}{
		{"row_01_app_edit_drops", with(func(in *routeInput) { in.Ev = app(msg("<@UWREN> hi")); in.Ev.Subtype = "message_changed" }),
			routeDecision{Drop: dropNotAppMessage}},
		{"row_01_app_reaction_drops", with(func(in *routeInput) { in.Ev = app(slackEvent{Type: "reaction_added"}) }),
			routeDecision{Drop: dropNotAppMessage}},
		{"row_02_own_message_brings_mentioned", with(func(in *routeInput) { in.Ev = app(msg("<@UFINCH> look")); in.From = "wren" }),
			routeDecision{Drop: dropOwnMessage, BringMentioned: true}},
		{"row_03_app_without_mention_drops", with(func(in *routeInput) { in.Ev = app(msg("hello")); in.Ev.User = "UBOT" }),
			routeDecision{Drop: dropAppNotMentioning}},
		{"row_03_app_with_no_bot_user_of_ours_drops", with(func(in *routeInput) { in.BotUser = ""; in.Ev = app(msg("<@UWREN> hi")) }),
			routeDecision{Drop: dropAppNotMentioning}},
		{"row_03_watched_app_reply_drops", with(func(in *routeInput) { in.Cfg.Watch = []string{"C1"}; in.Ev = inThread(app(msg("done"))) }),
			routeDecision{Drop: dropAppNotMentioning}},
		{"row_04_coworker_mention_is_peer", with(func(in *routeInput) { in.Ev = app(msg("<@UWREN> check")); in.From = "finch" }),
			routeDecision{Kind: "peer", User: "finch", Thread: "200.1", Marker: "alert:wren:C1:200.1"}},
		{"row_05_alert_bot_is_alert", with(func(in *routeInput) {
			in.Cfg.AlertBots = []string{"B_APP"}
			in.Ev = app(msg("<@UWREN> disk full"))
			in.Ev.Subtype, in.Ev.User = "bot_message", ""
		}), routeDecision{Kind: "alert", User: "B_APP", Thread: "200.1", Marker: "alert:wren:C1:200.1"}},
		{"row_06_app_with_no_bot_user_drops", with(func(in *routeInput) { in.Ev = app(msg("<@UWREN> hi")); in.Ev.User = "" }),
			routeDecision{Drop: dropAppNoBotUser}},
		{"row_07_08_other_app_is_bot_after_its_lookup", with(func(in *routeInput) { in.Ev = app(msg("<@UWREN> hi")); in.Ev.User = "UBOT" }),
			routeDecision{Kind: "bot", User: "UBOT", Member: "app", Thread: "200.1", Marker: "alert:wren:C1:200.1"}},
		{"row_09_other_event_already_handled_drops", with(func(in *routeInput) {
			in.Ev = app(slackEvent{Type: "app_mention", User: "UBOT", Text: "<@UWREN> hi", Channel: "C1", TS: "200.1"})
			in.Seen = true
		}), routeDecision{Drop: dropOtherEvent}},
		{"row_10_person_edit_drops", with(func(in *routeInput) { in.Ev = msg("<@UWREN> hi"); in.Ev.Subtype = "message_changed" }),
			routeDecision{Drop: dropNotPersonMessage}},
		{"row_10_own_bot_user_drops", with(func(in *routeInput) { in.Ev = msg("hi"); in.Ev.User = "UWREN" }),
			routeDecision{Drop: dropNotPersonMessage}},
		{"row_10_no_user_drops", with(func(in *routeInput) { in.Ev = msg("hi"); in.Ev.User = "" }),
			routeDecision{Drop: dropNotPersonMessage}},
		{"row_11_mention_starts_a_thread", with(func(in *routeInput) {
			in.Ev = slackEvent{Type: "app_mention", User: "UALICE", Text: "<@UWREN> hi", Channel: "C1", TS: "200.1"}
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "200.1"}},
		{"row_11_dm_starts_a_thread", with(func(in *routeInput) { in.Ev = msg("hi"); in.Ev.ChannelType = "im" }),
			routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "200.1"}},
		{"row_11_mention_in_a_thread_joins_it", with(func(in *routeInput) {
			in.Ev = inThread(slackEvent{Type: "app_mention", User: "UALICE", Text: "<@UWREN> hi", Channel: "C1", TS: "200.1"})
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1"}},
		{"row_12_reply_in_its_thread_is_quiet", with(func(in *routeInput) { in.Ev = inThread(msg("and then?")); in.ThreadExists = true }),
			routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1", Quiet: true}},
		// ThreadExists, not InThread: a conversation with only a silent watch turn counts.
		{"row_12_reply_under_a_silent_watch_turn_is_quiet", with(func(in *routeInput) {
			in.Ev = inThread(msg("and then?"))
			in.ThreadExists, in.InThread = true, false
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1", Quiet: true}},
		{"row_12a_reply_mentioning_another_coworker_drops", with(func(in *routeInput) {
			in.Ev = inThread(msg("<@UFINCH> can you take this?"))
			in.ThreadExists = true
		}), routeDecision{Drop: dropForSomeoneElse}},
		{"row_12a_watched_reply_mentioning_another_coworker_drops", with(func(in *routeInput) {
			in.Cfg.Watch = []string{"C1"}
			in.Ev = inThread(msg("thanks <@UFINCH>"))
			in.InThread, in.ThreadExists = true, true
		}), routeDecision{Drop: dropForSomeoneElse}},
		// A person, or an app that isn't a coworker, even mentioned in passing.
		{"row_12a_reply_mentioning_a_person_or_app_drops", with(func(in *routeInput) {
			in.Ev = inThread(msg("can you ask <@UBOB> for the logs?"))
			in.ThreadExists = true
		}), routeDecision{Drop: dropForSomeoneElse}},
		{"row_12a_reply_mentioning_a_user_group_drops", with(func(in *routeInput) {
			in.Ev = inThread(msg("<!subteam^S1|@oncall> can you look?"))
			in.ThreadExists = true
		}), routeDecision{Drop: dropForSomeoneElse}},
		{"row_12a_group_dm_reply_mentioning_a_person_drops", with(func(in *routeInput) {
			in.Ev = inThread(msg("<@UBOB> what do you think?"))
			in.Ev.ChannelType = "mpim"
			in.ThreadExists = true
		}), routeDecision{Drop: dropForSomeoneElse}},
		// @here and @channel address everyone, the coworker too.
		{"row_12_reply_to_here_is_quiet", with(func(in *routeInput) { in.Ev = inThread(msg("<!here> anyone?")); in.ThreadExists = true }),
			routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1", Quiet: true}},
		{"row_17_group_dm_reply_is_not_quiet", with(func(in *routeInput) {
			in.Ev = inThread(msg("and then?"))
			in.Ev.ChannelType = "mpim"
			in.ThreadExists = true
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1"}},
		{"row_11_mention_beside_others_is_answered", with(func(in *routeInput) {
			in.Ev = inThread(slackEvent{Type: "app_mention", User: "UALICE", Text: "<@UFINCH> <@UWREN> compare", Channel: "C1", TS: "200.1"})
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1"}},
		{"row_12_quiet_file_share_reply", with(func(in *routeInput) {
			ev := inThread(msg("here is a screenshot"))
			ev.Subtype = "file_share"
			ev.Files = []Attachment{{ID: "F1", Name: "shot.png"}}
			in.Ev = ev
			in.ThreadExists = true
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1", Quiet: true}},
		{"row_12_quiet_file_share_reply_empty_text_group", with(func(in *routeInput) {
			ev := inThread(msg(""))
			ev.Channel = "G1"
			ev.ChannelType = "group"
			ev.Subtype = "file_share"
			ev.Files = []Attachment{{ID: "F2", Name: "second.png"}}
			in.Ev = ev
			in.ThreadExists = true
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1", Quiet: true}},
		{"row_12_quiet_file_share_watched_in_thread", with(func(in *routeInput) {
			in.Cfg.Watch = []string{"C1"}
			ev := inThread(msg("screenshot attached"))
			ev.Subtype = "file_share"
			ev.Files = []Attachment{{ID: "F3", Name: "shot.png"}}
			in.Ev = ev
			in.InThread, in.ThreadExists = true, true
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1", Quiet: true}},
		{"row_13_channel_message_for_someone_else_drops", with(func(in *routeInput) { in.Ev = msg("lunch?") }),
			routeDecision{Drop: dropNotForCoworker}},
		{"row_13_reply_in_a_thread_it_is_not_in_drops", with(func(in *routeInput) { in.Ev = inThread(msg("and then?")) }),
			routeDecision{Drop: dropNotForCoworker}},
		// The message copy of a mention drops: its app_mention event starts the turn.
		{"row_13_message_copy_of_a_mention_drops", with(func(in *routeInput) { in.Ev = msg("<@UWREN> hi") }),
			routeDecision{Drop: dropNotForCoworker}},
		{"row_14_15_watched_person_message", with(func(in *routeInput) { in.Cfg.Watch = []string{"C1"}; in.Ev = msg("prod is down") }),
			routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "200.1", Watch: true}},
		{"row_15_watched_reply_in_its_thread_is_the_persons", with(func(in *routeInput) {
			in.Cfg.Watch = []string{"C1"}
			in.Ev = inThread(msg("and then?"))
			in.ThreadExists, in.InThread = true, true
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1", Quiet: true}},
		{"row_15_watched_app_keeps_kind", with(func(in *routeInput) {
			in.Cfg.Watch = []string{"C1"}
			in.Ev = app(msg("schedule: report"))
			in.Ev.User, in.From = "UFINCH", "finch"
		}), routeDecision{Kind: "peer", User: "UFINCH", Thread: "200.1", Marker: "alert:wren:C1:200.1", Watch: true}},
		{"row_15_watched_webhook_names_its_bot", with(func(in *routeInput) {
			in.Cfg.Watch, in.Cfg.AlertBots = []string{"C1"}, []string{"B_APP"}
			in.Ev = app(msg("deploy failed"))
			in.Ev.Subtype, in.Ev.User = "bot_message", ""
		}), routeDecision{Kind: "alert", User: "B_APP", Thread: "200.1", Marker: "alert:wren:C1:200.1", Watch: true}},
		{"row_16_peer_loop_limit_drops_with_a_notice", with(func(in *routeInput) {
			in.Ev = inThread(app(msg("<@UWREN> again")))
			in.From, in.AppTurns = "finch", maxAppTurns
		}), routeDecision{Drop: dropAppLoop, Thread: "100.1", Notice: "I was mentioned"}},
		{"row_16_watched_app_loop_limit", with(func(in *routeInput) {
			in.Cfg.Watch = []string{"C1"}
			in.Ev = app(msg("schedule: report"))
			in.Ev.User, in.AppTurns = "UBOT", maxAppTurns
		}), routeDecision{Drop: dropAppLoop, Member: "app", Thread: "200.1"}},
		{"row_16_alerts_have_no_loop_limit", with(func(in *routeInput) {
			in.Cfg.AlertBots = []string{"B_APP"}
			in.Ev = app(msg("<@UWREN> disk full"))
			in.Ev.User, in.AppTurns = "", maxAppTurns
		}), routeDecision{Kind: "alert", User: "B_APP", Thread: "200.1", Marker: "alert:wren:C1:200.1"}},
		{"row_16_custom_max_app_turns_allows_until_limit", with(func(in *routeInput) {
			in.Ev = inThread(app(msg("<@UWREN> still checking")))
			in.From, in.MaxAppTurns, in.AppTurns = "finch", 12, 11
		}), routeDecision{Kind: "peer", User: "finch", Thread: "100.1", Marker: "alert:wren:C1:200.1"}},
		{"row_16_custom_max_app_turns_drops_at_limit", with(func(in *routeInput) {
			in.Ev = inThread(app(msg("<@UWREN> stop")))
			in.From, in.MaxAppTurns, in.AppTurns = "finch", 5, 5
		}), routeDecision{Drop: dropAppLoop, Thread: "100.1", Notice: "I was mentioned"}},
		{"row_17_dm_reply_is_not_quiet", with(func(in *routeInput) {
			in.Ev = inThread(msg("thanks"))
			in.Ev.ChannelType = "im"
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1"}},
		// No one else is in a DM: a mention there is only a reference.
		{"row_11_dm_reply_mentioning_a_person_is_answered", with(func(in *routeInput) {
			in.Ev = inThread(msg("what did <@UBOB> say?"))
			in.Ev.ChannelType = "im"
		}), routeDecision{Kind: "human", User: "UALICE", Member: "person", Thread: "100.1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := route(c.in)
			if code, _, _ := strings.Cut(got.Drop, ":"); c.want.Drop != code {
				t.Fatalf("drop %q, want code %q", got.Drop, c.want.Drop)
			}
			if !strings.HasPrefix(got.Notice, c.want.Notice) || (c.want.Notice == "") != (got.Notice == "") {
				t.Fatalf("notice %q, want %q…", got.Notice, c.want.Notice)
			}
			got.Drop, got.Notice, c.want.Drop, c.want.Notice = "", "", "", ""
			if got != c.want {
				t.Fatalf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}
