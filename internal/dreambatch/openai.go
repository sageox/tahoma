package dreambatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"strconv"
)

const (
	chatEndpoint = "/v1/chat/completions"
	// Allow for the full 24h queue window and a day to recover from downtime.
	fileTTL = 48 * 60 * 60
)

func (c Client) submitOpenAI(ctx context.Context, batchID string, reqs []Request) (Job, error) {
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	form.WriteField("purpose", "batch")
	form.WriteField("expires_after[anchor]", "created_at")
	form.WriteField("expires_after[seconds]", strconv.Itoa(fileTTL))
	file, _ := form.CreateFormFile("file", "batch.jsonl")
	enc := json.NewEncoder(file)
	for _, r := range reqs {
		enc.Encode(map[string]any{
			"custom_id": r.ID, "method": "POST", "url": chatEndpoint,
			"body": map[string]any{
				"model": c.Model, "max_completion_tokens": maxTokens, "store": false,
				"messages": []map[string]string{
					{"role": "developer", "content": r.System},
					{"role": "user", "content": r.Input},
				},
			},
		})
	}
	form.Close()
	input, err := c.postID(ctx, "/v1/files", form.FormDataContentType(), &upload)
	if err != nil {
		// No billable request was attempted. Even an unacknowledged file expires.
		return Job{}, fmt.Errorf("%w: file upload failed", ErrRejected)
	}
	body, _ := json.Marshal(map[string]any{
		"input_file_id": input, "endpoint": chatEndpoint, "completion_window": "24h",
		"metadata":             map[string]string{"batch_id": batchID},
		"output_expires_after": map[string]any{"anchor": "created_at", "seconds": fileTTL},
	})
	id, err := c.postID(ctx, "/v1/batches", "application/json", bytes.NewReader(body))
	return Job{ID: id, InputFile: input}, err
}

func (c Client) pollOpenAI(ctx context.Context, job Job) (Job, []Result, bool, error) {
	data, err := c.call(ctx, "GET", "/v1/batches/"+job.ID, "", nil, maxLine)
	if err != nil {
		return job, nil, false, err
	}
	var batch struct {
		ID, Status string
		Input      string               `json:"input_file_id"`
		Output     string               `json:"output_file_id"`
		Errors     string               `json:"error_file_id"`
		Counts     *struct{ Total int } `json:"request_counts"`
	}
	if !decode(data, &batch) || batch.ID != job.ID || batch.Input != job.InputFile || !providerID.MatchString(batch.Input) {
		return job, nil, false, errInvalid
	}
	switch batch.Status {
	case "validating", "in_progress", "finalizing", "cancelling":
		return job, nil, false, nil
	case "completed", "expired", "cancelled", "failed":
		// Expired or cancelled batches can still contain billable successes.
	default:
		return job, nil, false, errInvalid
	}
	if (batch.Output != "" && (!providerID.MatchString(batch.Output) || batch.Output == batch.Input || batch.Output == batch.Errors || batch.Status == "failed")) ||
		(batch.Errors != "" && (!providerID.MatchString(batch.Errors) || batch.Errors == batch.Input)) ||
		(batch.Status == "completed" && batch.Output == "" && batch.Errors == "") {
		return job, nil, true, errInvalid
	}
	job.OutputFile, job.ErrorFile = batch.Output, batch.Errors
	var rows []Result
	if batch.Output != "" {
		rows, err = c.results(ctx, "/v1/files/"+batch.Output+"/content", rows, openAIResult)
	}
	if err == nil && batch.Errors != "" {
		rows, err = c.results(ctx, "/v1/files/"+batch.Errors+"/content", rows, func(line []byte) (Result, error) {
			row, err := openAIResult(line)
			if !row.Failed {
				return Result{}, errInvalid
			}
			return row, err
		})
	}
	if err == nil && batch.Status == "completed" && batch.Counts != nil && len(rows) != batch.Counts.Total {
		return job, nil, true, errInvalid
	}
	return job, rows, true, err
}

func openAIResult(line []byte) (Result, error) {
	var row struct {
		ID       string `json:"custom_id"`
		Error    *json.RawMessage
		Response struct {
			Status int `json:"status_code"`
			Body   struct {
				Error   *json.RawMessage
				Choices []struct {
					Finish  string `json:"finish_reason"`
					Message struct {
						Role, Content string
						Refusal       *string
						Calls         []json.RawMessage `json:"tool_calls"`
						Function      *json.RawMessage  `json:"function_call"`
					}
				}
				Usage struct {
					Input  int64 `json:"prompt_tokens"`
					Output int64 `json:"completion_tokens"`
				}
			}
		}
	}
	if !decode(line, &row) {
		return Result{}, errInvalid
	}
	body := row.Response.Body
	out := Result{ID: row.ID, InputTokens: body.Usage.Input, OutputTokens: body.Usage.Output}
	if row.Error != nil || body.Error != nil || row.Response.Status != 200 || len(body.Choices) != 1 {
		out.Failed = true
		return out, nil
	}
	choice := body.Choices[0]
	m := choice.Message
	if m.Role == "assistant" && choice.Finish == "stop" && m.Refusal == nil && len(m.Calls) == 0 && m.Function == nil {
		out.Text = m.Content
	}
	return out, nil
}
