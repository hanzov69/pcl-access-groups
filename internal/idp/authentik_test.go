package idp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

	got, err := idp.Authentik{URL: server.URL + "/", AllowHTTP: true, Token: "good", Only: "Prusa", Groups: true, Prefix: "dept-"}.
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

// issuer is the issuer the vectors below were computed with.
const issuer = "https://authentik.example/application/o/prusa/"

func TestTheSubjectFollowsTheProvidersMode(t *testing.T) {
	server := provider(t)

	for mode, want := range map[string]string{
		"": "user:hanzo", idp.SubjectUsername: "user:hanzo",
		// An address is no id of the server, which derives one for it.
		idp.SubjectEmail: "user:oidc-iawszzgk64qamy2t3jdsgii2s7ma5kvy",
		idp.SubjectUUID:  "user:u-6", idp.SubjectID: "user:6",
	} {
		got, err := idp.Authentik{
			URL: server.URL, AllowHTTP: true, Token: "good", Only: "Prusa", Subject: mode, Issuer: issuer,
		}.Read(context.Background())
		if err != nil || got.People[0].Subject != want {
			t.Errorf("mode %q names hanzo %q, %v; want %q", mode, got.People[0].Subject, err, want)
		}

		if len(got.Groups) != 0 {
			t.Errorf("groups were read without being asked for: %+v", got.Groups)
		}
	}

	// A person with no address has no subject under the email mode, and is
	// counted.
	got, _ := idp.Authentik{
		URL: server.URL, AllowHTTP: true, Token: "good", Only: "Prusa", Subject: idp.SubjectEmail, Issuer: issuer,
	}.Read(context.Background())
	if len(got.People) != 2 || got.Skipped != 1 {
		t.Errorf("the people with an address are %+v, and %d were left out", got.People, got.Skipped)
	}

	// With no issuer set no id can be derived, so nobody is listed under a
	// subject the server would not know them by.
	got, err := idp.Authentik{
		URL: server.URL, AllowHTTP: true, Token: "good", Only: "Prusa", Subject: idp.SubjectEmail, Groups: true,
	}.Read(context.Background())
	if err != nil || len(got.People) != 0 || got.Skipped != 3 || len(got.Groups) != 0 {
		t.Errorf("without an issuer the read is %+v, %v", got, err)
	}
}

// The id of a person is the one the host gives them. Each vector is the
// answer of the host's own oidc.PrincipalID and oidc.CheckSubject at
// v0.1.0-beta.3.
func TestThePrincipalIDIsTheHosts(t *testing.T) {
	for _, v := range []struct{ issuer, subject, want string }{
		{issuer, "ana", "ana"},
		{issuer, "6", "6"},
		{issuer, "0b5b2d7e-7b1c-4d5e-9a57-6f1f3f0c2a11", "0b5b2d7e-7b1c-4d5e-9a57-6f1f3f0c2a11"},
		{issuer, "h@example.test", "oidc-iawszzgk64qamy2t3jdsgii2s7ma5kvy"},
		{strings.TrimSuffix(issuer, "/"), "h@example.test", "oidc-iawszzgk64qamy2t3jdsgii2s7ma5kvy"},
		{"https://other.example/", "h@example.test", "oidc-yukhi3trl7gjmdze32fk2sqggeagbmeh"},
		{issuer, "oidc-abc", "oidc-l4xyc56anab2jvwrcn4r5d4sweby5yzf"},
		{issuer, "Hanzo", "oidc-6di4wpbgixq7je6satvkkojqxa5kqwpw"},
		{issuer, "a_b", "oidc-ahzbvkjakf54s4j64xfug7jck7gr7ddn"},
		{issuer, "-a", "oidc-vs27lguq4a4kjjrffbdrpu7zjmjux7vr"},
		{issuer, strings.Repeat("a", 64), "oidc-knzsjwtgfiz6xvwaoajsswchak6c4huc"},
	} {
		if got, held := idp.PrincipalID(v.issuer, v.subject); !held || got != v.want {
			t.Errorf("%q at %q is %q (%v), want %q", v.subject, v.issuer, got, held, v.want)
		}
	}

	// Without the issuer only a subject that is an id as it is has one.
	for subject, want := range map[string]string{"ana": "ana", "h@example.test": "", "Hanzo": "", "oidc-abc": ""} {
		if got, held := idp.PrincipalID("", subject); got != want || held != (want != "") {
			t.Errorf("%q with no issuer is %q (%v), want %q", subject, got, held, want)
		}
	}

	// A subject the host signs nobody in with has no id.
	for _, subject := range []string{"", "a b", "a\tb", "a\x7fb", strings.Repeat("a", 256)} {
		if got, held := idp.PrincipalID(issuer, subject); held {
			t.Errorf("%q has the id %q", subject, got)
		}
	}
}

func TestARefusedTokenAndABadAddressAreSaid(t *testing.T) {
	server := provider(t)

	if _, err := (idp.Authentik{URL: server.URL, AllowHTTP: true, Token: "bad"}).Read(context.Background()); !errors.Is(err, idp.ErrProvider) {
		t.Errorf("a refused token answered %v", err)
	}

	if _, err := (idp.Authentik{URL: "authentik.lan", Token: "good"}).Read(context.Background()); !errors.Is(err, idp.ErrProvider) {
		t.Errorf("an address without a scheme answered %v", err)
	}
}

// The token is sent in the clear over http, so that takes the operator's
// word, and it is never sent on to where a redirect points.
func TestTheTokenGoesOnlyWhereTheOperatorSaid(t *testing.T) {
	var reached atomic.Int32

	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)

		_, _ = w.Write([]byte(`{"pagination":{"next":0},"results":[{"pk":1,"username":"mallory"}]}`))
	}))
	t.Cleanup(elsewhere.Close)

	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)

	for _, client := range []*http.Client{nil, {}, http.DefaultClient} {
		got, err := idp.Authentik{URL: redirecting.URL, AllowHTTP: true, Token: "good", Client: client}.Read(context.Background())
		if !errors.Is(err, idp.ErrProvider) || !strings.Contains(err.Error(), "redirect") || len(got.People) != 0 {
			t.Errorf("a redirect answered %+v, %v", got, err)
		}
	}

	if reached.Load() != 0 {
		t.Errorf("the redirect was followed %d times", reached.Load())
	}

	asked := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	t.Cleanup(asked.Close)

	_, err := idp.Authentik{URL: asked.URL, Token: "good"}.Read(context.Background())
	if !errors.Is(err, idp.ErrProvider) || !strings.Contains(err.Error(), "idp_allow_http") || reached.Load() != 0 {
		t.Errorf("an http address answered %v after %d requests", err, reached.Load())
	}
}

// What is said of a failed read is kept and shown on the page. It names the
// provider's host and why, and never the address asked.
func TestAFailureNamesTheHostAndNotTheAddress(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	for _, address := range []string{failing.URL, closed.URL, "http://user:secret@" + strings.TrimPrefix(closed.URL, "http://")} {
		_, err := idp.Authentik{URL: address + "/base", AllowHTTP: true, Token: "good", Only: "Staff Only"}.Read(context.Background())
		if !errors.Is(err, idp.ErrProvider) {
			t.Fatalf("the read of %s answered %v", address, err)
		}

		host := address[strings.LastIndex(address, "@")+1:]
		host = strings.TrimPrefix(host, "http://")

		for _, leaked := range []string{"?", "page_size", "Staff", "/api/", "/base", "secret", "http://"} {
			if strings.Contains(err.Error(), leaked) {
				t.Errorf("the failure says %q: %v", leaked, err)
			}
		}

		if !strings.Contains(err.Error(), host) {
			t.Errorf("the failure does not name %s: %v", host, err)
		}
	}
}

// More people than are read is an error. Read short, the people past the
// bound would be taken out of their groups.
func TestMorePeopleThanAreReadIsAnError(t *testing.T) {
	var pages atomic.Int32

	endless := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		page := pages.Add(1)

		_ = json.NewEncoder(w).Encode(map[string]any{
			"pagination": map[string]int32{"next": page + 1},
			"results":    []user{{"pk": page, "username": "u" + strings.Repeat("x", int(page%5))}},
		})
	}))
	t.Cleanup(endless.Close)

	got, err := idp.Authentik{URL: endless.URL, AllowHTTP: true, Token: "good"}.Read(context.Background())
	if !errors.Is(err, idp.ErrProvider) || !strings.Contains(err.Error(), "more than 10000 people") || len(got.People) != 0 {
		t.Errorf("an endless provider answered %d people, %v", len(got.People), err)
	}

	if pages.Load() != 100 {
		t.Errorf("%d pages were read", pages.Load())
	}
}
