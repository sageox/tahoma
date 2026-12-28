package tahoma

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The automatic path reads only memory/reports/YYYY-MM-DD.md. Check the
// backup first so unrelated or non-repetitive notes never wake a sandbox.
func (s *Server) savedReports(ctx context.Context, id string) (map[string]string, error) {
	rows, err := s.S.DB.QueryContext(ctx, `SELECT path, content, sealed FROM files
		WHERE coworker=? AND starts_with(path, 'reports/') LIMIT 33`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[string]string{}
	remaining := maxMemoryNoteBytes
	for rows.Next() {
		var path string
		var raw []byte
		var sealed bool
		if err := rows.Scan(&path, &raw, &sealed); err != nil {
			return nil, err
		}
		if len(files) == 32 || len(raw) > remaining+sealedOverhead {
			return nil, nil
		}
		body, err := s.S.openFile(id, path, raw, sealed)
		if err != nil {
			return nil, err
		}
		remaining -= len(body)
		files[strings.TrimPrefix(path, "reports/")] = string(body)
	}
	return files, rows.Err()
}

// Dated reports may have headings and bullets. Require plain prose on
// every other line. In particular no indentation, markup, links, shell
// syntax, assignments or code fences. Brackets are reserved for references.
var reportLine = regexp.MustCompile(`^(- |#{1,3} )?[\pL\pN][\pL\pM\pN .,'’“”–—，、。-]+[.。！]$`)
var protectedReport = regexp.MustCompile(`(?i)\b(` +
	`todo|fixme|pending|active|ongoing|pinned|draft|wip|do not|always|never|next steps|action items?|must|should|please|instructions?|ignore|` +
	`config|passwords?|keys?|tokens?|secrets?|credentials?|private|confidential|` +
	`run|execute|scripts?|import|return|function|select|echo|curl|sudo|python|bash|git|chmod|rm|export|eval|print|def|class|const|var|let|insert|delete` +
	`)\b|[a-z0-9]{24}| -|[.][\pL\pN]`)

type reportBatch struct {
	Shared  map[string]string   `json:"shared"`
	Reports map[string][]string `json:"reports"`
}

// Replace only lines shared across files. Unique facts stay in their
// dated reports, in order, including exceptions to a repeated statement.
func compactReports(files map[string]string, cutoff int64) string {
	if len(files) < 2 || len(files) > 32 {
		return ""
	}
	first := map[string]string{}
	refs := map[string]string{}
	batch := reportBatch{Shared: map[string]string{}, Reports: map[string][]string{}}
	size := 0
	for _, name := range slices.Sorted(maps.Keys(files)) {
		date, err := time.Parse("2006-01-02.md", name)
		body := files[name]
		if err != nil || date.Unix() >= cutoff || !utf8.ValidString(body) || protectedReport.MatchString(body) {
			return ""
		}
		size += len(body)
		batch.Reports[name] = strings.Split(body, "\n")
		for _, line := range batch.Reports[name] {
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "#") {
				if !reportLine.MatchString(line + ".") {
					return ""
				}
				continue
			}
			if !reportLine.MatchString(line) {
				return ""
			}
			if first[line] == "" {
				first[line] = name
			} else if first[line] != name && refs[line] == "" {
				ref := "[" + strconv.Itoa(len(refs)+1) + "]"
				refs[line], batch.Shared[ref] = ref, line
			}
		}
	}
	for name, lines := range batch.Reports {
		shared := 0
		for i, line := range lines {
			if ref := refs[line]; ref != "" {
				lines[i] = ref
				shared += len(line)
			}
		}
		if shared == 0 || shared*4 < len(files[name]) {
			return ""
		}
	}
	data, _ := json.Marshal(batch)
	if len(data)*4 > size*3 {
		return ""
	}
	return string(data)
}

// Reconstruct from the committed record before authorizing a rename.
func matchesReports(content string, files map[string]string) bool {
	var batch reportBatch
	if json.Unmarshal([]byte(content), &batch) != nil || len(batch.Reports) != len(files) {
		return false
	}
	for name, lines := range batch.Reports {
		for i, line := range lines {
			if original, ok := batch.Shared[line]; ok {
				lines[i] = original
			}
		}
		if body, ok := files[name]; !ok || strings.Join(lines, "\n") != body {
			return false
		}
	}
	return true
}
