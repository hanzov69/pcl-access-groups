// Package directory is the module's database: the people of the server, the
// groups, and who is in which.
//
// Every statement is written once for both engines. Times are RFC 3339 text
// in UTC on both, and placeholders are $n, which SQLite and Postgres both
// read.
package directory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// textTime keeps every fraction digit, so the text orders as time.
const textTime = "2006-01-02T15:04:05.000000000Z07:00"

// Source says where the module learned of a person, or of a membership.
type Source string

const (
	// SourceDirectory is the server's own list of accounts.
	SourceDirectory Source = "directory"
	// SourceIDP is the identity provider.
	SourceIDP Source = "idp"
	// SourceManual is an administrator.
	SourceManual Source = "manual"
	// SourceSeen is the person having opened the module's page.
	SourceSeen Source = "seen"
)

// rank orders the sources of a person by how much they say: a person the
// identity provider lists is not turned back into one merely seen.
func rank(s Source) int {
	switch s {
	case SourceIDP:
		return 3
	case SourceDirectory:
		return 2
	case SourceManual:
		return 1
	case SourceSeen:
	}

	return 0
}

// The refusals of this package.
var (
	// ErrNoPerson reports a subject the directory does not hold.
	ErrNoPerson = errors.New("directory: no such person")
	// ErrNoGroup reports a group the directory does not hold.
	ErrNoGroup = errors.New("directory: no such group")
	// ErrNameTaken reports a group name another group already has.
	ErrNameTaken = errors.New("directory: another group has that name")
	// ErrProvided reports a change to something the identity provider or
	// the server's own directory holds, which is changed there.
	ErrProvided = errors.New("directory: that is held by the identity provider or the server")
)

// Store is the directory on one database handle.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// New returns the directory on db. now is the clock, time.Now outside a test.
func New(db *sql.DB, now func() time.Time) *Store { return &Store{db: db, now: now} }

func (s *Store) at() string { return s.now().UTC().Format(textTime) }

// Person is somebody who can sign in.
type Person struct {
	Subject, Name, Email string
	Source               Source
}

// Group is a group, with how many people are in it.
type Group struct {
	ID         int64
	Name       string
	Source     Source
	ExternalID string
	Members    int
}

// Member is one person with the groups they are in.
type Member struct {
	Person

	// Group is their default group: the one marked so, or their only one.
	// Nil when they are in none, or in several with none marked.
	Group  *Group
	Groups []Group
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// SeePerson records a person, or what is newly known of one already held. A
// name or an address already held is kept when none is given, and a source
// that says more is not replaced by one that says less.
func (s *Store) SeePerson(ctx context.Context, p Person) error {
	return s.seePerson(ctx, s.db, p)
}

func (s *Store) seePerson(ctx context.Context, db execer, p Person) error {
	if p.Subject == "" {
		return nil
	}

	var held string

	err := db.QueryRowContext(ctx, `SELECT source FROM people WHERE subject = $1`, p.Subject).Scan(&held)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = db.ExecContext(ctx,
			`INSERT INTO people (subject, name, email, source, updated_at) VALUES ($1, $2, $3, $4, $5)`,
			p.Subject, p.Name, p.Email, string(p.Source), s.at())
	case err == nil:
		source := p.Source
		if rank(Source(held)) > rank(source) {
			source = Source(held)
		}

		_, err = db.ExecContext(ctx, `
			UPDATE people SET
				name = CASE WHEN $2 = '' THEN name ELSE $2 END,
				email = CASE WHEN $3 = '' THEN email ELSE $3 END,
				source = $4, updated_at = $5
			WHERE subject = $1`, p.Subject, p.Name, p.Email, string(source), s.at())
	}

	if err != nil {
		return fmt.Errorf("record %s: %w", p.Subject, err)
	}

	return nil
}

// RemovePerson forgets a person an administrator added or the module merely
// saw, with their memberships. One the identity provider or the server lists
// would only come back, and is refused.
func (s *Store) RemovePerson(ctx context.Context, subject string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("remove %s: %w", subject, err)
	}

	defer func() { _ = tx.Rollback() }()

	var source string

	err = tx.QueryRowContext(ctx, `SELECT source FROM people WHERE subject = $1`, subject).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoPerson
	}

	if err != nil {
		return fmt.Errorf("remove %s: %w", subject, err)
	}

	if s := Source(source); s == SourceIDP || s == SourceDirectory {
		return ErrProvided
	}

	if _, err = tx.ExecContext(ctx, `DELETE FROM memberships WHERE subject = $1`, subject); err != nil {
		return fmt.Errorf("remove %s: %w", subject, err)
	}

	if _, err = tx.ExecContext(ctx, `DELETE FROM people WHERE subject = $1`, subject); err != nil {
		return fmt.Errorf("remove %s: %w", subject, err)
	}

	return tx.Commit()
}

// People answers everybody the directory holds, by name and then subject,
// each with their groups.
func (s *Store) People(ctx context.Context) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT subject, name, email, source FROM people ORDER BY LOWER(name), subject`)
	if err != nil {
		return nil, fmt.Errorf("read the people: %w", err)
	}

	var (
		out   []Member
		index = map[string]int{}
	)

	for rows.Next() {
		var (
			m      Member
			source string
		)

		if err = rows.Scan(&m.Subject, &m.Name, &m.Email, &source); err != nil {
			_ = rows.Close()

			return nil, fmt.Errorf("read the people: %w", err)
		}

		m.Source = Source(source)
		index[m.Subject] = len(out)
		out = append(out, m)
	}

	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read the people: %w", err)
	}

	rows, err = s.db.QueryContext(ctx, `
		SELECT m.subject, m.is_default, g.id, g.name, g.source, g.external_id
		FROM memberships m JOIN ugroups g ON g.id = m.group_id ORDER BY LOWER(g.name)`)
	if err != nil {
		return nil, fmt.Errorf("read the memberships: %w", err)
	}

	defer func() { _ = rows.Close() }()

	marked := map[string]int64{}

	for rows.Next() {
		var (
			subject, source string
			isDefault       int
			g               Group
		)

		if err = rows.Scan(&subject, &isDefault, &g.ID, &g.Name, &source, &g.ExternalID); err != nil {
			return nil, fmt.Errorf("read the memberships: %w", err)
		}

		i, held := index[subject]
		if !held {
			continue
		}

		g.Source = Source(source)
		out[i].Groups = append(out[i].Groups, g)

		if isDefault != 0 {
			marked[subject] = g.ID
		}
	}

	for i := range out {
		out[i].Group = defaultOf(out[i].Groups, marked[out[i].Subject])
	}

	return out, rows.Err()
}

// defaultOf picks a person's default group: the one marked, else their only
// one.
func defaultOf(groups []Group, marked int64) *Group {
	for i := range groups {
		if groups[i].ID == marked {
			return &groups[i]
		}
	}

	if len(groups) == 1 {
		return &groups[0]
	}

	return nil
}

// Person answers one person with their groups, and ErrNoPerson for a subject
// the directory does not hold.
func (s *Store) Person(ctx context.Context, subject string) (Member, error) {
	people, err := s.People(ctx)
	if err != nil {
		return Member{}, err
	}

	for _, p := range people {
		if p.Subject == subject {
			return p, nil
		}
	}

	return Member{}, ErrNoPerson
}

// Groups answers every group by name, with how many people are in each.
func (s *Store) Groups(ctx context.Context) ([]Group, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT g.id, g.name, g.source, g.external_id, COUNT(m.subject)
		FROM ugroups g LEFT JOIN memberships m ON m.group_id = g.id
		GROUP BY g.id, g.name, g.source, g.external_id ORDER BY LOWER(g.name)`)
	if err != nil {
		return nil, fmt.Errorf("read the groups: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var out []Group

	for rows.Next() {
		var (
			g      Group
			source string
		)

		if err = rows.Scan(&g.ID, &g.Name, &source, &g.ExternalID, &g.Members); err != nil {
			return nil, fmt.Errorf("read the groups: %w", err)
		}

		g.Source = Source(source)
		out = append(out, g)
	}

	return out, rows.Err()
}

func key(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// AddGroup makes a group an administrator named.
func (s *Store) AddGroup(ctx context.Context, name string) (Group, error) {
	name = strings.TrimSpace(name)
	g := Group{Name: name, Source: SourceManual}

	var taken int

	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ugroups WHERE name_key = $1`, key(name)).
		Scan(&taken); err != nil {
		return Group{}, fmt.Errorf("add the group %s: %w", name, err)
	}

	if taken > 0 {
		return Group{}, ErrNameTaken
	}

	err := s.db.QueryRowContext(ctx, `
		INSERT INTO ugroups (name, name_key, source, created_at) VALUES ($1, $2, 'manual', $3) RETURNING id`,
		name, key(name), s.at()).Scan(&g.ID)
	if err != nil {
		return Group{}, fmt.Errorf("add the group %s: %w", name, err)
	}

	return g, nil
}

// RenameGroup renames a group an administrator made. One the identity
// provider holds is renamed there.
func (s *Store) RenameGroup(ctx context.Context, id int64, name string) error {
	name = strings.TrimSpace(name)

	var source string

	err := s.db.QueryRowContext(ctx, `SELECT source FROM ugroups WHERE id = $1`, id).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoGroup
	}

	if err != nil {
		return fmt.Errorf("rename group %d: %w", id, err)
	}

	if Source(source) == SourceIDP {
		return ErrProvided
	}

	var taken int

	if err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ugroups WHERE name_key = $1 AND id <> $2`, key(name), id).Scan(&taken); err != nil {
		return fmt.Errorf("rename group %d: %w", id, err)
	}

	if taken > 0 {
		return ErrNameTaken
	}

	if _, err = s.db.ExecContext(ctx,
		`UPDATE ugroups SET name = $2, name_key = $3 WHERE id = $1`, id, name, key(name)); err != nil {
		return fmt.Errorf("rename group %d: %w", id, err)
	}

	return nil
}

// DeleteGroup deletes a group an administrator made, and answers the people
// who were in it. One the identity provider holds would only come back, and
// is refused.
func (s *Store) DeleteGroup(ctx context.Context, id int64) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("delete group %d: %w", id, err)
	}

	defer func() { _ = tx.Rollback() }()

	var source string

	err = tx.QueryRowContext(ctx, `SELECT source FROM ugroups WHERE id = $1`, id).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoGroup
	}

	if err != nil {
		return nil, fmt.Errorf("delete group %d: %w", id, err)
	}

	if Source(source) == SourceIDP {
		return nil, ErrProvided
	}

	members, err := subjects(ctx, tx, `SELECT subject FROM memberships WHERE group_id = $1`, id)
	if err != nil {
		return nil, err
	}

	// The memberships are deleted here and not left to the cascade: SQLite
	// honours it only with foreign keys switched on for the connection.
	if _, err = tx.ExecContext(ctx, `DELETE FROM memberships WHERE group_id = $1`, id); err != nil {
		return nil, fmt.Errorf("delete group %d: %w", id, err)
	}

	if _, err = tx.ExecContext(ctx, `DELETE FROM ugroups WHERE id = $1`, id); err != nil {
		return nil, fmt.Errorf("delete group %d: %w", id, err)
	}

	return members, tx.Commit()
}

func subjects(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read the members: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var out []string

	for rows.Next() {
		var subject string
		if err = rows.Scan(&subject); err != nil {
			return nil, fmt.Errorf("read the members: %w", err)
		}

		out = append(out, subject)
	}

	return out, rows.Err()
}

// SetGroup makes a group a person's default, putting them in it when they
// are not, and takes them out of every other group an administrator put them
// in. A nil group leaves them with no default and in no such group. Their
// memberships from the identity provider stay: those are changed there.
func (s *Store) SetGroup(ctx context.Context, subject string, groupID *int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set the group of %s: %w", subject, err)
	}

	defer func() { _ = tx.Rollback() }()

	var held int

	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM people WHERE subject = $1`, subject).Scan(&held); err != nil {
		return fmt.Errorf("set the group of %s: %w", subject, err)
	}

	if held == 0 {
		return ErrNoPerson
	}

	if groupID != nil {
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ugroups WHERE id = $1`, *groupID).Scan(&held); err != nil {
			return fmt.Errorf("set the group of %s: %w", subject, err)
		}

		if held == 0 {
			return ErrNoGroup
		}

		// Who is in a provider's group is decided at the provider. A person
		// it lists there may make the group their default, and nobody else
		// is put in it from here: the next sync would take them out again.
		var source string

		var member int

		if err = tx.QueryRowContext(ctx, `SELECT source FROM ugroups WHERE id = $1`, *groupID).Scan(&source); err != nil {
			return fmt.Errorf("set the group of %s: %w", subject, err)
		}

		if err = tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM memberships WHERE subject = $1 AND group_id = $2`, subject, *groupID).
			Scan(&member); err != nil {
			return fmt.Errorf("set the group of %s: %w", subject, err)
		}

		if Source(source) == SourceIDP && member == 0 {
			return ErrProvided
		}
	}

	keep := int64(-1)
	if groupID != nil {
		keep = *groupID
	}

	steps := []struct {
		query string
		args  []any
	}{
		{`DELETE FROM memberships WHERE subject = $1 AND source = 'manual' AND group_id <> $2`, []any{subject, keep}},
		{`UPDATE memberships SET is_default = 0 WHERE subject = $1`, []any{subject}},
	}

	if groupID != nil {
		steps = append(steps, struct {
			query string
			args  []any
		}{`
			INSERT INTO memberships (subject, group_id, source, is_default) VALUES ($1, $2, 'manual', 1)
			ON CONFLICT (subject, group_id) DO UPDATE SET is_default = 1`, []any{subject, *groupID}})
	}

	for _, step := range steps {
		if _, err = tx.ExecContext(ctx, step.query, step.args...); err != nil {
			return fmt.Errorf("set the group of %s: %w", subject, err)
		}
	}

	return tx.Commit()
}

// Provided is what the identity provider holds: the people, and the groups
// with the subjects in each.
type Provided struct {
	People []Person
	Groups []ProvidedGroup
}

// ProvidedGroup is one group of the identity provider.
type ProvidedGroup struct {
	ExternalID, Name string
	Members          []string
}

// Sync brings the directory to what the identity provider holds, in one
// transaction: its people, its groups and who is in them. A group there with
// the name of one an administrator made here takes that group over, and who
// is in it is from then on what the provider says: a person put in it by hand
// whom the provider does not list there leaves it. A group or a membership
// the provider no longer holds goes. Groups an administrator made that the
// provider does not have, and who is in them, are left alone.
func (s *Store) Sync(ctx context.Context, p Provided) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sync with the identity provider: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	for _, person := range p.People {
		person.Source = SourceIDP
		if err = s.seePerson(ctx, tx, person); err != nil {
			return err
		}
	}

	if _, err = tx.ExecContext(ctx, `DELETE FROM memberships WHERE source = 'idp' AND is_default = 0`); err != nil {
		return fmt.Errorf("clear the provider's memberships: %w", err)
	}

	// A membership the person made their default is kept through the sync
	// when the provider still holds it, and turned into nothing otherwise.
	if _, err = tx.ExecContext(ctx, `UPDATE memberships SET source = 'manual' WHERE source = 'idp'`); err != nil {
		return fmt.Errorf("clear the provider's memberships: %w", err)
	}

	kept := map[int64]bool{}
	stale := map[int64]bool{}

	rows, err := tx.QueryContext(ctx, `SELECT id FROM ugroups WHERE source = 'idp'`)
	if err != nil {
		return fmt.Errorf("read the provider's groups: %w", err)
	}

	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()

			return fmt.Errorf("read the provider's groups: %w", err)
		}

		stale[id] = true
	}

	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("read the provider's groups: %w", err)
	}

	for _, g := range p.Groups {
		id, groupErr := s.provided(ctx, tx, g)
		if groupErr != nil {
			return groupErr
		}

		kept[id] = true

		for _, subject := range g.Members {
			if _, err = tx.ExecContext(ctx, `
				INSERT INTO memberships (subject, group_id, source, is_default) VALUES ($1, $2, 'idp', 0)
				ON CONFLICT (subject, group_id) DO UPDATE SET source = 'idp'`, subject, id); err != nil {
				return fmt.Errorf("record who is in %s: %w", g.Name, err)
			}
		}
	}

	for id := range stale {
		if kept[id] {
			continue
		}

		if _, err = tx.ExecContext(ctx, `DELETE FROM memberships WHERE group_id = $1`, id); err != nil {
			return fmt.Errorf("drop a group the provider no longer holds: %w", err)
		}

		if _, err = tx.ExecContext(ctx, `DELETE FROM ugroups WHERE id = $1`, id); err != nil {
			return fmt.Errorf("drop a group the provider no longer holds: %w", err)
		}
	}

	// What was a default in a provider's group the person has left is now a
	// hand-made membership of a provider's group, which is nothing.
	if _, err = tx.ExecContext(ctx, `
		DELETE FROM memberships WHERE source = 'manual'
			AND group_id IN (SELECT id FROM ugroups WHERE source = 'idp')`); err != nil {
		return fmt.Errorf("clear the provider's memberships: %w", err)
	}

	if _, err = tx.ExecContext(ctx, `
		INSERT INTO kv (key, value) VALUES ('idp.synced_at', $1)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, s.at()); err != nil {
		return fmt.Errorf("record the sync: %w", err)
	}

	return tx.Commit()
}

// provided answers the id of the group the provider holds, making it, or
// taking over the group of that name, when the directory has none for it.
func (s *Store) provided(ctx context.Context, tx *sql.Tx, g ProvidedGroup) (int64, error) {
	name := strings.TrimSpace(g.Name)

	var id int64

	err := tx.QueryRowContext(ctx,
		`SELECT id FROM ugroups WHERE source = 'idp' AND external_id = $1`, g.ExternalID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `SELECT id FROM ugroups WHERE name_key = $1`, key(name)).Scan(&id)
	}

	switch {
	case errors.Is(err, sql.ErrNoRows):
		err = tx.QueryRowContext(ctx, `
			INSERT INTO ugroups (name, name_key, source, external_id, created_at)
			VALUES ($1, $2, 'idp', $3, $4) RETURNING id`, name, key(name), g.ExternalID, s.at()).Scan(&id)
	case err == nil:
		// Another group may hold the new name. The provider's group then
		// keeps the name it has here, which is better than failing the sync.
		var taken int

		if err = tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM ugroups WHERE name_key = $1 AND id <> $2`, key(name), id).Scan(&taken); err == nil {
			if taken == 0 {
				_, err = tx.ExecContext(ctx, `
					UPDATE ugroups SET name = $2, name_key = $3, source = 'idp', external_id = $4 WHERE id = $1`,
					id, name, key(name), g.ExternalID)
			} else {
				_, err = tx.ExecContext(ctx,
					`UPDATE ugroups SET source = 'idp', external_id = $2 WHERE id = $1`, id, g.ExternalID)
			}
		}
	}

	if err != nil {
		return 0, fmt.Errorf("record the group %s: %w", name, err)
	}

	return id, nil
}

// Value answers a value the module kept for itself, empty when it kept none.
func (s *Store) Value(ctx context.Context, k string) (string, error) {
	var value string

	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = $1`, k).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("read %s: %w", k, err)
	}

	return value, nil
}

// SetValue keeps a value for the module.
func (s *Store) SetValue(ctx context.Context, k, value string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO kv (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, k, value)
	if err != nil {
		return fmt.Errorf("keep %s: %w", k, err)
	}

	return nil
}
