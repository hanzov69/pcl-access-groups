package directory_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/hanzov69/pcl-access-groups/internal/dbtest"
	"github.com/hanzov69/pcl-access-groups/internal/directory"
)

func newStore(db *sql.DB) *directory.Store {
	return directory.New(db, func() time.Time { return time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC) })
}

func see(t *testing.T, s *directory.Store, subject, name string, source directory.Source) {
	t.Helper()

	if err := s.SeePerson(context.Background(), directory.Person{Subject: subject, Name: name, Source: source}); err != nil {
		t.Fatal(err)
	}
}

func group(t *testing.T, s *directory.Store, name string) directory.Group {
	t.Helper()

	g, err := s.AddGroup(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}

	return g
}

func byGroup(t *testing.T, s *directory.Store) map[string]string {
	t.Helper()

	people, err := s.People(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	out := map[string]string{}

	for _, p := range people {
		out[p.Subject] = ""
		if p.Group != nil {
			out[p.Subject] = p.Group.Name
		}
	}

	return out
}

func TestPeopleKeepWhatIsKnownOfThem(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)

		see(t, s, "user:bo", "Bo", directory.SourceIDP)
		see(t, s, "user:ana", "", directory.SourceSeen)
		see(t, s, "user:ana", "Ana", directory.SourceManual)
		// Opening the page says less than the provider did, and gives no name.
		see(t, s, "user:bo", "", directory.SourceSeen)
		see(t, s, "", "nobody", directory.SourceSeen)

		people, err := s.People(ctx)
		if err != nil || len(people) != 2 {
			t.Fatalf("the people are %+v, %v", people, err)
		}

		if people[0].Name != "Ana" || people[0].Source != directory.SourceManual ||
			people[1].Name != "Bo" || people[1].Source != directory.SourceIDP {
			t.Errorf("the people read %+v", people)
		}

		if err = s.RemovePerson(ctx, "user:bo"); !errors.Is(err, directory.ErrProvided) {
			t.Errorf("removing a provider's person answered %v", err)
		}

		if err = s.RemovePerson(ctx, "user:ana"); err != nil {
			t.Fatal(err)
		}

		if err = s.RemovePerson(ctx, "user:ana"); !errors.Is(err, directory.ErrNoPerson) {
			t.Errorf("removing nobody answered %v", err)
		}
	})
}

func TestGroupsAreNamedOnce(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab, shop := group(t, s, " Lab "), group(t, s, "Shop")

		if _, err := s.AddGroup(ctx, "lab"); !errors.Is(err, directory.ErrNameTaken) {
			t.Errorf("a second Lab answered %v", err)
		}

		if err := s.RenameGroup(ctx, shop.ID, "LAB"); !errors.Is(err, directory.ErrNameTaken) {
			t.Errorf("renaming onto Lab answered %v", err)
		}

		if err := s.RenameGroup(ctx, shop.ID, "Workshop"); err != nil {
			t.Fatal(err)
		}

		if err := s.RenameGroup(ctx, 999, "x"); !errors.Is(err, directory.ErrNoGroup) {
			t.Errorf("renaming no group answered %v", err)
		}

		see(t, s, "user:ana", "Ana", directory.SourceManual)

		if err := s.SetGroup(ctx, "user:ana", &lab.ID); err != nil {
			t.Fatal(err)
		}

		groups, err := s.Groups(ctx)
		if err != nil || len(groups) != 2 || groups[0].Name != "Lab" || groups[0].Members != 1 ||
			groups[1].Name != "Workshop" || groups[1].Members != 0 {
			t.Fatalf("the groups are %+v, %v", groups, err)
		}

		members, err := s.DeleteGroup(ctx, lab.ID)
		if err != nil || len(members) != 1 || members[0] != "user:ana" {
			t.Fatalf("deleting Lab answered %v, %v", members, err)
		}

		if got := byGroup(t, s); got["user:ana"] != "" {
			t.Errorf("ana is still in %q", got["user:ana"])
		}
	})
}

func TestAPersonHasOneGroupSetByHand(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab, shop := group(t, s, "Lab"), group(t, s, "Shop")
		see(t, s, "user:ana", "Ana", directory.SourceManual)

		for _, g := range []directory.Group{lab, shop} {
			if err := s.SetGroup(ctx, "user:ana", &g.ID); err != nil {
				t.Fatal(err)
			}
		}

		ana, err := s.Person(ctx, "user:ana")
		if err != nil || len(ana.Groups) != 1 || ana.Group == nil || ana.Group.Name != "Shop" {
			t.Fatalf("ana reads %+v, %v", ana, err)
		}

		if err = s.SetGroup(ctx, "user:ana", nil); err != nil {
			t.Fatal(err)
		}

		if got := byGroup(t, s); got["user:ana"] != "" {
			t.Errorf("ana is still in %q", got["user:ana"])
		}

		missing := int64(999)

		if err = s.SetGroup(ctx, "user:ana", &missing); !errors.Is(err, directory.ErrNoGroup) {
			t.Errorf("a missing group answered %v", err)
		}

		if err = s.SetGroup(ctx, "user:nobody", &lab.ID); !errors.Is(err, directory.ErrNoPerson) {
			t.Errorf("a missing person answered %v", err)
		}
	})
}

func TestTheDirectoryFollowsTheProvider(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)

		// An administrator made Lab and put cy in it before the provider had one.
		lab := group(t, s, "Lab")
		see(t, s, "user:cy", "Cy", directory.SourceManual)

		if err := s.SetGroup(ctx, "user:cy", &lab.ID); err != nil {
			t.Fatal(err)
		}

		first := directory.Provided{
			People: []directory.Person{{Subject: "user:ana", Name: "Ana", Email: "ana@example.test"}, {Subject: "user:bo", Name: "Bo"}},
			Groups: []directory.ProvidedGroup{
				{ExternalID: "g-lab", Name: "lab", Members: []string{"user:ana", "user:bo"}},
				{ExternalID: "g-shop", Name: "Shop", Members: []string{"user:ana"}},
			},
		}

		if err := s.Sync(ctx, first); err != nil {
			t.Fatal(err)
		}

		// The provider's Lab took the hand-made one over, and cy, whom the
		// provider does not list there, left it.
		got := byGroup(t, s)
		if got["user:bo"] != "lab" || got["user:cy"] != "" || got["user:ana"] != "" {
			t.Fatalf("after the first sync the groups are %+v", got)
		}

		groups, _ := s.Groups(ctx)
		if len(groups) != 2 || groups[0].Source != directory.SourceIDP || groups[0].Members != 2 {
			t.Fatalf("the groups are %+v", groups)
		}

		// ana is in two, and picks one. cy cannot be put in a provider's group from here.
		shop := groups[1]

		if err := s.SetGroup(ctx, "user:ana", &shop.ID); err != nil {
			t.Fatal(err)
		}

		if err := s.SetGroup(ctx, "user:cy", &shop.ID); !errors.Is(err, directory.ErrProvided) {
			t.Errorf("putting cy in a provider's group answered %v", err)
		}

		if err := s.RenameGroup(ctx, shop.ID, "Store"); !errors.Is(err, directory.ErrProvided) {
			t.Errorf("renaming a provider's group answered %v", err)
		}

		if _, err := s.DeleteGroup(ctx, shop.ID); !errors.Is(err, directory.ErrProvided) {
			t.Errorf("deleting a provider's group answered %v", err)
		}

		// The same sync again keeps ana's choice.
		if err := s.Sync(ctx, first); err != nil {
			t.Fatal(err)
		}

		if got = byGroup(t, s); got["user:ana"] != "Shop" {
			t.Fatalf("after the second sync ana is in %q", got["user:ana"])
		}

		// The provider renames Lab, drops Shop and takes bo out of Lab.
		second := directory.Provided{
			People: first.People,
			Groups: []directory.ProvidedGroup{{ExternalID: "g-lab", Name: "Laboratory", Members: []string{"user:ana"}}},
		}

		if err := s.Sync(ctx, second); err != nil {
			t.Fatal(err)
		}

		got = byGroup(t, s)
		if got["user:ana"] != "Laboratory" || got["user:bo"] != "" {
			t.Errorf("after the third sync the groups are %+v", got)
		}

		if groups, _ = s.Groups(ctx); len(groups) != 1 || groups[0].Name != "Laboratory" {
			t.Errorf("the groups are %+v", groups)
		}

		if synced, _ := s.Value(ctx, "idp.synced_at"); synced == "" {
			t.Error("the sync was not recorded")
		}
	})
}
