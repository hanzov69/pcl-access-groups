package directory_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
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

		see(t, s, "user:cy", "Cy", directory.SourceManual)

		first := directory.Provided{
			People: []directory.Person{{Subject: "user:ana", Name: "Ana", Email: "ana@example.test"}, {Subject: "user:bo", Name: "Bo"}},
			Groups: []directory.ProvidedGroup{
				// dan is in the group at the provider and is not one of its people.
				{ExternalID: "g-lab", Name: "Lab", Members: []string{"user:ana", "user:bo", "user:dan"}},
				{ExternalID: "g-shop", Name: "Shop", Members: []string{"user:ana"}},
			},
		}

		if err := s.Sync(ctx, first, false); err != nil {
			t.Fatal(err)
		}

		got := byGroup(t, s)
		if got["user:bo"] != "Lab" || got["user:cy"] != "" || got["user:ana"] != "" {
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
		if err := s.Sync(ctx, first, false); err != nil {
			t.Fatal(err)
		}

		if got = byGroup(t, s); got["user:ana"] != "Shop" {
			t.Fatalf("after the second sync ana is in %q", got["user:ana"])
		}

		if err := s.SetGroupAccess(ctx, shop.ID, directory.Access{
			ObjectType: directory.ObjectDevice, ObjectID: "p1", Role: directory.RoleViewer,
		}); err != nil {
			t.Fatal(err)
		}

		// The provider renames Lab, drops Shop and takes bo out of Lab.
		second := directory.Provided{
			People: first.People,
			Groups: []directory.ProvidedGroup{{ExternalID: "g-lab", Name: "Laboratory", Members: []string{"user:ana"}}},
		}

		if err := s.Sync(ctx, second, false); err != nil {
			t.Fatal(err)
		}

		got = byGroup(t, s)
		if got["user:ana"] != "Laboratory" || got["user:bo"] != "" {
			t.Errorf("after the third sync the groups are %+v", got)
		}

		if groups, _ = s.Groups(ctx); len(groups) != 1 || groups[0].Name != "Laboratory" {
			t.Errorf("the groups are %+v", groups)
		}

		// What Shop gave went with it.
		if held, _ := s.GroupAccess(ctx, shop.ID); len(held) != 0 {
			t.Errorf("the group that went still gives %+v", held)
		}

		if synced, _ := s.Value(ctx, "idp.synced_at"); synced == "" {
			t.Error("the sync was not recorded")
		}
	})
}

// A group of the provider never takes over a group somebody made here. With
// that, whoever names groups at the provider cannot move its people into a
// group an administrator gave access to, nor throw the people in it out.
func TestAProvidersGroupNeverTakesOverAnother(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)

		// An administrator made Lab, put cy in it and gave it a printer.
		lab := group(t, s, "Lab")
		see(t, s, "user:cy", "Cy", directory.SourceManual)

		if err := s.SetGroup(ctx, "user:cy", &lab.ID); err != nil {
			t.Fatal(err)
		}

		provided := directory.Provided{
			People: []directory.Person{{Subject: "user:ana", Name: "Ana"}, {Subject: "user:Not An Id", Name: "Odd"}},
			Groups: []directory.ProvidedGroup{
				{ExternalID: "g3", Name: " shop", Members: []string{"user:ana"}},
				{ExternalID: "g1", Name: "LAB ", Members: []string{"user:ana"}},
				{ExternalID: "g2", Name: "Shop", Members: []string{"user:ana"}},
				{ExternalID: "g4", Name: "A\x00B", Members: []string{"user:ana"}},
			},
			Skipped: 2,
		}

		if err := s.Sync(ctx, provided, false); err != nil {
			t.Fatal(err)
		}

		groups, err := s.Groups(ctx)
		if err != nil || len(groups) != 2 ||
			groups[0].ID != lab.ID || groups[0].Source != directory.SourceManual || groups[0].Members != 1 ||
			groups[1].Name != "Shop" || groups[1].ExternalID != "g2" || groups[1].Members != 1 {
			t.Fatalf("the groups are %+v, %v", groups, err)
		}

		if got := byGroup(t, s); got["user:cy"] != "Lab" || got["user:ana"] != "Shop" {
			t.Errorf("the people are in %+v", got)
		}

		if _, held := byGroup(t, s)["user:Not An Id"]; held {
			t.Error("a person under a subject the server could not hold was kept")
		}

		warnings, err := s.Warnings(ctx)
		want := []directory.Warning{
			{Code: directory.WarnNameTaken, Name: "LAB"},
			{Code: directory.WarnNameTwice, Name: "shop"},
			{Code: directory.WarnNameInvalid, Name: "AB"},
			{Code: directory.WarnPeopleSkipped, Count: 3},
		}

		if err != nil || !slices.Equal(warnings, want) {
			t.Errorf("the warnings are %+v, %v; want %+v", warnings, err, want)
		}

		// The provider renames Shop to the hand-made group's name. The
		// group here keeps the name it has, and Lab is left alone.
		provided.Groups = []directory.ProvidedGroup{{ExternalID: "g2", Name: "lab", Members: []string{"user:ana"}}}

		if err = s.Sync(ctx, provided, false); err != nil {
			t.Fatal(err)
		}

		if groups, _ = s.Groups(ctx); len(groups) != 2 || groups[0].Source != directory.SourceManual ||
			groups[1].Name != "Shop" || groups[1].Members != 1 {
			t.Errorf("after the rename the groups are %+v", groups)
		}

		// Two of the provider's groups swap names, which is no collision.
		swap := directory.Provided{People: provided.People, Groups: []directory.ProvidedGroup{
			{ExternalID: "g2", Name: "Store", Members: []string{"user:ana"}},
			{ExternalID: "g5", Name: "Shop"},
		}}

		if err = s.Sync(ctx, swap, false); err != nil {
			t.Fatal(err)
		}

		swap.Groups[0].Name, swap.Groups[1].Name = "Shop", "Store"

		if err = s.Sync(ctx, swap, false); err != nil {
			t.Fatal(err)
		}

		groups, _ = s.Groups(ctx)
		if len(groups) != 3 || groups[1].Name != "Shop" || groups[1].ExternalID != "g2" ||
			groups[2].Name != "Store" || groups[2].ExternalID != "g5" {
			t.Errorf("after the swap the groups are %+v", groups)
		}
	})
}

// A provider that answers almost nothing, by a mistake or by somebody's
// doing, must not take everybody's groups and access away at the next sync.
func TestASyncThatLosesMostIsRefused(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)

		people := make([]directory.Person, 0, 6)
		for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
			people = append(people, directory.Person{Subject: "user:" + id})
		}

		groups := make([]directory.ProvidedGroup, 0, 4)
		for _, id := range []string{"g1", "g2", "g3", "g4"} {
			groups = append(groups, directory.ProvidedGroup{ExternalID: id, Name: id, Members: []string{"user:a"}})
		}

		full := directory.Provided{People: people, Groups: groups}
		if err := s.Sync(ctx, full, false); err != nil {
			t.Fatal(err)
		}

		held := func() (int, int) {
			return count(t, db, `SELECT COUNT(*) FROM ugroups`), count(t, db, `SELECT COUNT(*) FROM memberships`)
		}

		for what, provided := range map[string]directory.Provided{
			"the provider listed 0 of 4 groups; not applied": {People: people},
			"the provider listed 1 of 4 groups; not applied": {People: people, Groups: groups[:1]},
			"the provider listed 2 of 6 people; not applied": {People: people[:2], Groups: groups},
			"the provider listed 0 of 6 people; not applied": {Groups: groups},
		} {
			err := s.Sync(ctx, provided, false)
			if !errors.Is(err, directory.ErrSyncRefused) || err.Error() != what {
				t.Errorf("the sync answered %v, want %q", err, what)
			}

			if g, m := held(); g != 4 || m != 4 {
				t.Errorf("a refused sync left %d groups and %d memberships", g, m)
			}
		}

		// Half of each going is not most of it.
		if err := s.Sync(ctx, directory.Provided{People: people[:3], Groups: groups[:2]}, false); err != nil {
			t.Fatalf("a sync that keeps half answered %v", err)
		}

		if g, _ := held(); g != 2 {
			t.Errorf("after it there are %d groups", g)
		}

		// An administrator who means it applies it anyway.
		if err := s.Sync(ctx, full, false); err != nil {
			t.Fatal(err)
		}

		if err := s.Sync(ctx, directory.Provided{}, true); err != nil {
			t.Fatalf("a forced sync answered %v", err)
		}

		if g, m := held(); g != 0 || m != 0 {
			t.Errorf("a forced sync left %d groups and %d memberships", g, m)
		}
	})
}

// A subject the host could not hold is never stored, whoever sends it.
func TestOnlyASubjectTheServerCouldHoldIsKept(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)

		for _, subject := range []string{
			"", "ana", "user:", "user:Ana", "user:a b", "user:a/b", "user:ana@example.test", "user:-a",
			"sink:queue", "group:lab#member", "user:" + strings.Repeat("a", 64),
		} {
			see(t, s, subject, "Somebody", directory.SourceManual)
		}

		see(t, s, "user:"+strings.Repeat("a", 63), " A\tname\x00 ", directory.SourceManual)

		if err := s.SeePeople(ctx, []directory.Person{
			{Subject: "user:bo", Source: directory.SourceDirectory}, {Subject: "user:B O", Source: directory.SourceDirectory},
		}); err != nil {
			t.Fatal(err)
		}

		people, err := s.People(ctx)
		if err != nil || len(people) != 2 || people[0].Subject != "user:bo" || people[1].Name != "Aname" {
			t.Errorf("the people are %+v, %v", people, err)
		}
	})
}

func TestPeopleAreReadAPageAtATime(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		ctx, s := context.Background(), newStore(db)
		lab := group(t, s, "Lab")

		for _, p := range []directory.Person{
			{Subject: "user:ana", Name: "Ana Lopez", Email: "ana@example.test"},
			{Subject: "user:bo", Name: "Bo", Email: "bo@lab.test"},
			{Subject: "user:cy", Name: "100%_sure"},
			{Subject: "user:dee", Name: "Dee"},
		} {
			p.Source = directory.SourceManual
			if err := s.SeePerson(ctx, p); err != nil {
				t.Fatal(err)
			}
		}

		if err := s.SetGroup(ctx, "user:bo", &lab.ID); err != nil {
			t.Fatal(err)
		}

		subjects := func(search string, limit, offset int) (string, int) {
			found, total, err := s.PeoplePage(ctx, search, limit, offset)
			if err != nil {
				t.Fatal(err)
			}

			out := make([]string, 0, len(found))
			for _, m := range found {
				out = append(out, strings.TrimPrefix(m.Subject, "user:"))
			}

			return strings.Join(out, " "), total
		}

		for _, c := range []struct {
			search        string
			limit, offset int
			want          string
			total         int
		}{
			{"", 10, 0, "cy ana bo dee", 4},
			{"", 2, 1, "ana bo", 4},
			{"", 2, 4, "", 4},
			{" LOPEZ ", 10, 0, "ana", 1},
			{"lab.test", 10, 0, "bo", 1},
			{"user:d", 10, 0, "dee", 1},
			// The wildcards of LIKE are read as text.
			{"%", 10, 0, "cy", 1},
			{"_", 10, 0, "cy", 1},
			{"nobody", 10, 0, "", 0},
		} {
			if got, total := subjects(c.search, c.limit, c.offset); got != c.want || total != c.total {
				t.Errorf("searching %q answered %q of %d, want %q of %d", c.search, got, total, c.want, c.total)
			}
		}

		// One person is read with their groups, and nobody else's.
		bo, err := s.Person(ctx, "user:bo")
		if err != nil || len(bo.Groups) != 1 || bo.Group == nil || bo.Group.Name != "Lab" {
			t.Errorf("bo reads %+v, %v", bo, err)
		}

		if _, err = s.Person(ctx, "user:nobody"); !errors.Is(err, directory.ErrNoPerson) {
			t.Errorf("nobody reads %v", err)
		}

		names, err := s.Names(ctx, []string{"user:ana", "user:nobody", "user:bo"})
		if err != nil || len(names) != 2 || names["user:ana"] != "Ana Lopez" {
			t.Errorf("the names are %+v, %v", names, err)
		}
	})
}
