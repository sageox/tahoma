package tahoma

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// slackFileID guards the folder attachFiles names after a Slack file's id.
var slackFileID = regexp.MustCompile(`^F[A-Z0-9]+$`)

// attachFiles copies the files posted in Slack with the run's messages into its sandbox,
// each to attachments/<file id>/<name> in the home, and returns what the prompt says about
// them. A file it cannot fetch is listed with the reason, so the coworker can tell the
// person, and the turn goes on without it.
func (s *Server) attachFiles(ctx context.Context, sb sandbox.Sandbox, r Run) (string, error) {
	if len(r.Files) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("\n\nFiles posted in Slack, copied into your sandbox; open them with your tools to see what they hold:\n")
	for _, f := range r.Files {
		var data []byte
		tok, err := s.botToken(cmp.Or(f.Via, r.Coworker))
		// A file posted in a Slack Connect channel comes as a stub; files.info has the rest.
		if err == nil && f.URL == "" && !f.External {
			var out map[string]any
			if out, err = s.slackCall("files.info", tok, url.Values{"file": {f.ID}}); err == nil {
				raw, _ := json.Marshal(out["file"])
				json.Unmarshal(raw, &f)
			}
		}
		if err == nil && !slackFileID.MatchString(f.ID) {
			err = fmt.Errorf("Slack gave it the unexpected id %q", f.ID)
		}
		if err == nil {
			data, err = s.slackDownload(tok, f)
		}
		if err != nil {
			s.Log.Warn("slack file not copied", "run", r.ID, "file", f.ID, "err", err)
			fmt.Fprintf(&b, "- %s was not copied: %v\n", cmp.Or(f.Name, f.ID), err)
			continue
		}
		dst := path.Join(sb.Home(), "attachments", f.ID, attachmentName(f))
		if err := writeFile(ctx, sb, dst, data); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "- %s (%s, %d bytes)\n", dst, cmp.Or(f.Mimetype, "type unknown"), len(data))
	}
	return b.String(), nil
}

// attachmentName is a Slack file's name as one path segment, without control characters.
func attachmentName(f Attachment) string {
	n := path.Base(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, f.Name))
	if n == "." || n == ".." || n == "/" {
		return f.ID
	}
	return n
}

// readFile returns the file at p in the sandbox, an absolute path or one relative to its
// home, if it is at most limit bytes.
func readFile(ctx context.Context, sb sandbox.Sandbox, p string, limit int) ([]byte, error) {
	n := max(limit, 0)
	// Allow for GNU base64's 76-column line wrapping (~1.3% overhead) plus margin.
	maxOut := int64(base64.StdEncoding.EncodedLen(n)) + max(int64(64<<10), int64(n)/16)
	res, err := execT(sandbox.WithMaxOutput(ctx, maxOut), sb, 2*time.Minute, fmt.Sprintf(`f=%s
[ -f "$f" ] || { echo "there is no file $f" >&2; exit 3; }
[ "$(wc -c < "$f")" -le %d ] || { echo "$f is over %d bytes" >&2; exit 4; }
base64 < "$f"`, sandbox.ShellQuote(p), limit, limit), nil)
	if err != nil {
		return nil, err
	}
	if res.Exit == 3 {
		return nil, forUserf("there is no file %s", p)
	}
	if res.Exit == 4 || res.StdoutTruncated {
		return nil, forUserf("%s is over %d bytes", p, limit)
	}
	if res.Exit != 0 {
		return nil, fmt.Errorf("read file: exit %d", res.Exit)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(res.Stdout)), ""))
	if err != nil {
		return nil, err
	}
	if len(raw) > n {
		return nil, forUserf("%s is over %d bytes", p, limit)
	}
	return raw, nil
}

// writeFile writes data to dst (a plain unquoted path) with mode 0o600 (creating
// missing parent directories with mode 0o700), never passing data in command-line
// arguments when sb implements sandbox.FileWriter.
func writeFile(ctx context.Context, sb sandbox.Sandbox, dst string, data []byte) error {
	if fw, ok := sb.(sandbox.FileWriter); ok {
		c, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		return fw.WriteFile(c, dst, data)
	}
	return sandbox.ExecWriteFile(ctx, sb, dst, data)
}
