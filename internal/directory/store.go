// Package directory is the module's database: the people of the server, the
// groups, and who is in which.
//
// Every statement is written once for both engines. Times are RFC 3339 text
// in UTC on both, and placeholders are $n, which SQLite and Postgres both
// read.
package directory

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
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
	// ErrSyncRefused reports a read of the identity provider that would
	// remove more than half of what it gave before, and was not applied.
	ErrSyncRefused = errors.New("directory: the sync was not applied")
)

// refusedSync is ErrSyncRefused with what the provider listed, in words an
// administrator reads on the page.
type refusedSync string

func (r refusedSync) Error() string        { return string(r) }
func (r refusedSync) Is(target error) bool { return target == ErrSyncRefused }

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
// that says more is not replaced by one that says less. A subject the host
// could not hold is not recorded.
func (s *Store) SeePerson(ctx context.Context, p Person) error {
	return s.seePerson(ctx, s.db, p)
}

// SeePeople records several people as SeePerson does, in one transaction.
func (s *Store) SeePeople(ctx context.Context, people []Person) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record the people: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	for _, p := range people {
		if err = s.seePerson(ctx, tx, p); err != nil {
			return err
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("record the people: %w", err)
	}

	return nil
}

func (s *Store) seePerson(ctx context.Context, db execer, p Person) error {
	if !ValidSubject(p.Subject) {
		return nil
	}

	p.Name, p.Email = CleanText(p.Name, MaxName), CleanText(p.Email, MaxEmail)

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
	return s.members(ctx, `SELECT subject, name, email, source FROM people ORDER BY LOWER(name), subject`)
}

// PeoplePage answers one page of the people whose name, subject or address
// holds search, in any case, by name and then subject, each with their
// groups, and how many match in all. An empty search matches everybody.
func (s *Store) PeoplePage(ctx context.Context, search string, limit, offset int) ([]Member, int, error) {
	// The three wildcards of LIKE are escaped, so the search is read as text.
	pattern := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).
		Replace(strings.ToLower(strings.TrimSpace(search))) + "%"

	const matching = ` FROM people
		WHERE LOWER(name) LIKE $1 ESCAPE '\' OR LOWER(subject) LIKE $1 ESCAPE '\' OR LOWER(email) LIKE $1 ESCAPE '\'`

	var total int

	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+matching, pattern).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count the people: %w", err)
	}

	out, err := s.members(ctx,
		`SELECT subject, name, email, source`+matching+` ORDER BY LOWER(name), subject LIMIT $2 OFFSET $3`,
		pattern, limit, offset)
	if err != nil {
		return nil, 0, err
	}

	return out, total, nil
}

// membershipChunk is how many subjects one read of the memberships names.
const membershipChunk = 100

// members answers the people a query selects, each with their groups.
func (s *Store) members(ctx context.Context, query string, args ...any) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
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

	marked := map[string]int64{}

	for chunk := range slices.Chunk(out, membershipChunk) {
		if err = s.groupsOf(ctx, chunk, func(subject string, g Group, isDefault bool) {
			i := index[subject]
			out[i].Groups = append(out[i].Groups, g)

			if isDefault {
				marked[subject] = g.ID
			}
		}); err != nil {
			return nil, err
		}
	}

	for i := range out {
		out[i].Group = defaultOf(out[i].Groups, marked[out[i].Subject])
	}

	return out, nil
}

// groupsOf reads the groups of a few people, by name, and hands each to add.
func (s *Store) groupsOf(ctx context.Context, people []Member, add func(subject string, g Group, isDefault bool)) error {
	if len(people) == 0 {
		return nil
	}

	places := make([]string, len(people))
	args := make([]any, len(people))

	for i, m := range people {
		places[i], args[i] = "$"+strconv.Itoa(i+1), m.Subject
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT m.subject, m.is_default, g.id, g.name, g.source, g.external_id
		FROM memberships m JOIN ugroups g ON g.id = m.group_id
		WHERE m.subject IN (`+strings.Join(places, ", ")+`) ORDER BY LOWER(g.name)`, args...)
	if err != nil {
		return fmt.Errorf("read the memberships: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			subject, source string
			isDefault       int
			g               Group
		)

		if err = rows.Scan(&subject, &isDefault, &g.ID, &g.Name, &source, &g.ExternalID); err != nil {
			return fmt.Errorf("read the memberships: %w", err)
		}

		g.Source = Source(source)
		add(subject, g, isDefault != 0)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("read the memberships: %w", err)
	}

	return nil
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
// the directory does not hold. It reads that person's rows and no others.
func (s *Store) Person(ctx context.Context, subject string) (Member, error) {
	found, err := s.members(ctx, `SELECT subject, name, email, source FROM people WHERE subject = $1`, subject)
	if err != nil {
		return Member{}, err
	}

	if len(found) == 0 {
		return Member{}, ErrNoPerson
	}

	return found[0], nil
}

// Names answers the display name of each subject the directory holds, for
// the few subjects of one page.
func (s *Store) Names(ctx context.Context, subjects []string) (map[string]string, error) {
	out := make(map[string]string, len(subjects))

	for chunk := range slices.Chunk(subjects, membershipChunk) {
		places := make([]string, len(chunk))
		args := make([]any, len(chunk))

		for i, subject := range chunk {
			places[i], args[i] = "$"+strconv.Itoa(i+1), subject
		}

		rows, err := s.db.QueryContext(ctx,
			`SELECT subject, name FROM people WHERE subject IN (`+strings.Join(places, ", ")+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("read the names: %w", err)
		}

		for rows.Next() {
			var subject, name string
			if err = rows.Scan(&subject, &name); err != nil {
				break
			}

			out[subject] = name
		}

		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("read the names: %w", err)
		}
	}

	return out, nil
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

// DeleteGroup deletes a group an administrator made, with the roles it gave,
// and answers the people who were in it. One the identity provider holds would only come back, and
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

	// What the group gave goes with it, so the plan withdraws it from the
	// people who were in it.
	if _, err = tx.ExecContext(ctx, `DELETE FROM group_roles WHERE group_id = $1`, id); err != nil {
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
	// Skipped is how many people the provider listed under a subject the
	// server could not hold, who are not among People.
	Skipped int
}

// ProvidedGroup is one group of the identity provider.
type ProvidedGroup struct {
	ExternalID, Name string
	Members          []string
}

// The codes of a Warning.
const (
	// WarnNameTaken is a provider's group with the name of a group an
	// administrator made here.
	WarnNameTaken = "group_name_taken"
	// WarnNameTwice is a provider's group with the name another of its
	// groups already has here.
	WarnNameTwice = "group_name_twice"
	// WarnNameInvalid is a provider's group with a name the directory does
	// not keep: empty, too long, or with a control character.
	WarnNameInvalid = "group_name_invalid"
	// WarnPeopleSkipped is people the provider listed under a subject the
	// server could not hold.
	WarnPeopleSkipped = "people_skipped"
	// WarnMore is the warnings left out of a long list.
	WarnMore = "more"
)

// Warning is one thing the last sync left out, for an administrator to read.
type Warning struct {
	Code  string `json:"code"`
	Name  string `json:"name,omitempty"`
	Count int    `json:"count,omitempty"`
}

// The values a sync keeps for itself.
const (
	syncedKey   = "idp.synced_at"
	warningsKey = "idp.warnings"
	listedKey   = "idp.people"
)

// The bounds of one sync.
const (
	// guardFloor is how many people or groups the provider must have given
	// before a sync that loses most of them is refused.
	guardFloor = 4
	// maxWarnings is how many warnings one sync keeps.
	maxWarnings = 50
)

// Warnings answers what the last sync left out.
func (s *Store) Warnings(ctx context.Context) ([]Warning, error) {
	kept, err := s.Value(ctx, warningsKey)
	if err != nil || kept == "" {
		return nil, err
	}

	var out []Warning
	if err = json.Unmarshal([]byte(kept), &out); err != nil {
		return nil, fmt.Errorf("read the warnings of the sync: %w", err)
	}

	return out, nil
}

// heldGroup is a group of the provider as the directory holds it.
type heldGroup struct {
	id        int64
	name, key string
}

// taken is a group of the provider the sync takes, under the name it has
// here.
type taken struct {
	ProvidedGroup

	name string
}

// Sync brings the directory to what the identity provider holds, in one
// transaction: its people, its groups and who is in them. A group or a
// membership the provider no longer holds goes. Groups an administrator made,
// and who is in them, are left alone.
//
// A provider's group never takes the place of another group. One with the
// name of a group an administrator made is left out, and of two with one
// name the first by the provider's id has it. A group left out that the
// directory already holds keeps the name it has here. Each is kept as a
// warning.
//
// A sync that would remove more than half of the groups the provider gave,
// or that lists fewer than half of the people it listed last time, is
// refused with ErrSyncRefused unless force is set. A provider that answers
// nothing by mistake then takes nobody's access away.
func (s *Store) Sync(ctx context.Context, p Provided, force bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sync with the identity provider: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	skipped := p.Skipped
	listed := map[string]bool{}

	for _, person := range p.People {
		if !ValidSubject(person.Subject) {
			skipped++

			continue
		}

		listed[person.Subject] = true
	}

	held, manual, err := groupNames(ctx, tx)
	if err != nil {
		return err
	}

	takes, warnings := chooseGroups(p.Groups, held, manual)

	if !force {
		if err = s.guard(ctx, tx, len(listed), takes, held); err != nil {
			return err
		}
	}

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

	// The provider's groups let go of their names first, so two that swapped
	// names, or one that took the name another gave up, can be written in
	// any order. No real name begins with a space.
	if _, err = tx.ExecContext(ctx,
		`UPDATE ugroups SET name_key = ' idp:' || CAST(id AS TEXT) WHERE source = 'idp'`); err != nil {
		return fmt.Errorf("record the provider's groups: %w", err)
	}

	for _, g := range takes {
		was, known := held[g.ExternalID]
		if known {
			delete(held, g.ExternalID)

			_, err = tx.ExecContext(ctx,
				`UPDATE ugroups SET name = $2, name_key = $3 WHERE id = $1`, was.id, g.name, key(g.name))
		} else {
			err = tx.QueryRowContext(ctx, `
				INSERT INTO ugroups (name, name_key, source, external_id, created_at)
				VALUES ($1, $2, 'idp', $3, $4) RETURNING id`, g.name, key(g.name), g.ExternalID, s.at()).Scan(&was.id)
		}

		if err != nil {
			return fmt.Errorf("record the group %s: %w", g.name, err)
		}

		for _, subject := range g.Members {
			// Only a person the provider itself listed is put in its group.
			if !listed[subject] {
				continue
			}

			if _, err = tx.ExecContext(ctx, `
				INSERT INTO memberships (subject, group_id, source, is_default) VALUES ($1, $2, 'idp', 0)
				ON CONFLICT (subject, group_id) DO UPDATE SET source = 'idp'`, subject, was.id); err != nil {
				return fmt.Errorf("record who is in %s: %w", g.name, err)
			}
		}
	}

	// What is left is what the provider no longer holds. The roles it gave go
	// with it, so the plan withdraws them.
	for _, gone := range held {
		for _, query := range []string{
			`DELETE FROM memberships WHERE group_id = $1`,
			`DELETE FROM group_roles WHERE group_id = $1`,
			`DELETE FROM ugroups WHERE id = $1`,
		} {
			if _, err = tx.ExecContext(ctx, query, gone.id); err != nil {
				return fmt.Errorf("drop a group the provider no longer holds: %w", err)
			}
		}
	}

	// What was a default in a provider's group the person has left is now a
	// hand-made membership of a provider's group, which is nothing.
	if _, err = tx.ExecContext(ctx, `
		DELETE FROM memberships WHERE source = 'manual'
			AND group_id IN (SELECT id FROM ugroups WHERE source = 'idp')`); err != nil {
		return fmt.Errorf("clear the provider's memberships: %w", err)
	}

	if skipped > 0 {
		warnings = append(warnings, Warning{Code: WarnPeopleSkipped, Count: skipped})
	}

	if len(warnings) > maxWarnings {
		warnings = append(warnings[:maxWarnings], Warning{Code: WarnMore, Count: len(warnings) - maxWarnings})
	}

	said, err := json.Marshal(warnings)
	if err != nil {
		return fmt.Errorf("record the sync: %w", err)
	}

	for k, value := range map[string]string{
		syncedKey: s.at(), warningsKey: string(said), listedKey: strconv.Itoa(len(listed)),
	} {
		if err = setValue(ctx, tx, k, value); err != nil {
			return err
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("sync with the identity provider: %w", err)
	}

	return nil
}

// groupNames answers the provider's groups the directory holds, by their id
// at the provider, and the names of the groups an administrator made.
func groupNames(ctx context.Context, tx *sql.Tx) (map[string]heldGroup, map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name, name_key, source, external_id FROM ugroups`)
	if err != nil {
		return nil, nil, fmt.Errorf("read the groups: %w", err)
	}

	defer func() { _ = rows.Close() }()

	held, manual := map[string]heldGroup{}, map[string]bool{}

	for rows.Next() {
		var (
			g                  heldGroup
			source, externalID string
		)

		if err = rows.Scan(&g.id, &g.name, &g.key, &source, &externalID); err != nil {
			return nil, nil, fmt.Errorf("read the groups: %w", err)
		}

		if Source(source) == SourceIDP {
			held[externalID] = g
		} else {
			manual[g.key] = true
		}
	}

	if err = rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read the groups: %w", err)
	}

	return held, manual, nil
}

// chooseGroups decides which of the provider's groups the sync takes and
// under what name, in the order of their ids at the provider, and what it
// leaves out.
func chooseGroups(provided []ProvidedGroup, held map[string]heldGroup, manual map[string]bool) ([]taken, []Warning) {
	sorted := slices.Clone(provided)
	slices.SortStableFunc(sorted, func(a, b ProvidedGroup) int { return cmp.Compare(a.ExternalID, b.ExternalID) })

	var (
		takes    []taken
		warnings []Warning
		named    = map[string]bool{}
		seen     = map[string]bool{}
	)

	for _, g := range sorted {
		if g.ExternalID == "" || seen[g.ExternalID] {
			continue
		}

		seen[g.ExternalID] = true
		name := strings.TrimSpace(g.Name)

		refusal := ""

		switch {
		case name == "" || !ValidText(name, MaxGroupName):
			refusal = WarnNameInvalid
		case manual[key(name)]:
			refusal = WarnNameTaken
		case named[key(name)]:
			refusal = WarnNameTwice
		}

		if refusal != "" {
			warnings = append(warnings, Warning{Code: refusal, Name: CleanText(name, MaxGroupName)})

			// A group already here keeps the name it has, while nothing
			// else took it.
			was, known := held[g.ExternalID]
			if !known || named[was.key] {
				continue
			}

			name = was.name
		}

		named[key(name)] = true
		takes = append(takes, taken{ProvidedGroup: g, name: name})
	}

	return takes, warnings
}

// guard refuses a sync that loses most of what the provider gave before.
// The people are counted against how many the last sync listed, since a
// person the provider drops stays in the directory.
func (s *Store) guard(ctx context.Context, tx *sql.Tx, people int, takes []taken, held map[string]heldGroup) error {
	kept := 0

	for _, g := range takes {
		if _, known := held[g.ExternalID]; known {
			kept++
		}
	}

	if had := len(held); had >= guardFloor && (had-kept)*2 > had {
		return refusedSync(fmt.Sprintf("the provider listed %d of %d groups; not applied", kept, had))
	}

	var before string

	err := tx.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = $1`, listedKey).Scan(&before)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read %s: %w", listedKey, err)
	}

	if had, _ := strconv.Atoi(before); had >= guardFloor && (had-people)*2 > had {
		return refusedSync(fmt.Sprintf("the provider listed %d of %d people; not applied", people, had))
	}

	return nil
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
	return setValue(ctx, s.db, k, value)
}

func setValue(ctx context.Context, db execer, k, value string) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO kv (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, k, value)
	if err != nil {
		return fmt.Errorf("keep %s: %w", k, err)
	}

	return nil
}
