package tahoma

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"
)

// A status request reveals execution progress, never provider results,
// targets or grant contents. Registering the query emits no history events
// and is compatible with existing single-target histories.
const pollProgressQuery = "PollProgress"

type pollProgress struct {
	Status  string `json:"status"`
	Checks  int    `json:"checks"`
	Targets int    `json:"targets"`
	Expires string `json:"expires_at"`
}

func runPoll(ctx workflow.Context, req pollRequest, observe func(workflow.Context, pollRequest, *pollProgress) (pollOutcome, error), callback string) (pollResult, error) {
	p := pollProgress{Status: "watching", Targets: max(req.Count, 1), Expires: time.UnixMilli(req.Deadline).UTC().Format(time.RFC3339)}
	if err := workflow.SetQueryHandler(ctx, pollProgressQuery, func() (pollProgress, error) { return p, nil }); err != nil {
		return pollResult{}, err
	}
	result, err := observe(ctx, req, &p)
	if err != nil {
		return pollResult{}, err
	}
	p.Status = "delivering"
	out, err := deliverPoll(ctx, req, result, callback)
	if err == nil {
		p.Status = out.Delivery
	}
	return out, err
}

func (s *Server) validWatch(r Run, watch string) bool {
	return s.S.owners != nil && s.pollServing() && pollID.MatchString(watch) &&
		hmac.Equal([]byte(watch), []byte(s.watchID(r.Conversation, watch[2:34])))
}

type pollReceiptStatus struct {
	Status          string `json:"status"`
	Run             int64  `json:"run_id,omitempty"`
	State           string `json:"run_state,omitempty"`
	Reply           string `json:"reply_state,omitempty"`
	CancelRequested bool   `json:"cancel_requested,omitempty"`
}

func (s *Server) pollStatusTool(ts *[]tool) {
	defTool(ts, tool{name: "poll_status", who: anyone, when: (*Server).pollServing,
		desc: "Look up a poll_system watch_id in this conversation without contacting GitHub. Reports progress or callback delivery and run status. Unknown means unconfirmed. Do not create a second watch."},
		(func(Run, cancelPollInput) string)(nil),
		func(ctx context.Context, r Run, in cancelPollInput) (*mcp.CallToolResult, any, error) {
			if !s.validWatch(r, in.Watch) {
				return refuse("invalid watch for this conversation")
			}
			// A committed receipt is authoritative even if the Worker died
			// before acknowledging the callback or is currently unreachable.
			var receipt pollReceiptStatus
			err := s.S.DB.QueryRowContext(ctx, `SELECT d.result,coalesce(r.id,0),coalesce(r.state,''),coalesce(r.reply_state,''),coalesce(r.cancel,false)
                FROM delivery_receipts d LEFT JOIN runs r ON r.id=d.resume AND r.conversation=? AND r.coworker=? AND r.trigger_kind='poll_callback'
                WHERE d.request_key=?`, r.Conversation, r.Coworker, "poll/"+in.Watch).Scan(&receipt.Status, &receipt.Run, &receipt.State, &receipt.Reply, &receipt.CancelRequested)
			if err == nil {
				b, _ := json.Marshal(receipt)
				return text("%s", b)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return s.refuseErr(r, "poll_status", err)
			}
			if !s.pollPermit("inspect", 60) {
				return refuse("poll status busy, try again later")
			}
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			oc := s.S.owners
			var p pollProgress
			err = oc.use(ctx, func(ctx context.Context, c client.Client) error {
				v, err := c.QueryWorkflow(ctx, oc.scope+"/poll/"+in.Watch, "", pollProgressQuery)
				if err != nil {
					return err
				}
				return v.Get(&p)
			})
			if err != nil {
				return text(`{"status":"unknown"}`)
			}
			b, _ := json.Marshal(p)
			return text("%s", b)
		})
}
