package idp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hanzov69/pcl-access-groups/internal/idp"
)

type user map[string]any

func group(pk, name string) map[string]string { return map[string]string{"pk": pk, "name": name} }

// provider is an authentik that holds three people over two pages.
func provider(t *testing.T) *httptest.Server {
	t.Helper()

	pages := map[string][]user{
		"1": {
			{"pk": 6, "username": "hanzo", "name": "Hanzo", "email": "h@example.test", "uuid": "u-6",
				"groups_obj": []any{group("g1", "Prusa"), group("g2", "dept-Lab")}},
			{"pk": 7, "username": "mccheese", "name": "Mayor McCheese", "email": "", "uuid": "u-7",
				"groups_obj": []any{group("g1", "Prusa"), group("g2", "dept-Lab"), group("g3", "dept-Shop")}},
		},
		"2": {
			{"pk": 8, "username": "grimace", "name": "Grimace", "email": "g@example.test", "uuid": "u-8",
				"groups_obj": []any{group("g1", "Prusa"), group("g4", "authentik Admins")}},
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()

		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusForbidden)

			return
		}

		if r.URL.Path != "/api/v3/core/users/" || q.Get("is_active") != "true" || q.Get("groups_by_name") != "Prusa" {
			t.Errorf("the provider was asked %s", r.URL)
		}

		next := 0
		if q.Get("page") == "1" {
			next = 2
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"pagination": map[string]int{"next": next}, "results": pages[q.Get("page")],
		})
	}))
	t.Cleanup(server.Close)

	return server
}

func TestAuthentikIsRead(t *testing.T) {
	server := provider(t)

	got, err := idp.Authentik{URL: server.URL + "/", Token: "good", Only: "Prusa", Groups: true, Prefix: "dept-"}.
		Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(got.People) != 3 || got.People[1].Subject != "user:mccheese" || got.People[1].Name != "Mayor McCheese" ||
		got.People[2].Email != "g@example.test" {
		t.Errorf("the people read %+v", got.People)
	}

	// Prusa says who may sign in and is no department. authentik Admins has
	// not the prefix.
	if len(got.Groups) != 2 || got.Groups[0].Name != "Lab" || got.Groups[0].ExternalID != "g2" ||
		len(got.Groups[0].Members) != 2 || got.Groups[1].Name != "Shop" || got.Groups[1].Members[0] != "user:mccheese" {
		t.Errorf("the groups read %+v", got.Groups)
	}
}

func TestTheSubjectFollowsTheProvidersMode(t *testing.T) {
	server := provider(t)

	for mode, want := range map[string]string{
		"": "user:hanzo", idp.SubjectUsername: "user:hanzo", idp.SubjectEmail: "user:h@example.test",
		idp.SubjectUUID: "user:u-6", idp.SubjectID: "user:6",
	} {
		got, err := idp.Authentik{URL: server.URL, Token: "good", Only: "Prusa", Subject: mode}.Read(context.Background())
		if err != nil || got.People[0].Subject != want {
			t.Errorf("mode %q names hanzo %q, %v; want %q", mode, got.People[0].Subject, err, want)
		}

		if len(got.Groups) != 0 {
			t.Errorf("groups were read without being asked for: %+v", got.Groups)
		}
	}

	// A person with no address has no subject under the email mode.
	got, _ := idp.Authentik{URL: server.URL, Token: "good", Only: "Prusa", Subject: idp.SubjectEmail}.Read(context.Background())
	if len(got.People) != 2 {
		t.Errorf("the people with an address are %+v", got.People)
	}
}

func TestARefusedTokenAndABadAddressAreSaid(t *testing.T) {
	server := provider(t)

	if _, err := (idp.Authentik{URL: server.URL, Token: "bad"}).Read(context.Background()); !errors.Is(err, idp.ErrProvider) {
		t.Errorf("a refused token answered %v", err)
	}

	if _, err := (idp.Authentik{URL: "authentik.lan", Token: "good"}).Read(context.Background()); !errors.Is(err, idp.ErrProvider) {
		t.Errorf("an address without a scheme answered %v", err)
	}
}
