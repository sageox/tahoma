package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"go.yaml.in/yaml/v2"
)

// Only the files for the requested versions are read. Nothing resolves "latest"
// during a turn, so restoring a revision restores its exact skill code.
func (s *Store) skillFiles(ctx context.Context, cfg Config) (map[string]string, error) {
	if len(cfg.SkillVersions) == 0 {
		return cfg.Files, nil
	}
	pins, _ := json.Marshal(cfg.SkillVersions)
	rows, err := s.DB.QueryContext(ctx, `SELECT v.name, v.files FROM skill_versions v
		JOIN jsonb_each_text(?::jsonb) p ON v.name=p.key AND v.version::text=p.value`, string(pins))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[string]string{}
	maps.Copy(files, cfg.Files)
	missing := maps.Clone(cfg.SkillVersions)
	for rows.Next() {
		var name string
		var raw []byte
		if err := rows.Scan(&name, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &files); err != nil {
			return nil, err
		}
		delete(missing, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for name, v := range missing {
		return nil, forUserf("no library skill %s v%d", name, v)
	}
	return files, nil
}

type skillVersion struct {
	Name        string
	Version     int
	Description string
	Connections json.RawMessage
	Author      string
	CreatedAt   int64
	Users       json.RawMessage
}

// The dashboard lists metadata and current assignments. Opening a version
// fetches its files separately, so the picker never downloads the scripts.
func (s *Server) apiSkills(w http.ResponseWriter, r *http.Request) {
	rows, err := s.S.DB.QueryContext(r.Context(), `WITH pins AS (
		SELECT p.key AS name, p.value AS version, json_agg(json_build_object('ID',c.id,'Name',c.name) ORDER BY c.name) AS users
		FROM coworkers c JOIN revisions r ON r.coworker=c.id AND r.n=c.revision
		CROSS JOIN LATERAL jsonb_each_text(NULLIF(r.config::jsonb->'skill_versions','null'::jsonb)) p
		GROUP BY p.key,p.value)
		SELECT v.name,v.version,v.description,v.connections,v.author,v.created_at,COALESCE(p.users,'[]')
		FROM skill_versions v LEFT JOIN pins p ON p.name=v.name AND p.version=v.version::text
		ORDER BY v.name,v.version DESC`)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer rows.Close()
	out := []skillVersion{}
	for rows.Next() {
		var v skillVersion
		if err := rows.Scan(&v.Name, &v.Version, &v.Description, &v.Connections, &v.Author, &v.CreatedAt, &v.Users); err != nil {
			s.apiError(w, r, err)
			return
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, out)
}

func (s *Server) apiSkillVersion(w http.ResponseWriter, r *http.Request) {
	var files json.RawMessage
	err := s.S.DB.QueryRowContext(r.Context(), `SELECT files FROM skill_versions WHERE name=? AND version::text=?`, r.PathValue("name"), r.PathValue("version")).Scan(&files)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, files)
}

func (s *Server) apiPublishSkill(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string
		Base        int
		Files       map[string]string
		Connections []string
	}
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	prefix := "skills/" + in.Name + "/"
	for path, content := range in.Files {
		if strings.ContainsRune(content, 0) {
			fail(w, 400, "skill files must be text without NUL characters")
			return
		}
		if !strings.HasPrefix(path, prefix) || strings.Contains(path, "\\") || path == prefix+".tahoma" || strings.HasPrefix(path, prefix+".tahoma/") {
			fail(w, 400, "use only files inside "+prefix+" and leave .tahoma reserved")
			return
		}
	}
	if err := validateFiles(Config{Sandbox: "docker", Files: in.Files}); err != nil {
		fail(w, 400, err.Error())
		return
	}
	// The first YAML document is the frontmatter. Read the full description
	// for search, including folded and literal blocks. Local skills keep
	// their existing validation rules.
	var meta struct{ Name, Description string }
	err := yaml.Unmarshal([]byte(in.Files[prefix+"SKILL.md"]), &meta)
	description := strings.TrimSpace(meta.Description)
	if err != nil || meta.Name != in.Name || description == "" || strings.ContainsRune(description, 0) {
		fail(w, 400, "SKILL.md needs valid YAML frontmatter with a matching name and a description")
		return
	}
	for _, id := range in.Connections {
		if strings.TrimSpace(id) == "" || strings.ContainsRune(id, 0) {
			fail(w, 400, "invalid connection name")
			return
		}
	}
	if in.Base < 0 || in.Base >= 1<<31-1 {
		fail(w, 400, "invalid skill version or file content")
		return
	}
	slices.Sort(in.Connections)
	connections, _ := json.Marshal(append([]string{}, slices.Compact(in.Connections)...))
	files, _ := json.Marshal(in.Files)
	actor := webActor(r)
	var version int
	// Compare against the version the editor opened. The primary key also
	// fences two publishers that see the same latest version concurrently.
	err = s.S.DB.QueryRowContext(r.Context(), `INSERT INTO skill_versions (name,version,description,files,connections,author,created_at)
		SELECT ?,?,?,?::jsonb,?::jsonb,?,? WHERE (SELECT COALESCE(max(version),0) FROM skill_versions WHERE name=?)=?
		ON CONFLICT DO NOTHING RETURNING version`, in.Name, in.Base+1, description, string(files), string(connections), actor, now(), in.Name, in.Base).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, http.StatusConflict, "this skill has a newer version. Reload the library and review it before publishing")
		return
	}
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(actor, "", "publish skill", fmt.Sprintf("%s v%d", in.Name, version))
	writeJSON(w, map[string]int{"Version": version})
}
