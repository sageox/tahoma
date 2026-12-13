package tahoma

import (
	"cmp"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

// Group is a named set of coworkers the dashboard's sidebar shows together, under a heading
// a person can collapse. Groups are for every coworker alike: they sort the dashboard and
// change nothing about how a coworker runs.
type Group struct {
	ID   int64
	Name string
}

// maxGroupName keeps a group's heading to one line of the sidebar.
const maxGroupName = 40

func groupName(name string) (string, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return "", forUser(errors.New("name the group"))
	case utf8.RuneCountInString(name) > maxGroupName:
		return "", forUserf("a group's name is at most %d characters", maxGroupName)
	}
	return name, nil
}

// pgCode is the Postgres error code of err (23505 for a unique index's refusal), or "".
func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// takenGroupName turns coworker_groups_name's refusal into a message a person can act on.
func takenGroupName(name string, err error) error {
	if pgCode(err) == "23505" {
		return forUserf("a group named %q already exists", name)
	}
	return err
}

// Groups returns every group, by name.
func (s *Store) Groups() ([]Group, error) {
	rows, err := s.DB.Query(`SELECT id, name FROM coworker_groups ORDER BY lower(name), id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Group{}
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) CreateGroup(name, author string) (Group, error) {
	name, err := groupName(name)
	if err != nil {
		return Group{}, err
	}
	g := Group{Name: name}
	err = s.DB.QueryRow(`INSERT INTO coworker_groups (name, created_by, created_at) VALUES (?,?,?) RETURNING id`,
		name, author, now()).Scan(&g.ID)
	return g, takenGroupName(name, err)
}

// RenameGroup names group id name and returns the name it had.
func (s *Store) RenameGroup(id int64, name string) (string, error) {
	name, err := groupName(name)
	if err != nil {
		return "", err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var old string
	if err := tx.QueryRow(`SELECT name FROM coworker_groups WHERE id = ? FOR UPDATE`, id).Scan(&old); err != nil {
		return "", notFound(err)
	}
	if _, err := tx.Exec(`UPDATE coworker_groups SET name = ? WHERE id = ?`, name, id); err != nil {
		return "", takenGroupName(name, err)
	}
	return old, tx.Commit()
}

// DeleteGroup deletes group id and returns its name. Its coworkers are left in no group
// (coworkers.group_id's ON DELETE SET NULL).
func (s *Store) DeleteGroup(id int64) (string, error) {
	var name string
	err := s.DB.QueryRow(`DELETE FROM coworker_groups WHERE id = ? RETURNING name`, id).Scan(&name)
	return name, notFound(err)
}

// SetGroup puts the coworker in group (0: in none) and returns the group's name ("" for
// none). One statement, so a group deleted meanwhile is refused by the foreign key rather
// than left as a dangling id.
func (s *Store) SetGroup(coworker string, group int64) (string, error) {
	var id any // NULL for none
	if group != 0 {
		id = group
	}
	var name string
	err := s.DB.QueryRow(`UPDATE coworkers c SET group_id = ? WHERE c.id = ?
		RETURNING coalesce((SELECT name FROM coworker_groups WHERE id = c.group_id), '')`, id, coworker).Scan(&name)
	if pgCode(err) == "23503" {
		return "", forUser(errors.New("that group no longer exists"))
	}
	return name, notFound(err)
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// apiCreateGroup adds a group, {"Name": "Reviewers"}, and answers it with its ID.
func (s *Server) apiCreateGroup(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name string }
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	actor := webActor(r)
	g, err := s.S.CreateGroup(in.Name, actor)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(actor, "", "group create", g.Name)
	writeJSON(w, g)
}

// apiRenameGroup renames a group, {"Name": "Ops"}.
func (s *Server) apiRenameGroup(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name string }
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	old, err := s.S.RenameGroup(pathID(r), in.Name)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(webActor(r), "", "group rename", old+" → "+strings.TrimSpace(in.Name))
	writeJSON(w, map[string]any{"ok": true})
}

// apiDeleteGroup deletes a group; its coworkers stay, in no group.
func (s *Server) apiDeleteGroup(w http.ResponseWriter, r *http.Request) {
	name, err := s.S.DeleteGroup(pathID(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(webActor(r), "", "group delete", name)
	writeJSON(w, map[string]any{"ok": true})
}

// apiSetGroup moves a coworker into a group, {"Group": 3}, or out of every group, {"Group": 0}.
func (s *Server) apiSetGroup(w http.ResponseWriter, r *http.Request) {
	var in struct{ Group int64 }
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	id := r.PathValue("id")
	name, err := s.S.SetGroup(id, in.Group)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(webActor(r), id, "group", cmp.Or(name, "no group"))
	writeJSON(w, map[string]any{"ok": true})
}
