package directory

import (
	"context"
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
	ObjectOrg     = "org"
	ObjectDevice  = "device"
	ObjectStorage = "resource_kind"
)

// ErrInvalidAccess reports a role or an object the directory does not know.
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

func validObject(objectType, objectID string) bool {
	known := objectType == ObjectOrg || objectType == ObjectDevice || objectType == ObjectStorage

	return known && objectID != "" && !strings.ContainsAny(objectID, " \t\n/#:")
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
func (s *Store) SetGroupAccess(ctx context.Context, groupID int64, a Access) error {
	if !validObject(a.ObjectType, a.ObjectID) || (a.Role != "" && roleRank(a.Role) < 0) {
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
// Roles of a group that no longer exists are dropped first, so its members
// lose what it gave them.
func (s *Store) Plan(ctx context.Context) (add, remove []Grant, err error) {
	if _, err = s.db.ExecContext(ctx,
		`DELETE FROM group_roles WHERE group_id NOT IN (SELECT id FROM ugroups)`); err != nil {
		return nil, nil, fmt.Errorf("drop the access of deleted groups: %w", err)
	}

	type key struct{ subject, objectType, objectID string }

	wanted, err := s.grants(ctx, `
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

	applied, err := s.grants(ctx, `SELECT subject, object_type, object_id, role FROM applied_grants`)
	if err != nil {
		return nil, nil, err
	}

	have := map[key]string{}

	for _, g := range applied {
		k := key{g.Subject, g.ObjectType, g.ObjectID}
		have[k] = g.Role

		if want[k] != g.Role {
			remove = append(remove, g)
		}
	}

	for k, role := range want {
		if have[k] != role {
			add = append(add, Grant{Subject: k.subject, Access: Access{k.objectType, k.objectID, role}})
		}
	}

	order := func(a, b Grant) int {
		return strings.Compare(a.Subject+"\x00"+a.ObjectType+"\x00"+a.ObjectID, b.Subject+"\x00"+b.ObjectType+"\x00"+b.ObjectID)
	}

	slices.SortFunc(add, order)
	slices.SortFunc(remove, order)

	return add, remove, nil
}

func (s *Store) grants(ctx context.Context, query string) ([]Grant, error) {
	rows, err := s.db.QueryContext(ctx, query)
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

		out = append(out, g)
	}

	return out, rows.Err()
}

// Applied records that a grant of the plan was written on the host.
func (s *Store) Applied(ctx context.Context, g Grant) error {
	if !validObject(g.ObjectType, g.ObjectID) || roleRank(g.Role) < 0 || g.Subject == "" {
		return ErrInvalidAccess
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO applied_grants (subject, object_type, object_id, role, applied_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (subject, object_type, object_id) DO UPDATE SET role = excluded.role, applied_at = excluded.applied_at`,
		g.Subject, g.ObjectType, g.ObjectID, g.Role, s.at())
	if err != nil {
		return fmt.Errorf("record the grant of %s: %w", g.Subject, err)
	}

	return nil
}

// Withdrawn records that a grant of the plan was withdrawn on the host. Only
// the record of that role goes: when the role changed, the record of the new
// one, written first, stays.
func (s *Store) Withdrawn(ctx context.Context, g Grant) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM applied_grants WHERE subject = $1 AND object_type = $2 AND object_id = $3 AND role = $4`,
		g.Subject, g.ObjectType, g.ObjectID, g.Role)
	if err != nil {
		return fmt.Errorf("record the withdrawal from %s: %w", g.Subject, err)
	}

	return nil
}
