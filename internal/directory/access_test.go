package directory_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hanzov69/pcl-access-groups/internal/dbtest"
	"github.com/hanzov69/pcl-access-groups/internal/directory"
)

func access(objectType, objectID, role string) directory.Access {
	return directory.Access{ObjectType: objectType, ObjectID: objectID, Role: role}
}

// record reports changes as an administrator's browser does, and fails the
// test when the plan does not hold one of them.
func record(t *testing.T, s *directory.Store, withdrawn bool, grants ...directory.Grant) {
	t.Helper()

	changes := make([]directory.Change, 0, len(grants))
	for _, g := range grants {
		changes = append(changes, directory.Change{Grant: g, Withdrawn: withdrawn})
	}

	if refused, err := s.Record(context.Background(), changes); err != nil || len(refused) != 0 {
		t.Fatalf("recording %+v refused %v, %v", grants, refused, err)
	}
}

// apply does what an administrator's browser does with a plan: withdraws
// the old grants first, then writes the new, reporting each.
func apply(t *testing.T, s *directory.Store) (added, removed []directory.Grant) {
	t.Helper()

	add, remove, err := s.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	record(t, s, true, remove...)
	record(t, s, false, add...)

	return add, remove
}

// count answers how many rows a query counts.
func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()

	var n int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}

func TestAGroupsAccessReachesItsMembers(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab, shop := group(t, s, "Lab"), group(t, s, "Shop")
		see(t, s, "user:ana", "Ana", directory.SourceManual)
		see(t, s, "user:bo", "Bo", directory.SourceManual)

		for subject, g := range map[string]directory.Group{"user:ana": lab, "user:bo": shop} {
			if err := s.SetGroup(ctx, subject, &g.ID); err != nil {
				t.Fatal(err)
			}
		}

		for _, a := range []directory.Access{
			access(directory.ObjectDevice, "p1", directory.RoleOperator),
			access(directory.ObjectKind, "storage", directory.RoleOperator),
		} {
			if err := s.SetGroupAccess(ctx, lab.ID, a); err != nil {
				t.Fatal(err)
			}
		}

		added, removed := apply(t, s)
		if len(added) != 2 || len(removed) != 0 || added[0].Subject != "user:ana" || added[0].ObjectID != "p1" ||
			added[1].ObjectType != directory.ObjectKind {
			t.Fatalf("the first plan is +%+v -%+v", added, removed)
		}

		// Applied, the plan is empty.
		if added, removed = apply(t, s); len(added)+len(removed) != 0 {
			t.Fatalf("the plan after applying is +%+v -%+v", added, removed)
		}

		// The role on the printer is raised: the new grant, and the old one withdrawn.
		if err := s.SetGroupAccess(ctx, lab.ID, access(directory.ObjectDevice, "p1", directory.RoleManager)); err != nil {
			t.Fatal(err)
		}

		added, removed = apply(t, s)
		if len(added) != 1 || added[0].Role != directory.RoleManager || len(removed) != 1 || removed[0].Role != directory.RoleOperator {
			t.Fatalf("the plan after a raise is +%+v -%+v", added, removed)
		}

		if added, removed = apply(t, s); len(added)+len(removed) != 0 {
			t.Fatalf("the plan after the raise was applied is +%+v -%+v", added, removed)
		}

		// ana moves to the Shop, which gives nothing: all she held through Lab goes.
		if err := s.SetGroup(ctx, "user:ana", &shop.ID); err != nil {
			t.Fatal(err)
		}

		if added, removed = apply(t, s); len(added) != 0 || len(removed) != 2 {
			t.Fatalf("the plan after ana left is +%+v -%+v", added, removed)
		}

		// The Shop is given the printer, then deleted: its two members gain it and lose it.
		if err := s.SetGroupAccess(ctx, shop.ID, access(directory.ObjectDevice, "p1", directory.RoleViewer)); err != nil {
			t.Fatal(err)
		}

		if added, _ = apply(t, s); len(added) != 2 {
			t.Fatalf("the plan for the Shop is +%+v", added)
		}

		if _, err := s.DeleteGroup(ctx, shop.ID); err != nil {
			t.Fatal(err)
		}

		if added, removed = apply(t, s); len(added) != 0 || len(removed) != 2 {
			t.Fatalf("the plan after the Shop was deleted is +%+v -%+v", added, removed)
		}

		got, err := s.GroupAccess(ctx, lab.ID)
		if err != nil || len(got) != 2 || got[0].Role != directory.RoleManager {
			t.Errorf("the access of Lab reads %+v, %v", got, err)
		}

		// Taking a role away.
		if err = s.SetGroupAccess(ctx, lab.ID, access(directory.ObjectDevice, "p1", "")); err != nil {
			t.Fatal(err)
		}

		if got, _ = s.GroupAccess(ctx, lab.ID); len(got) != 1 {
			t.Errorf("the access of Lab after taking one away reads %+v", got)
		}
	})
}

func TestTheHighestRoleOfSeveralGroupsWins(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)

		if err := s.Sync(ctx, directory.Provided{
			People: []directory.Person{{Subject: "user:ana", Name: "Ana"}},
			Groups: []directory.ProvidedGroup{
				{ExternalID: "g1", Name: "Lab", Members: []string{"user:ana"}},
				{ExternalID: "g2", Name: "Shop", Members: []string{"user:ana"}},
			},
		}, false); err != nil {
			t.Fatal(err)
		}

		groups, _ := s.Groups(ctx)

		for i, role := range []string{directory.RoleViewer, directory.RoleOperator} {
			if err := s.SetGroupAccess(ctx, groups[i].ID, access(directory.ObjectOrg, "local", role)); err != nil {
				t.Fatal(err)
			}
		}

		added, _, err := s.Plan(ctx)
		if err != nil || len(added) != 1 || added[0].Role != directory.RoleOperator {
			t.Fatalf("the plan is +%+v, %v", added, err)
		}
	})
}

// Only an object the server has, and a role the host has on it, is staged.
// Anything else would be a grant an administrator's browser later writes.
func TestAccessIsChecked(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab := group(t, s, "Lab")

		for what, a := range map[string]directory.Access{
			"an unknown role":           access(directory.ObjectDevice, "p1", "owner"),
			"the admin role":            access(directory.ObjectOrg, "local", "admin"),
			"manager on the server":     access(directory.ObjectOrg, "local", directory.RoleManager),
			"another organization":      access(directory.ObjectOrg, "other", directory.RoleViewer),
			"an unknown object":         access("group", "x", directory.RoleViewer),
			"a user as an object":       access("user", "ana", directory.RoleViewer),
			"an unknown resource kind":  access(directory.ObjectKind, "driver", directory.RoleViewer),
			"no object id":              access(directory.ObjectDevice, "", directory.RoleViewer),
			"an id with a path":         access(directory.ObjectDevice, "a/b", directory.RoleViewer),
			"an id in upper case":       access(directory.ObjectDevice, "P1", directory.RoleViewer),
			"an id that ends in a dash": access(directory.ObjectDevice, "p1-", directory.RoleViewer),
			"an id that is too long":    access(directory.ObjectDevice, strings.Repeat("a", 64), directory.RoleViewer),
		} {
			if err := s.SetGroupAccess(ctx, lab.ID, a); !errors.Is(err, directory.ErrInvalidAccess) {
				t.Errorf("%s answered %v", what, err)
			}
		}

		if n := count(t, db, `SELECT COUNT(*) FROM group_roles`); n != 0 {
			t.Errorf("%d refused roles were kept", n)
		}

		for what, a := range map[string]directory.Access{
			"viewer on the server":    access(directory.ObjectOrg, "local", directory.RoleViewer),
			"operator on the server":  access(directory.ObjectOrg, "local", directory.RoleOperator),
			"manager on the storage":  access(directory.ObjectKind, "storage", directory.RoleManager),
			"viewer on extensions":    access(directory.ObjectKind, "sink", directory.RoleViewer),
			"manager on a printer":    access(directory.ObjectDevice, "p-1", directory.RoleManager),
			"the longest printer id":  access(directory.ObjectDevice, strings.Repeat("a", 63), directory.RoleViewer),
			"taking away what is odd": access(directory.ObjectDevice, "Gone/Printer", ""),
		} {
			if err := s.SetGroupAccess(ctx, lab.ID, a); err != nil {
				t.Errorf("%s answered %v", what, err)
			}
		}

		if err := s.SetGroupAccess(ctx, 999, access(directory.ObjectDevice, "p1", directory.RoleViewer)); !errors.Is(err, directory.ErrNoGroup) {
			t.Errorf("a missing group answered %v", err)
		}
	})
}

// A change of role is the new grant written and the old one withdrawn. When
// the page stops between the two, the old grant is still on the host, and
// the next plan must still withdraw it.
func TestARoleChangeThatStoppedHalfwayStillWithdrawsTheOldRole(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab := group(t, s, "Lab")
		see(t, s, "user:ana", "Ana", directory.SourceManual)

		if err := s.SetGroup(ctx, "user:ana", &lab.ID); err != nil {
			t.Fatal(err)
		}

		if err := s.SetGroupAccess(ctx, lab.ID, access(directory.ObjectDevice, "p1", directory.RoleOperator)); err != nil {
			t.Fatal(err)
		}

		apply(t, s)

		if err := s.SetGroupAccess(ctx, lab.ID, access(directory.ObjectDevice, "p1", directory.RoleManager)); err != nil {
			t.Fatal(err)
		}

		add, remove, err := s.Plan(ctx)
		if err != nil || len(add) != 1 || add[0].Role != directory.RoleManager ||
			len(remove) != 1 || remove[0].Role != directory.RoleOperator {
			t.Fatalf("the plan for the change is +%+v -%+v, %v", add, remove, err)
		}

		// The new grant is written and recorded, and the page stops there.
		record(t, s, false, add...)

		add, remove, err = s.Plan(ctx)
		if err != nil || len(add) != 0 || len(remove) != 1 || remove[0].Role != directory.RoleOperator {
			t.Fatalf("after the change stopped halfway the plan is +%+v -%+v, %v", add, remove, err)
		}

		record(t, s, true, remove...)

		if add, remove, _ = s.Plan(ctx); len(add)+len(remove) != 0 {
			t.Errorf("after the withdrawal the plan is +%+v -%+v", add, remove)
		}
	})
}

// A grant is recorded only when the plan holds it. Otherwise anybody who can
// reach the route could have the next plan withdraw a grant an administrator
// gave by hand, or hide one the plan still wants.
func TestOnlyAGrantOfThePlanIsRecorded(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab := group(t, s, "Lab")
		see(t, s, "user:ana", "Ana", directory.SourceManual)

		if err := s.SetGroup(ctx, "user:ana", &lab.ID); err != nil {
			t.Fatal(err)
		}

		if err := s.SetGroupAccess(ctx, lab.ID, access(directory.ObjectDevice, "p1", directory.RoleOperator)); err != nil {
			t.Fatal(err)
		}

		planned := directory.Grant{Subject: "user:ana", Access: access(directory.ObjectDevice, "p1", directory.RoleOperator)}

		refused, err := s.Record(ctx, []directory.Change{
			{Grant: directory.Grant{Subject: "user:boss", Access: access(directory.ObjectDevice, "p1", directory.RoleManager)}},
			{Grant: directory.Grant{Subject: "user:ana", Access: access(directory.ObjectDevice, "p1", directory.RoleManager)}},
			{Grant: directory.Grant{Subject: "group:lab#member", Access: planned.Access}},
			{Grant: planned, Withdrawn: true},
			{Grant: planned},
			{Grant: planned},
		})
		if err != nil || !slices.Equal(refused, []int{0, 1, 2, 3, 5}) {
			t.Fatalf("the record refused %v, %v", refused, err)
		}

		if n := count(t, db, `SELECT COUNT(*) FROM applied_grants`); n != 1 {
			t.Errorf("%d grants are recorded, want the one of the plan", n)
		}

		if add, remove, _ := s.Plan(ctx); len(add)+len(remove) != 0 {
			t.Errorf("the plan after recording is +%+v -%+v", add, remove)
		}
	})
}

// Reading the plan changes nothing. What a group gave goes when the group
// goes.
func TestThePlanOnlyReads(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab := group(t, s, "Lab")

		if err := s.SetGroupAccess(ctx, lab.ID, access(directory.ObjectDevice, "p1", directory.RoleViewer)); err != nil {
			t.Fatal(err)
		}

		// A role of a group that is gone, as an earlier release could leave.
		if _, err := db.ExecContext(ctx,
			`INSERT INTO group_roles (group_id, object_type, object_id, role) VALUES (999, 'device', 'p1', 'viewer')`); err != nil {
			t.Fatal(err)
		}

		if _, _, err := s.Plan(ctx); err != nil {
			t.Fatal(err)
		}

		if n := count(t, db, `SELECT COUNT(*) FROM group_roles`); n != 2 {
			t.Errorf("reading the plan left %d roles, want the 2 there were", n)
		}

		if _, err := s.DeleteGroup(ctx, lab.ID); err != nil {
			t.Fatal(err)
		}

		if n := count(t, db, `SELECT COUNT(*) FROM group_roles WHERE group_id = $1`, lab.ID); n != 0 {
			t.Errorf("deleting the group left %d of its roles", n)
		}
	})
}

// What an earlier release let in is dropped when the module starts, and is
// planned for nobody before that.
func TestWhatIsNoLongerTakenIsDropped(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab := group(t, s, "Lab")
		see(t, s, "user:ana", "Ana", directory.SourceManual)

		if err := s.SetGroup(ctx, "user:ana", &lab.ID); err != nil {
			t.Fatal(err)
		}

		if err := s.SetGroupAccess(ctx, lab.ID, access(directory.ObjectDevice, "p1", directory.RoleViewer)); err != nil {
			t.Fatal(err)
		}

		for _, statement := range []string{
			`INSERT INTO group_roles (group_id, object_type, object_id, role) VALUES ($1, 'org', 'local', 'manager')`,
			`INSERT INTO group_roles (group_id, object_type, object_id, role) VALUES ($1, 'resource_kind', 'driver', 'manager')`,
			`INSERT INTO group_roles (group_id, object_type, object_id, role) VALUES ($1, 'device', 'Not An Id', 'viewer')`,
			`INSERT INTO group_roles (group_id, object_type, object_id, role) VALUES ($1 + 999, 'device', 'p1', 'viewer')`,
			`INSERT INTO applied_grants (subject, object_type, object_id, role, applied_at) VALUES ('group:all#member', 'device', 'p1', 'viewer', $1)`,
			`INSERT INTO applied_grants (subject, object_type, object_id, role, applied_at) VALUES ('user:boss', 'org', 'local', 'admin', $1)`,
			`INSERT INTO applied_grants (subject, object_type, object_id, role, applied_at) VALUES ('user:ana', 'device', 'p2', 'viewer', $1)`,
			`INSERT INTO people (subject, name, source, updated_at) VALUES ('user:Ana@Example.test', 'Ana', 'idp', $1)`,
			`INSERT INTO memberships (subject, group_id, source) VALUES ('user:Ana@Example.test', $1, 'idp')`,
		} {
			if _, err := db.ExecContext(ctx, statement, lab.ID); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}

		// Before the module tidies, none of it is planned.
		add, remove, err := s.Plan(ctx)
		if err != nil || len(add) != 1 || add[0].Subject != "user:ana" || add[0].ObjectID != "p1" ||
			len(remove) != 1 || remove[0].ObjectID != "p2" {
			t.Fatalf("the plan is +%+v -%+v, %v", add, remove, err)
		}

		dropped, err := s.Tidy(ctx)
		if err != nil || dropped != 7 {
			t.Fatalf("tidying dropped %d rows, %v; want 7", dropped, err)
		}

		for table, want := range map[string]int{"group_roles": 1, "applied_grants": 1, "people": 1, "memberships": 1} {
			if n := count(t, db, `SELECT COUNT(*) FROM `+table); n != want {
				t.Errorf("%s holds %d rows, want %d", table, n, want)
			}
		}

		if dropped, err = s.Tidy(ctx); err != nil || dropped != 0 {
			t.Errorf("tidying again dropped %d rows, %v", dropped, err)
		}
	})
}
