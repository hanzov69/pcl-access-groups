package directory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The roles a group can be given, least first.
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleManager  = "manager"
)

// The kinds of object a role is given on, as the host's grants name them.
const (
	ObjectOrg    = "org"
	ObjectDevice = "device"
	ObjectKind   = "resource_kind"
)

// The objects a role is given on that are not a printer: the one
// organization of the server, and the two resource kinds the page offers.
const (
	OrgLocal       = "local"
	KindStorage    = "storage"
	KindExtensions = "sink"
)

// ErrInvalidAccess reports a role or an object the directory does not take.
var ErrInvalidAccess = errors.New("directory: not a role or an object a group can be given")

func roleRank(role string) int {
	return slices.Index([]string{RoleViewer, RoleOperator, RoleManager}, role)
}

// Access is a role on one object.
type Access struct {
	ObjectType, ObjectID, Role string
}

// Grant is a role one person holds, or is to hold, on one object.
type Grant struct {
	Subject string
	Access
}

// validObject reports whether the object is one a role is given on here: the
// organization local, the file storage or the extensions, or one printer by
// an id the host could hold. Nothing else can be staged.
func validObject(objectType, objectID string) bool {
	switch objectType {
	case ObjectOrg:
		return objectID == OrgLocal
	case ObjectKind:
		return objectID == KindStorage || objectID == KindExtensions
	case ObjectDevice:
		return ValidID(objectID)
	}

	return false
}

// ValidAccess reports whether a is a role the host has on an object a role
// is given on here. The organization has viewer and operator and no manager.
func ValidAccess(a Access) bool {
	if !validObject(a.ObjectType, a.ObjectID) || roleRank(a.Role) < 0 {
		return false
	}

	return a.ObjectType != ObjectOrg || a.Role != RoleManager
}

func validGrant(g Grant) bool { return ValidSubject(g.Subject) && ValidAccess(g.Access) }

// queryer is the database or one transaction on it.
type queryer interface {
	execer
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// GroupAccess answers what a group's members may do, by object.
func (s *Store) GroupAccess(ctx context.Context, groupID int64) ([]Access, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT object_type, object_id, role FROM group_roles WHERE group_id = $1
		ORDER BY object_type, object_id`, groupID)
	if err != nil {
		return nil, fmt.Errorf("read the access of group %d: %w", groupID, err)
	}

	defer func() { _ = rows.Close() }()

	var out []Access

	for rows.Next() {
		var a Access
		if err = rows.Scan(&a.ObjectType, &a.ObjectID, &a.Role); err != nil {
			return nil, fmt.Errorf("read the access of group %d: %w", groupID, err)
		}

		out = append(out, a)
	}

	return out, rows.Err()
}

// SetGroupAccess gives a group a role on one object, and takes it away for
// an empty role. It writes no grant: Plan then answers what has to change
// on the host for the group's members.
//
// Taking a role away is not held to the objects a role is given on, so a row
// on a printer the server no longer has can always be removed.
func (s *Store) SetGroupAccess(ctx context.Context, groupID int64, a Access) error {
	if a.Role != "" && !ValidAccess(a) {
		return ErrInvalidAccess
	}

	var held int

	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ugroups WHERE id = $1`, groupID).Scan(&held); err != nil {
		return fmt.Errorf("set the access of group %d: %w", groupID, err)
	}

	if held == 0 {
		return ErrNoGroup
	}

	var err error

	if a.Role == "" {
		_, err = s.db.ExecContext(ctx,
			`DELETE FROM group_roles WHERE group_id = $1 AND object_type = $2 AND object_id = $3`,
			groupID, a.ObjectType, a.ObjectID)
	} else {
		_, err = s.db.ExecContext(ctx, `
			INSERT INTO group_roles (group_id, object_type, object_id, role) VALUES ($1, $2, $3, $4)
			ON CONFLICT (group_id, object_type, object_id) DO UPDATE SET role = excluded.role`,
			groupID, a.ObjectType, a.ObjectID, a.Role)
	}

	if err != nil {
		return fmt.Errorf("set the access of group %d: %w", groupID, err)
	}

	return nil
}

// Plan answers what has to change on the host so that every person holds
// what their groups give them and nothing a group gave them before: the
// grants to write and the grants to withdraw. A person in several groups
// holds the highest role any of them gives on an object. A role that
// changed is one grant to write and the old one to withdraw.
//
// It only reads. A row that is not one this release takes is left out.
func (s *Store) Plan(ctx context.Context) (add, remove []Grant, err error) {
	return s.plan(ctx, s.db)
}

func (s *Store) plan(ctx context.Context, q queryer) (add, remove []Grant, err error) {
	type key struct{ subject, objectType, objectID string }

	wanted, err := grants(ctx, q, `
		SELECT m.subject, r.object_type, r.object_id, r.role
		FROM memberships m JOIN group_roles r ON r.group_id = m.group_id`)
	if err != nil {
		return nil, nil, err
	}

	want := map[key]string{}

	for _, g := range wanted {
		k := key{g.Subject, g.ObjectType, g.ObjectID}
		if roleRank(g.Role) > roleRank(want[k]) {
			want[k] = g.Role
		}
	}

	applied, err := grants(ctx, q, `SELECT subject, object_type, object_id, role FROM applied_grants`)
	if err != nil {
		return nil, nil, err
	}

	// A person may be recorded with two roles on one object: a change of
	// role that stopped between the two writes. The one their groups do not
	// give is withdrawn.
	have := map[Grant]bool{}

	for _, g := range applied {
		have[g] = true

		if want[key{g.Subject, g.ObjectType, g.ObjectID}] != g.Role {
			remove = append(remove, g)
		}
	}

	for k, role := range want {
		g := Grant{Subject: k.subject, Access: Access{k.objectType, k.objectID, role}}
		if !have[g] {
			add = append(add, g)
		}
	}

	slices.SortFunc(add, compareGrants)
	slices.SortFunc(remove, compareGrants)

	return add, remove, nil
}

func compareGrants(a, b Grant) int {
	return strings.Compare(
		a.Subject+"\x00"+a.ObjectType+"\x00"+a.ObjectID+"\x00"+a.Role,
		b.Subject+"\x00"+b.ObjectType+"\x00"+b.ObjectID+"\x00"+b.Role)
}

// grants reads grants, leaving out any this release does not take.
func grants(ctx context.Context, q queryer, query string) ([]Grant, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("read the access to apply: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var out []Grant

	for rows.Next() {
		var g Grant
		if err = rows.Scan(&g.Subject, &g.ObjectType, &g.ObjectID, &g.Role); err != nil {
			return nil, fmt.Errorf("read the access to apply: %w", err)
		}

		if validGrant(g) {
			out = append(out, g)
		}
	}

	return out, rows.Err()
}

// Change is one grant of the plan an administrator's browser carried out on
// the host: written, or withdrawn.
type Change struct {
	Grant

	Withdrawn bool
}

// Record keeps the changes an administrator's browser carried out, in one
// transaction. A change is kept only when the plan, as it is at that moment,
// holds it: a grant to write for one written, a grant to withdraw for one
// withdrawn. It answers the indexes of the changes the plan does not hold,
// which are not kept. So nobody can record a grant the directory did not ask
// for.
func (s *Store) Record(ctx context.Context, changes []Change) (refused []int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("record the grants: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	add, remove, err := s.plan(ctx, tx)
	if err != nil {
		return nil, err
	}

	planned := map[Change]bool{}
	for _, g := range add {
		planned[Change{Grant: g}] = true
	}

	for _, g := range remove {
		planned[Change{Grant: g, Withdrawn: true}] = true
	}

	for i, c := range changes {
		if !planned[c] {
			refused = append(refused, i)

			continue
		}

		// A change is taken once, also when it is sent twice.
		delete(planned, c)

		if c.Withdrawn {
			_, err = tx.ExecContext(ctx, `
				DELETE FROM applied_grants WHERE subject = $1 AND object_type = $2 AND object_id = $3 AND role = $4`,
				c.Subject, c.ObjectType, c.ObjectID, c.Role)
		} else {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO applied_grants (subject, object_type, object_id, role, applied_at) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (subject, object_type, object_id, role) DO UPDATE SET applied_at = excluded.applied_at`,
				c.Subject, c.ObjectType, c.ObjectID, c.Role, s.at())
		}

		if err != nil {
			return nil, fmt.Errorf("record the grant of %s: %w", c.Subject, err)
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("record the grants: %w", err)
	}

	return refused, nil
}

// Tidy drops what an earlier release let in and this one refuses: a role of
// a group on an object or of a kind the host does not have, a role of a group
// that is gone, a recorded grant that could never have been written, and a
// person under a subject the host could not hold. It answers how many rows
// went. It runs once, when the module starts.
func (s *Store) Tidy(ctx context.Context) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("tidy the directory: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	dropped := 0

	result, err := tx.ExecContext(ctx, `DELETE FROM group_roles WHERE group_id NOT IN (SELECT id FROM ugroups)`)
	if err != nil {
		return 0, fmt.Errorf("tidy the directory: %w", err)
	}

	if n, countErr := result.RowsAffected(); countErr == nil {
		dropped += int(n)
	}

	type row struct {
		group int64
		grant Grant
	}

	var roles, recorded []row

	rows, err := tx.QueryContext(ctx, `SELECT group_id, object_type, object_id, role FROM group_roles`)
	if err != nil {
		return 0, fmt.Errorf("tidy the directory: %w", err)
	}

	for rows.Next() {
		var r row
		if err = rows.Scan(&r.group, &r.grant.ObjectType, &r.grant.ObjectID, &r.grant.Role); err != nil {
			break
		}

		if !ValidAccess(r.grant.Access) {
			roles = append(roles, r)
		}
	}

	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return 0, fmt.Errorf("tidy the directory: %w", err)
	}

	applied, err := tx.QueryContext(ctx, `SELECT subject, object_type, object_id, role FROM applied_grants`)
	if err != nil {
		return 0, fmt.Errorf("tidy the directory: %w", err)
	}

	for applied.Next() {
		var r row
		if err = applied.Scan(&r.grant.Subject, &r.grant.ObjectType, &r.grant.ObjectID, &r.grant.Role); err != nil {
			break
		}

		if !validGrant(r.grant) {
			recorded = append(recorded, r)
		}
	}

	if err = errors.Join(err, applied.Err(), applied.Close()); err != nil {
		return 0, fmt.Errorf("tidy the directory: %w", err)
	}

	people, err := subjects(ctx, tx, `SELECT subject FROM people UNION SELECT subject FROM memberships`)
	if err != nil {
		return 0, err
	}

	for _, r := range roles {
		if _, err = tx.ExecContext(ctx,
			`DELETE FROM group_roles WHERE group_id = $1 AND object_type = $2 AND object_id = $3`,
			r.group, r.grant.ObjectType, r.grant.ObjectID); err != nil {
			return 0, fmt.Errorf("tidy the directory: %w", err)
		}
	}

	for _, r := range recorded {
		if _, err = tx.ExecContext(ctx, `
			DELETE FROM applied_grants WHERE subject = $1 AND object_type = $2 AND object_id = $3 AND role = $4`,
			r.grant.Subject, r.grant.ObjectType, r.grant.ObjectID, r.grant.Role); err != nil {
			return 0, fmt.Errorf("tidy the directory: %w", err)
		}
	}

	dropped += len(roles) + len(recorded)

	for _, subject := range people {
		if ValidSubject(subject) {
			continue
		}

		dropped++

		for _, query := range []string{
			`DELETE FROM memberships WHERE subject = $1`, `DELETE FROM people WHERE subject = $1`,
		} {
			if _, err = tx.ExecContext(ctx, query, subject); err != nil {
				return 0, fmt.Errorf("tidy the directory: %w", err)
			}
		}
	}

	if err = tx.Commit(); err != nil {
		return 0, fmt.Errorf("tidy the directory: %w", err)
	}

	return dropped, nil
}
