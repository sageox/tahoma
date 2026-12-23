package dreambatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

type exchange struct {
	request string
	status  int
	body    string
}

func fixture(t *testing.T, provider string, steps ...exchange) (Client, <-chan *http.Request) {
	t.Helper()
	var calls atomic.Int32
	requests := make(chan *http.Request, len(steps))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(steps) {
			t.Errorf("unexpected call %d", i+1)
			w.WriteHeader(500)
			return
		}
		want := steps[i]
		if r.Method+" "+r.URL.RequestURI() != want.request {
			t.Errorf("request %d did not match %q", i+1, want.request)
		}
		if provider == "anthropic" {
			if r.Header.Get("x-api-key") != "private-key" || r.Header.Get("anthropic-version") != "2023-06-01" {
				t.Error("missing Anthropic headers")
			}
		} else if r.Header.Get("Authorization") != "Bearer private-key" {
			t.Error("missing OpenAI authorization")
		}
		body, _ := io.ReadAll(r.Body)
		req := r.Clone(t.Context())
		req.Body = io.NopCloser(bytes.NewReader(body))
		requests <- req
		if want.status == 0 {
			panic(http.ErrAbortHandler) // submission accepted, acknowledgement lost
		}
		if want.status == 302 {
			w.Header().Set("Location", "/private-redirect")
		}
		w.WriteHeader(want.status)
		io.WriteString(w, want.body)
	}))
	t.Cleanup(func() {
		srv.Close()
		if int(calls.Load()) != len(steps) {
			t.Errorf("got %d provider calls, want %d", calls.Load(), len(steps))
		}
	})
	return Client{Provider: provider, BaseURL: srv.URL, Key: "private-key", Model: "test-model", HTTP: srv.Client()}, requests
}

var inputs = []Request{{"a", "instructions", "first\nline"}, {"b", "rules", "second"}}

func TestAnthropic(t *testing.T) {
	ctx := t.Context()
	c, sent := fixture(t, "anthropic",
		exchange{"POST /v1/messages/batches", 200, `{"id":"msgbatch_1"}`},
		exchange{"GET /v1/messages/batches/msgbatch_1", 200, `{"id":"msgbatch_1","processing_status":"in_progress"}`},
		exchange{"GET /v1/messages/batches/msgbatch_1", 200, `{"id":"msgbatch_1","processing_status":"ended","results_url":"https://wrong.example.com"}`},
		exchange{"GET /v1/messages/batches/msgbatch_1/results", 200,
			`{"custom_id":"b","result":{"type":"succeeded","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"answer"}],"usage":{"input_tokens":7,"output_tokens":2}}}}
{"custom_id":"a","result":{"type":"errored","error":{"message":"private-input"}}}
`},
		exchange{"DELETE /v1/messages/batches/msgbatch_1", 404, ""},
	)
	job, err := c.Submit(ctx, "batch1", inputs)
	if err != nil || job.ID != "msgbatch_1" {
		t.Fatalf("submit: %v", err)
	}
	var submitted struct {
		Requests []struct {
			ID     string `json:"custom_id"`
			Params struct {
				Model, System string
				Tokens        int `json:"max_tokens"`
				Messages      []struct{ Role, Content string }
			}
		}
	}
	if json.NewDecoder((<-sent).Body).Decode(&submitted) != nil || len(submitted.Requests) != len(inputs) {
		t.Fatal("invalid request envelope")
	}
	for i, r := range submitted.Requests {
		p := r.Params
		if r.ID != inputs[i].ID || p.Model != c.Model || p.System != inputs[i].System || p.Tokens != 2048 ||
			len(p.Messages) != 1 || p.Messages[0].Role != "user" || p.Messages[0].Content != inputs[i].Input {
			t.Fatal("unexpected Anthropic request")
		}
	}
	if _, rows, done, err := c.Poll(ctx, job); err != nil || done || rows != nil {
		t.Fatalf("early results: %v", err)
	}
	updated, rows, done, err := c.Poll(ctx, job)
	want := []Result{{ID: "b", Text: "answer", InputTokens: 7, OutputTokens: 2}, {ID: "a", Failed: true}}
	if err != nil || !done || updated != job || !slices.Equal(rows, want) {
		t.Fatalf("unexpected results: %+v, %v", rows, err)
	}
	if err := c.Cleanup(ctx, job); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAI(t *testing.T) {
	ctx := t.Context()
	c, sent := fixture(t, "openai",
		exchange{"POST /v1/files", 200, `{"id":"file-in"}`},
		exchange{"POST /v1/batches", 200, `{"id":"batch_1"}`},
		exchange{"GET /v1/batches/batch_1", 200, `{"id":"batch_1","input_file_id":"file-in","status":"finalizing"}`},
		exchange{"GET /v1/batches/batch_1", 200, `{"id":"batch_1","input_file_id":"file-in","status":"expired","output_file_id":"file-out","error_file_id":"file-err"}`},
		exchange{"GET /v1/files/file-out/content", 200,
			`{"custom_id":"b","error":null,"response":{"status_code":200,"body":{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"answer","refusal":null}}],"usage":{"prompt_tokens":5,"completion_tokens":3}}}}`},
		exchange{"GET /v1/files/file-err/content", 200, `{"custom_id":"a","response":null,"error":{"code":"batch_expired","message":"private-input"}}`},
		exchange{"DELETE /v1/files/file-in", 500, "private-input"},
		exchange{"DELETE /v1/files/file-out", 204, ""},
		exchange{"DELETE /v1/files/file-err", 404, ""},
	)
	job, err := c.Submit(ctx, "batch1", inputs)
	if err != nil || job != (Job{ID: "batch_1", InputFile: "file-in"}) {
		t.Fatalf("submit: %+v, %v", job, err)
	}
	upload := <-sent
	file, info, err := upload.FormFile("file")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if !strings.HasSuffix(info.Filename, ".jsonl") || upload.FormValue("purpose") != "batch" ||
		upload.FormValue("expires_after[anchor]") != "created_at" || upload.FormValue("expires_after[seconds]") != "172800" {
		t.Fatal("unexpected upload parameters")
	}
	data, _ := io.ReadAll(file)
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != len(inputs) {
		t.Fatal("wrong number of JSONL records")
	}
	for i, line := range lines {
		var row struct {
			ID          string `json:"custom_id"`
			Method, URL string
			Body        struct {
				Model    string
				Tokens   int `json:"max_completion_tokens"`
				Store    *bool
				Messages []struct{ Role, Content string }
			}
		}
		b := &row.Body
		if json.Unmarshal(line, &row) != nil || row.ID != inputs[i].ID || row.Method != "POST" || row.URL != "/v1/chat/completions" ||
			b.Model != c.Model || b.Tokens != 2048 || b.Store == nil || *b.Store || len(b.Messages) != 2 ||
			b.Messages[0].Role != "developer" || b.Messages[0].Content != inputs[i].System || b.Messages[1].Role != "user" || b.Messages[1].Content != inputs[i].Input {
			t.Fatal("unexpected OpenAI request")
		}
	}
	var submitted struct {
		Input    string `json:"input_file_id"`
		Endpoint string
		Window   string `json:"completion_window"`
		Metadata map[string]string
		Expiry   struct {
			Anchor  string
			Seconds int
		} `json:"output_expires_after"`
	}
	if json.NewDecoder((<-sent).Body).Decode(&submitted) != nil || submitted.Input != "file-in" || submitted.Endpoint != "/v1/chat/completions" ||
		submitted.Window != "24h" || submitted.Metadata["batch_id"] != "batch1" || submitted.Expiry.Anchor != "created_at" || submitted.Expiry.Seconds != 172800 {
		t.Fatal("unexpected batch parameters")
	}
	if _, rows, done, err := c.Poll(ctx, job); err != nil || done || rows != nil {
		t.Fatalf("early results: %v", err)
	}
	job, rows, done, err := c.Poll(ctx, job)
	want := []Result{{ID: "b", Text: "answer", InputTokens: 5, OutputTokens: 3}, {ID: "a", Failed: true}}
	if err != nil || !done || job.OutputFile != "file-out" || job.ErrorFile != "file-err" || !slices.Equal(rows, want) {
		t.Fatalf("unexpected results: %+v, %v", rows, err)
	}
	if err := c.Cleanup(ctx, job); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("cleanup: %v", err)
	}
}

func TestSubmitFailure(t *testing.T) {
	for _, tc := range []struct {
		code     int
		rejected bool
	}{{400, true}, {429, true}, {408, false}, {502, false}, {302, false}, {200, false}, {0, false}} {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			c, _ := fixture(t, "openai",
				exchange{"POST /v1/files", 200, `{"id":"file-in"}`},
				exchange{"POST /v1/batches", tc.code, `{"id":"../private"}`},
			)
			job, err := c.Submit(t.Context(), "batch1", inputs)
			if job != (Job{InputFile: "file-in"}) || err == nil || errors.Is(err, ErrRejected) != tc.rejected || strings.Contains(err.Error(), "private") {
				t.Fatalf("failed submission: %+v, %v", job, err)
			}
		})
	}
}

func TestInvalidResults(t *testing.T) {
	const first = `{"custom_id":"a","result":{"type":"expired"}}` + "\n"
	for _, bad := range []string{first, `{"custom_id":"b","custom_id":"c","result":{"type":"expired"}}`, `{"custom_id":"b"`,
		`{"custom_id":"b","result":{"type":"private"}}`, first + "trailing", strings.Repeat("x", maxLine+1)} {
		c, _ := fixture(t, "anthropic",
			exchange{"GET /v1/messages/batches/job", 200, `{"id":"job","processing_status":"ended"}`},
			exchange{"GET /v1/messages/batches/job/results", 200, first + bad},
		)
		_, rows, _, err := c.Poll(t.Context(), Job{ID: "job"})
		if err == nil || rows != nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("invalid data accepted: %+v, %v", rows, err)
		}
	}
}

func TestRejectIncompleteOrNonTextResults(t *testing.T) {
	c, _ := fixture(t, "openai",
		exchange{"GET /v1/batches/job", 200, `{"id":"job","input_file_id":"file-in","status":"completed","output_file_id":"file-out"}`},
		exchange{"GET /v1/files/file-out/content", 200,
			`{"custom_id":"a","response":{"status_code":200,"body":{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"partial"}}]}}}
{"custom_id":"b","response":{"status_code":200,"body":{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"unsafe","tool_calls":[{}]}}]}}}
{"custom_id":"c","response":{"status_code":200,"body":{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"unsafe","refusal":"declined"}}]}}}`},
	)
	_, rows, done, err := c.Poll(t.Context(), Job{ID: "job", InputFile: "file-in"})
	if err != nil || !done || len(rows) != 3 {
		t.Fatal("unexpected poll failure")
	}
	for _, row := range rows {
		if !row.Failed || row.Text != "" {
			t.Error("returned unsafe text")
		}
	}
}

func TestValidation(t *testing.T) {
	c, _ := fixture(t, "openai")
	for _, reqs := range [][]Request{nil, {inputs[0], inputs[0]}, make([]Request, 33), {{"bad/id", "rules", "input"}}, {{"a", "rules", strings.Repeat("x", (96<<10)+1)}}} {
		if _, err := c.Submit(t.Context(), "batch1", reqs); !errors.Is(err, ErrRejected) {
			t.Fatalf("bad input: %v", err)
		}
	}
	if _, _, _, err := c.Poll(t.Context(), Job{ID: "../private"}); err == nil {
		t.Fatal("accepted bad job ID")
	}
	if err := c.Cleanup(t.Context(), Job{InputFile: "../private"}); err == nil {
		t.Fatal("accepted bad file ID")
	}
	for _, base := range []string{"http://example.com", "https://user:pass@example.com", "https://example.com/?private", "https://example.com/v1"} {
		c.BaseURL = base
		if c.Validate() == nil {
			t.Error("accepted invalid origin")
		}
	}
}

func TestPollRejectsUntrustedFiles(t *testing.T) {
	for _, body := range []string{
		`{"id":"other","status":"completed","input_file_id":"file-in","output_file_id":"file-out"}`,
		`{"id":"job","status":"completed","input_file_id":"unrelated","output_file_id":"file-out"}`,
		`{"id":"job","status":"completed","input_file_id":"file-in","output_file_id":"../private"}`,
		`{"id":"job","status":"completed","input_file_id":"file-in","output_file_id":"file-in"}`,
	} {
		c, _ := fixture(t, "openai", exchange{"GET /v1/batches/job", 200, body})
		job, rows, _, err := c.Poll(t.Context(), Job{ID: "job", InputFile: "file-in"})
		if err == nil || rows != nil || job.OutputFile != "" {
			t.Fatalf("untrusted file: %+v, %v", job, err)
		}
	}
}

func TestPollRejectsPartialDownloads(t *testing.T) {
	for _, code := range []int{200, 206, 302} {
		c, _ := fixture(t, "openai",
			exchange{"GET /v1/batches/job", 200, `{"id":"job","status":"completed","input_file_id":"file-in","output_file_id":"file-out","request_counts":{"total":2}}`},
			exchange{"GET /v1/files/file-out/content", code, `{"custom_id":"a","response":{"status_code":400}}`},
		)
		job, rows, _, err := c.Poll(t.Context(), Job{ID: "job", InputFile: "file-in"})
		if err == nil || rows != nil || job.OutputFile != "file-out" {
			t.Fatalf("partial download: %+v, %v", job, err)
		}
	}
}
