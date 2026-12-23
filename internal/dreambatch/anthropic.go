package dreambatch

import (
	"bytes"
	"context"
	"encoding/json"
)

const anthropicBatches = "/v1/messages/batches"

func (c Client) submitAnthropic(ctx context.Context, reqs []Request) (Job, error) {
	var requests []map[string]any
	for _, r := range reqs {
		requests = append(requests, map[string]any{
			"custom_id": r.ID,
			"params": map[string]any{
				"model": c.Model, "max_tokens": maxTokens, "system": r.System,
				"messages": []map[string]string{{"role": "user", "content": r.Input}},
			},
		})
	}
	body, _ := json.Marshal(map[string]any{"requests": requests})
	id, err := c.postID(ctx, anthropicBatches, "application/json", bytes.NewReader(body))
	return Job{ID: id}, err
}

func (c Client) pollAnthropic(ctx context.Context, job Job) (Job, []Result, bool, error) {
	path := anthropicBatches + "/" + job.ID
	data, err := c.call(ctx, "GET", path, "", nil, maxLine)
	if err != nil {
		return job, nil, false, err
	}
	var batch struct {
		ID     string
		Status string `json:"processing_status"`
		Counts *struct {
			Succeeded, Errored, Canceled, Expired uint16
		} `json:"request_counts"`
	}
	if !decode(data, &batch) || batch.ID != job.ID {
		return job, nil, false, errInvalid
	}
	switch batch.Status {
	case "in_progress", "canceling":
		return job, nil, false, nil
	case "ended":
		// Never send credentials to the provider-supplied results_url.
		rows, err := c.results(ctx, path+"/results", nil, anthropicResult)
		if n := batch.Counts; err == nil && n != nil && len(rows) != int(n.Succeeded)+int(n.Errored)+int(n.Canceled)+int(n.Expired) {
			return job, nil, true, errInvalid
		}
		return job, rows, true, err
	default:
		return job, nil, false, errInvalid
	}
}

func anthropicResult(line []byte) (Result, error) {
	var row struct {
		ID     string `json:"custom_id"`
		Result struct {
			Type    string
			Message struct {
				Role    string
				Stop    string `json:"stop_reason"`
				Content []struct{ Type, Text string }
				Usage   struct {
					Input  int64 `json:"input_tokens"`
					Output int64 `json:"output_tokens"`
				}
			}
		}
	}
	if !decode(line, &row) {
		return Result{}, errInvalid
	}
	out := Result{ID: row.ID}
	switch row.Result.Type {
	case "errored", "canceled", "expired":
		out.Failed = true
	case "succeeded":
		m := row.Result.Message
		out.InputTokens, out.OutputTokens = m.Usage.Input, m.Usage.Output
		if m.Role == "assistant" && m.Stop == "end_turn" && len(m.Content) == 1 && m.Content[0].Type == "text" {
			out.Text = m.Content[0].Text
		}
	default:
		return Result{}, errInvalid
	}
	return out, nil
}
