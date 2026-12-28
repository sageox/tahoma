package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/tahoma/internal/dreambatch"
)

func dreamConfig(getenv func(string) string) (*dreamService, error) {
	provider := getenv("TAHOMA_DREAM_PROVIDER")
	model := getenv("TAHOMA_DREAM_MODEL")
	if model == "" {
		switch provider {
		case "openai":
			model = "gpt-5-mini"
		case "anthropic":
			model = "claude-haiku-4-5"
		}
	}
	client := dreambatch.Client{Provider: provider, Model: model, Key: getenv("TAHOMA_DREAM_API_KEY")}
	if err := client.Validate(); err != nil {
		return nil, err
	}
	maxRequests := 32
	if raw := getenv("TAHOMA_DREAM_DAILY_LIMIT"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 10000 {
			return nil, errors.New("TAHOMA_DREAM_DAILY_LIMIT must be 1 to 10000 requests")
		}
		maxRequests = n
	}
	return &dreamService{provider: client, key: client.Key, name: provider, model: model, dailyLimit: maxRequests}, nil
}

// The provider key is read only in the dedicated service. The ordinary worker
// and dashboard need neither batch credentials nor a model client.
func DreamCommand(ctx context.Context, set Settings, log *slog.Logger, args []string, out io.Writer) error {
	if set.Scheduler != "temporal" || set.SecretKey == "" {
		return errors.New("dreaming requires TAHOMA_SCHEDULER=temporal and a shared TAHOMA_SECRET_KEY")
	}
	if err := set.Validate(); err != nil {
		return err
	}
	var d *dreamService
	var err error
	if len(args) == 1 && args[0] == "dream-worker" {
		if d, err = dreamConfig(os.Getenv); err != nil {
			return err
		}
	} else if len(args) < 2 || args[0] != "dreams" {
		return errDreamUsage
	}
	s, err := NewServer(set, log)
	if err != nil {
		return err
	}
	defer s.S.DB.Close()
	defer s.Stop()
	if d != nil {
		d.s = s
		return d.serve(ctx)
	}
	call, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return s.dreamControl(call, args[1:], out)
}

var errDreamUsage = errors.New("usage: tahoma dreams status | retry ITEM | attach BATCH JOB [INPUT_FILE] | confirm-unsent BATCH | fetch BATCH | reprocess BATCH")
var dreamRemoteID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func (s *Server) dreamControl(ctx context.Context, args []string, out io.Writer) error {
	st := s.S
	if len(args) == 1 && args[0] == "status" {
		rows, err := st.DB.QueryContext(ctx, `SELECT coalesce(b.id::text,'-'),coalesce(b.state,'waiting'),i.id::text,i.kind,i.state,i.input_tokens,i.output_tokens
   FROM dream_items i LEFT JOIN dream_batches b ON b.id=i.batch
   ORDER BY (i.source IS NOT NULL) DESC,i.created_at DESC LIMIT 200`)
		if err != nil {
			return errDreamStore
		}
		defer rows.Close()
		fmt.Fprintln(out, "batch batch_state item source item_state input_tokens output_tokens")
		for rows.Next() {
			var batch, state, item, kind, result string
			var input, output int64
			if rows.Scan(&batch, &state, &item, &kind, &result, &input, &output) != nil {
				return errDreamStore
			}
			fmt.Fprintln(out, batch, state, item, kind, result, input, output)
		}
		return rows.Err()
	}
	if len(args) < 2 || uuid.Validate(args[1]) != nil {
		return errDreamUsage
	}
	id := args[1]
	if len(args) == 2 && args[0] == "retry" {
		res, err := st.DB.ExecContext(ctx, `UPDATE dream_items SET state='ready',due_at=0 WHERE id=? AND state='blocked'`, id)
		if err != nil {
			return errDreamStore
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("no blocked publication for this item")
		}
	} else {
		if err := st.reconcileDream(ctx, args); err != nil {
			return err
		}
	}
	st.Audit("cli", "", "dream "+args[0], id)
	fmt.Fprintln(out, "Queued for the next dream worker round.")
	return nil
}

// Never guess whether a provider charged for a timed-out POST. Recover its ID
// or require an explicit operator confirmation before a new submission.
func (st *Store) reconcileDream(ctx context.Context, args []string) error {
	tx, err := st.DB.BeginTx(ctx, nil)
	if err != nil {
		return errDreamStore
	}
	defer tx.Rollback()
	var provider, state string
	var raw []byte
	id := args[1]
	err = tx.QueryRowContext(ctx, `SELECT provider,state,job FROM dream_batches WHERE id=? FOR UPDATE`, id).Scan(&provider, &state, &raw)
	if errors.Is(err, sql.ErrNoRows) || err == nil && state != "uncertain" && state != "rejected" && state != "unavailable" {
		return errors.New("batch is not waiting for reconciliation")
	}
	var job dreambatch.Job
	if err != nil || json.Unmarshal(raw, &job) != nil {
		return errDreamStore
	}
	switch {
	case args[0] == "attach" && (len(args) == 3 || len(args) == 4) && state == "uncertain":
		if !dreamRemoteID.MatchString(args[2]) {
			return errDreamUsage
		}
		job.ID = args[2]
		if len(args) == 4 {
			if provider != "openai" || !dreamRemoteID.MatchString(args[3]) || (job.InputFile != "" && job.InputFile != args[3]) {
				return errDreamUsage
			}
			job.InputFile = args[3]
		}
		if provider == "openai" && job.InputFile == "" {
			return errors.New("supply the provider input file ID")
		}
		state = "pending"
	case args[0] == "fetch" && state == "unavailable" && len(args) == 2:
		state = "pending"
	case len(args) == 2 && ((args[0] == "confirm-unsent" && state != "unavailable") || (args[0] == "reprocess" && state == "unavailable")):
		if _, err := tx.ExecContext(ctx, `UPDATE dream_items SET state='staged',batch=NULL,due_at=0 WHERE batch=? AND state='sent'`, id); err != nil {
			return errDreamStore
		}
		state = "cleanup"
	default:
		return errDreamUsage
	}
	raw, _ = json.Marshal(job)
	if _, err = tx.ExecContext(ctx, `UPDATE dream_batches SET job=?::jsonb,state=?,due_at=0,attempts=0 WHERE id=?`, string(raw), state, id); err != nil {
		return errDreamStore
	}
	return tx.Commit()
}
