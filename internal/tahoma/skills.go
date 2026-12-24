package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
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

type skillHistory struct {
	Proposal   int64
	Origin     string
	Source     json.RawMessage
	Proposer   string
	ProposedAt int64
	Reviewer   string
	ReviewedAt int64
}

type skillVersion struct {
	skillHistory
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
		WHERE c.kind = 'permanent' AND c.archived_at = 0
		GROUP BY p.key,p.value)
		SELECT v.name,v.version,v.description,v.connections,v.author,v.created_at,COALESCE(p.users,'[]'),
		COALESCE(h.id,0),COALESCE(h.origin,''),COALESCE(h.source,'null'::jsonb),COALESCE(h.proposer,''),COALESCE(h.proposed_at,0),
		COALESCE(h.reviewer,''),COALESCE(h.reviewed_at,0)
		FROM skill_versions v LEFT JOIN pins p ON p.name=v.name AND p.version=v.version::text
		LEFT JOIN skill_proposals h ON h.name=v.name AND h.published_version=v.version
		ORDER BY v.name,v.version DESC`)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer rows.Close()
	out := []skillVersion{}
	for rows.Next() {
		var v skillVersion
		if err := rows.Scan(&v.Name, &v.Version, &v.Description, &v.Connections, &v.Author, &v.CreatedAt, &v.Users,
			&v.Proposal, &v.Origin, &v.Source, &v.Proposer, &v.ProposedAt, &v.Reviewer, &v.ReviewedAt); err != nil {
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

// A public source is an attribution supplied by the proposer. Tahoma never
// follows it or uses it to materialize files. The saved snapshot is authoritative.
type skillSource struct {
	Repo, Path, Ref, Commit string
}

var (
	skillRepo   = regexp.MustCompile(`^[a-zA-Z0-9-]+/[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`)
	skillPath   = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9._-]*(/[a-zA-Z0-9_-][a-zA-Z0-9._-]*)*$`)
	skillCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func (s *Server) apiSubmitSkill(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string
		Base        int
		Files       map[string]string
		Connections []string
		Origin      string
		Source      *skillSource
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
	// Keep direct publication for clients of the original dashboard. A
	// proposal has its own URL so an older server can never publish it.
	if r.URL.Path == "/api/skill-proposals" {
		switch in.Origin {
		case "manual", "upload", "answer", "draft", "edit", "import":
		default:
			fail(w, 400, "invalid proposal origin")
			return
		}
		var source any
		if src := in.Source; src != nil {
			if len(src.Repo) > 256 || !skillRepo.MatchString(src.Repo) ||
				len(src.Path) > 512 || (src.Path != "" && !skillPath.MatchString(src.Path)) ||
				len(src.Ref) > 256 || !skillPath.MatchString(src.Ref) || !skillCommit.MatchString(src.Commit) {
				fail(w, 400, "invalid GitHub source")
				return
			}
			raw, _ := json.Marshal(src)
			source = string(raw)
		} else if in.Origin == "import" {
			fail(w, 400, "a GitHub commit is required")
			return
		}
		var id int64
		err = s.S.DB.QueryRowContext(r.Context(), `INSERT INTO skill_proposals (name,base,description,files,connections,origin,source,proposer,proposed_at)
			SELECT ?,?,?,?::jsonb,?::jsonb,?,?::jsonb,?,? WHERE (SELECT COALESCE(max(version),0) FROM skill_versions WHERE name=?)=?
			RETURNING id`, in.Name, in.Base, description, string(files), string(connections), in.Origin, source, actor, now(), in.Name, in.Base).Scan(&id)
		if err != nil {
			s.skillConflict(w, r, err)
			return
		}
		s.S.Audit(actor, "", "propose skill", fmt.Sprintf("%s v%d proposal %d", in.Name, in.Base+1, id))
		writeJSON(w, map[string]int64{"Proposal": id})
		return
	}
	var version int
	// Compare against the version the editor opened. The primary key also
	// fences two publishers that see the same latest version concurrently.
	err = s.S.DB.QueryRowContext(r.Context(), publishSkillSQL, in.Name, in.Base+1, description, string(files), string(connections), actor, now(), in.Name, in.Base).Scan(&version)
	if err != nil {
		s.skillConflict(w, r, err)
		return
	}
	s.S.Audit(actor, "", "publish skill", fmt.Sprintf("%s v%d", in.Name, version))
	writeJSON(w, map[string]int{"Version": version})
}

const publishSkillSQL = `INSERT INTO skill_versions (name,version,description,files,connections,author,created_at)
		SELECT ?,?,?,?::jsonb,?::jsonb,?,? WHERE (SELECT COALESCE(max(version),0) FROM skill_versions WHERE name=?)=?
		ON CONFLICT DO NOTHING RETURNING version`

func (s *Server) skillConflict(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, 409, "the skill or proposal has changed. Reload the library and review the latest version.")
		return
	}
	s.apiError(w, r, err)
}

// Superseded proposals are no longer actionable. All decisions recheck
// the base, including requests made from a tab left open during publication.
const openSkillProposal = `closed_at IS NULL AND base=(SELECT COALESCE(max(version),0) FROM skill_versions v WHERE v.name=p.name)`

func (s *Server) apiSkillProposals(w http.ResponseWriter, r *http.Request) {
	rows, err := s.S.DB.QueryContext(r.Context(), `SELECT id,name,base,description,connections,origin,COALESCE(source,'null'::jsonb),proposer,proposed_at,COALESCE(reviewer,''),COALESCE(reviewed_at,0)
		FROM skill_proposals p WHERE `+openSkillProposal+` ORDER BY id DESC`)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer rows.Close()
	type proposal struct {
		skillHistory
		Name, Description string
		Base              int
		Connections       json.RawMessage
	}
	out := []proposal{}
	for rows.Next() {
		var p proposal
		if err := rows.Scan(&p.Proposal, &p.Name, &p.Base, &p.Description, &p.Connections, &p.Origin, &p.Source, &p.Proposer, &p.ProposedAt, &p.Reviewer, &p.ReviewedAt); err != nil {
			s.apiError(w, r, err)
			return
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, out)
}

func (s *Server) apiSkillProposalFiles(w http.ResponseWriter, r *http.Request) {
	var files json.RawMessage
	err := s.S.DB.QueryRowContext(r.Context(), `SELECT files FROM skill_proposals p WHERE id=? AND `+openSkillProposal, pathID(r)).Scan(&files)
	if err != nil {
		s.skillConflict(w, r, err)
		return
	}
	writeJSON(w, files)
}

func (s *Server) apiDecideSkill(w http.ResponseWriter, r *http.Request) {
	ctx, actor, id, action := r.Context(), webActor(r), pathID(r), r.PathValue("action")
	tx, err := s.S.DB.Begin()
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer tx.Rollback()
	var name string
	var base int
	switch action {
	case "review", "decline":
		set := "reviewer=?, reviewed_at=?"
		where := "reviewer IS NULL AND "
		if action == "decline" {
			set, where = "closed_by=?, closed_at=?", ""
		}
		err = tx.QueryRowContext(ctx, `UPDATE skill_proposals p SET `+set+` WHERE id=? AND `+where+openSkillProposal+` RETURNING name,base`, actor, now(), id).Scan(&name, &base)
	case "approve":
		// Lock the reviewed snapshot against decline and repeat approvals.
		// No request field can replace any part of it at publication.
		var description, files, connections string
		err = tx.QueryRowContext(ctx, `SELECT name,base,description,files,connections FROM skill_proposals p
			WHERE id=? AND reviewer IS NOT NULL AND `+openSkillProposal+` FOR UPDATE`, id).Scan(&name, &base, &description, &files, &connections)
		if err == nil {
			var version int
			at := now()
			err = tx.QueryRowContext(ctx, publishSkillSQL, name, base+1, description, files, connections, actor, at, name, base).Scan(&version)
			if err == nil {
				_, err = tx.ExecContext(ctx, `UPDATE skill_proposals SET closed_by=?,closed_at=?,published_version=? WHERE id=?`, actor, at, version, id)
			}
		}
	default:
		fail(w, 400, "unknown review action")
		return
	}
	if err != nil {
		s.skillConflict(w, r, err)
		return
	}
	if err = tx.Commit(); err != nil {
		s.apiError(w, r, err)
		return
	}
	detail := fmt.Sprintf("%s v%d proposal %d", name, base+1, id)
	s.S.Audit(actor, "", action+" skill", detail)
	if action == "approve" {
		s.S.Audit(actor, "", "publish skill", detail)
	}
	writeJSON(w, map[string]bool{"ok": true})
}
