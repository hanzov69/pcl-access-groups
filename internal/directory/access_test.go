package directory_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/hanzov69/pcl-access-groups/internal/dbtest"
	"github.com/hanzov69/pcl-access-groups/internal/directory"
)

func access(objectType, objectID, role string) directory.Access {
	return directory.Access{ObjectType: objectType, ObjectID: objectID, Role: role}
}

// apply does what an administrator's browser does with a plan: writes the
// new grants first, then withdraws the old, reporting each.
func apply(t *testing.T, s *directory.Store) (added, removed []directory.Grant) {
	t.Helper()

	ctx := context.Background()

	add, remove, err := s.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}

	for _, g := range add {
		if err = s.Applied(ctx, g); err != nil {
			t.Fatal(err)
		}
	}

	for _, g := range remove {
		if err = s.Withdrawn(ctx, g); err != nil {
			t.Fatal(err)
		}
	}

	return add, remove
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
			access(directory.ObjectStorage, "storage", directory.RoleOperator),
		} {
			if err := s.SetGroupAccess(ctx, lab.ID, a); err != nil {
				t.Fatal(err)
			}
		}

		added, removed := apply(t, s)
		if len(added) != 2 || len(removed) != 0 || added[0].Subject != "user:ana" || added[0].ObjectID != "p1" ||
			added[1].ObjectType != directory.ObjectStorage {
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
		}); err != nil {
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

func TestAccessIsChecked(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab := group(t, s, "Lab")

		for what, a := range map[string]directory.Access{
			"an unknown role":   access(directory.ObjectDevice, "p1", "owner"),
			"an unknown object": access("group", "x", directory.RoleViewer),
			"no object id":      access(directory.ObjectDevice, "", directory.RoleViewer),
			"an id with a path": access(directory.ObjectDevice, "a/b", directory.RoleViewer),
		} {
			if err := s.SetGroupAccess(ctx, lab.ID, a); !errors.Is(err, directory.ErrInvalidAccess) {
				t.Errorf("%s answered %v", what, err)
			}
		}

		if err := s.SetGroupAccess(ctx, 999, access(directory.ObjectDevice, "p1", directory.RoleViewer)); !errors.Is(err, directory.ErrNoGroup) {
			t.Errorf("a missing group answered %v", err)
		}

		if err := s.Applied(ctx, directory.Grant{Access: access(directory.ObjectDevice, "p1", directory.RoleViewer)}); !errors.Is(err, directory.ErrInvalidAccess) {
			t.Errorf("a grant for nobody answered %v", err)
		}
	})
}
