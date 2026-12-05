package routes_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"

	"github.com/hanzov69/pcl-access-groups/internal/dbtest"
	"github.com/hanzov69/pcl-access-groups/internal/directory"
	"github.com/hanzov69/pcl-access-groups/internal/routes"
)

// The callers of the tests. admin is an admin of the server. operator may
// operate every extension, which the host takes for a write, and is no
// administrator. queue is another extension.
const (
	admin    = "user:admin"
	operator = "user:operator"
	ana      = "user:ana"
	queue    = "sink:queue"
	// oddAdmin is an administrator under an id that is no DNS label. The
	// host says who calls, so the caller is taken as it is.
	oddAdmin = "user:Odd_Admin"
)

// accounts is the server's own accounts, and how often they were asked for.
type accounts struct {
	people []accessapi.Person
	asked  int
}

func (a *accounts) People(context.Context) ([]accessapi.Person, error) {
	a.asked++

	return a.people, nil
}

// gate is the host's answer to what a person may do. admin may configure the
// extensions and nobody else may. operator may operate them, which is all an
// earlier release asked. It fails for the person named down.
type gate struct {
	down  string
	asked []accessapi.CheckParams
}

func (g *gate) Check(_ context.Context, p accessapi.CheckParams) (accessapi.Decision, error) {
	g.asked = append(g.asked, p)

	if p.Subject == g.down {
		return accessapi.Decision{Allowed: true}, errors.New("the host is away")
	}

	on := p.ObjectType == "resource_kind" && p.ObjectID == "sink"

	switch p.Subject {
	case admin, oddAdmin:
		return accessapi.Decision{Allowed: on}, nil
	case operator:
		return accessapi.Decision{Allowed: on && (p.Action == "operate_resource" || p.Action == "view_resource")}, nil
	}

	return accessapi.Decision{}, nil
}

type fixture struct {
	h        *routes.Routes
	store    *directory.Store
	accounts *accounts
	gate     *gate
	told     []routes.Changed
}

func served(t *testing.T, db *sql.DB, provider routes.Provider) *fixture {
	t.Helper()

	f := &fixture{
		store:    directory.New(db, time.Now),
		accounts: &accounts{people: []accessapi.Person{{Subject: "user:local", Name: "Local Account"}}},
		gate:     &gate{},
	}
	kind := ""

	if provider != nil {
		kind = "authentik"
	}

	f.h = routes.New(f.store, f.accounts, provider, kind,
		func(_ context.Context, c routes.Changed) { f.told = append(f.told, c) }, f.gate,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.h.PrincipalFrom(func(r *http.Request) string { return r.Header.Get("Test-Principal") })

	return f
}

// as calls a route as one caller.
func (f *fixture) as(t *testing.T, who, method, target, body string, into any) *httptest.ResponseRecorder {
	t.Helper()

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.Header.Set("Test-Principal", who)
	f.h.ServeHTTP(recorder, request)

	if into != nil {
		if err := json.Unmarshal(recorder.Body.Bytes(), into); err != nil {
			t.Fatalf("%s %s as %q answered %d and not JSON: %v\n%s", method, target, who, recorder.Code, err, recorder.Body)
		}
	}

	return recorder
}

// call calls a route as the administrator.
func (f *fixture) call(t *testing.T, method, target, body string, into any) *httptest.ResponseRecorder {
	t.Helper()

	return f.as(t, admin, method, target, body, into)
}

func refused(t *testing.T, recorder *httptest.ResponseRecorder, status int, reason string) {
	t.Helper()

	var problem struct {
		Code string `json:"code"`
	}

	_ = json.Unmarshal(recorder.Body.Bytes(), &problem)

	if recorder.Code != status || problem.Code != routes.Namespace+"/"+reason {
		t.Errorf("answered %d with code %q, want %d and %s", recorder.Code, problem.Code, status, reason)
	}
}

type person struct {
	Subject string `json:"subject"`
	Name    string `json:"name"`
	Source  string `json:"source"`
	Group   *struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"group"`
}

type grant struct {
	Name       string `json:"name"`
	Subject    string `json:"subject"`
	ObjectType string `json:"object_type"`
	ObjectID   string `json:"object_id"`
	Role       string `json:"role"`
}

type plan struct {
	Add    []grant `json:"add"`
	Remove []grant `json:"remove"`
	Total  int     `json:"total"`
}

func TestPeopleAndGroupsByHand(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, nil)

		var added person

		if rec := f.call(t, http.MethodPost, "/people", `{"subject":" mccheese ","name":"Mayor McCheese"}`, &added); rec.Code != http.StatusCreated ||
			added.Subject != "user:mccheese" || added.Source != "manual" {
			t.Fatalf("adding a person answered %d, %+v", rec.Code, added)
		}

		var lab struct {
			ID int64 `json:"id"`
		}

		f.call(t, http.MethodPost, "/groups", `{"name":"Lab"}`, &lab)
		refused(t, f.call(t, http.MethodPost, "/groups", `{"name":"lab"}`, nil), http.StatusConflict, "GROUP_NAME_TAKEN")
		refused(t, f.call(t, http.MethodPost, "/groups", `{"name":"  "}`, nil), http.StatusBadRequest, "INVALID_REQUEST")

		var set person

		f.call(t, http.MethodPut, "/people/user:mccheese/group", `{"group_id":`+strconv.FormatInt(lab.ID, 10)+`}`, &set)

		if set.Group == nil || set.Group.Name != "Lab" {
			t.Fatalf("the person reads %+v", set)
		}

		if len(f.told) != 1 || f.told[0].Subject != "user:mccheese" || f.told[0].GroupName != "Lab" {
			t.Errorf("other modules were told %+v", f.told)
		}

		var listing struct {
			People []person `json:"people"`
			Total  int      `json:"total"`
		}

		f.call(t, http.MethodGet, "/people", "", &listing)

		// The administrator who called, then the server's own account, read
		// in beside the one added by hand.
		if len(listing.People) != 3 || listing.Total != 3 || listing.People[0].Source != "seen" ||
			listing.People[1].Subject != "user:local" || listing.People[1].Source != "directory" {
			t.Errorf("the people read %+v", listing.People)
		}

		f.call(t, http.MethodPatch, "/groups/"+strconv.FormatInt(lab.ID, 10), `{"name":"Laboratory"}`, nil)

		var groups struct {
			Groups []struct {
				Name    string `json:"name"`
				Members int    `json:"members"`
			} `json:"groups"`
		}

		f.call(t, http.MethodGet, "/groups", "", &groups)

		if len(groups.Groups) != 1 || groups.Groups[0].Name != "Laboratory" || groups.Groups[0].Members != 1 {
			t.Errorf("the groups read %+v", groups.Groups)
		}

		if rec := f.call(t, http.MethodDelete, "/groups/"+strconv.FormatInt(lab.ID, 10), "", nil); rec.Code != http.StatusNoContent {
			t.Errorf("deleting the group answered %d", rec.Code)
		}

		// The person it held is announced again, now with no group.
		if last := f.told[len(f.told)-1]; last.Subject != "user:mccheese" || last.GroupID != 0 {
			t.Errorf("after the group went, other modules were told %+v", f.told)
		}

		refused(t, f.call(t, http.MethodDelete, "/people/user:local", "", nil), http.StatusConflict, "HELD_ELSEWHERE")
		refused(t, f.call(t, http.MethodGet, "/people/user:nobody", "", nil), http.StatusNotFound, "PERSON_NOT_FOUND")
		refused(t, f.call(t, http.MethodPut, "/people/user:mccheese/group", `{"group_id":99}`, nil), http.StatusNotFound, "GROUP_NOT_FOUND")
		refused(t, f.call(t, http.MethodDelete, "/groups/abc", "", nil), http.StatusNotFound, "GROUP_NOT_FOUND")
		refused(t, f.call(t, http.MethodPost, "/sync", "", nil), http.StatusConflict, "PROVIDER_NOT_CONFIGURED")
		refused(t, f.call(t, http.MethodGet, "/nowhere", "", nil), http.StatusNotFound, "ROUTE_NOT_FOUND")

		if rec := f.call(t, http.MethodDelete, "/people/user:mccheese", "", nil); rec.Code != http.StatusNoContent {
			t.Errorf("forgetting the person answered %d", rec.Code)
		}
	})
}

type status struct {
	Principal string              `json:"principal"`
	SeesAll   bool                `json:"sees_all"`
	Provider  string              `json:"provider"`
	SyncedAt  string              `json:"synced_at"`
	SyncError string              `json:"sync_error"`
	Refused   bool                `json:"sync_refused"`
	Warnings  []directory.Warning `json:"sync_warnings"`
}

func TestTheProviderIsSyncedAndItsFailureIsSaid(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		down := false
		f := served(t, db, func(context.Context) (directory.Provided, error) {
			if down {
				return directory.Provided{}, errors.New("the provider is away")
			}

			return directory.Provided{
				People: []directory.Person{{Subject: "user:ana", Name: "Ana"}, {Subject: "user:bo", Name: "Bo"}},
				Groups: []directory.ProvidedGroup{{ExternalID: "g1", Name: "Lab", Members: []string{"user:ana"}}},
			}, nil
		})

		var synced struct {
			People int `json:"people"`
			Groups int `json:"groups"`
		}

		f.call(t, http.MethodPost, "/sync", "", &synced)

		if synced.People != 2 || synced.Groups != 1 {
			t.Fatalf("the sync answered %+v", synced)
		}

		// Both are new, so both are announced: ana with her group and bo with none.
		if len(f.told) != 2 || f.told[0].Subject != "user:ana" || f.told[0].GroupName != "Lab" || f.told[1].GroupID != 0 {
			t.Errorf("other modules were told %+v", f.told)
		}

		// The same again changes nothing and announces nothing.
		f.call(t, http.MethodPost, "/sync", `{"force":false}`, nil)

		if len(f.told) != 2 {
			t.Errorf("a sync that changed nothing told %+v", f.told[2:])
		}

		var read status

		f.call(t, http.MethodGet, "/status", "", &read)

		if read.Provider != "authentik" || read.SyncedAt == "" || read.SyncError != "" || read.Refused || len(read.Warnings) != 0 {
			t.Errorf("the status reads %+v", read)
		}

		down = true

		refused(t, f.call(t, http.MethodPost, "/sync", "", nil), http.StatusBadGateway, "PROVIDER_FAILED")
		f.call(t, http.MethodGet, "/status", "", &read)

		if !strings.Contains(read.SyncError, "the provider is away") || read.Refused {
			t.Errorf("the status after a failed sync reads %+v", read)
		}
	})
}

// What a sync left out, and a sync refused for losing most of what the
// provider gave, are told to an administrator, who may apply it anyway.
func TestASyncsWarningsAndRefusalAreTold(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		provided := directory.Provided{Skipped: 1}

		for _, id := range []string{"a", "b", "c", "d"} {
			provided.People = append(provided.People, directory.Person{Subject: "user:" + id})
			provided.Groups = append(provided.Groups, directory.ProvidedGroup{ExternalID: "g-" + id, Name: "Group " + id})
		}

		provided.Groups = append(provided.Groups, directory.ProvidedGroup{ExternalID: "g-lab", Name: "lab"})

		f := served(t, db, func(context.Context) (directory.Provided, error) { return provided, nil })

		f.call(t, http.MethodPost, "/groups", `{"name":"Lab"}`, nil)

		if rec := f.call(t, http.MethodPost, "/sync", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("the sync answered %d: %s", rec.Code, rec.Body)
		}

		var read status

		f.call(t, http.MethodGet, "/status", "", &read)

		want := []directory.Warning{
			{Code: directory.WarnNameTaken, Name: "lab"}, {Code: directory.WarnPeopleSkipped, Count: 1},
		}
		if !slices.Equal(read.Warnings, want) {
			t.Errorf("the status warns %+v, want %+v", read.Warnings, want)
		}

		// The provider now answers nobody and nothing.
		provided = directory.Provided{}

		refused(t, f.call(t, http.MethodPost, "/sync", "", nil), http.StatusConflict, "SYNC_REFUSED")
		f.call(t, http.MethodGet, "/status", "", &read)

		if !read.Refused || !strings.HasSuffix(read.SyncError, "the provider listed 0 of 4 groups; not applied") {
			t.Errorf("the status after a refused sync reads %+v", read)
		}

		var groups struct {
			Groups []struct{} `json:"groups"`
		}

		if f.call(t, http.MethodGet, "/groups", "", &groups); len(groups.Groups) != 5 {
			t.Errorf("a refused sync left %d groups", len(groups.Groups))
		}

		if rec := f.call(t, http.MethodPost, "/sync", `{"force":true}`, nil); rec.Code != http.StatusOK {
			t.Fatalf("a forced sync answered %d: %s", rec.Code, rec.Body)
		}

		f.call(t, http.MethodGet, "/status", "", &read)
		f.call(t, http.MethodGet, "/groups", "", &groups)

		if read.Refused || read.SyncError != "" || len(groups.Groups) != 1 {
			t.Errorf("after the forced sync the status reads %+v and there are %d groups", read, len(groups.Groups))
		}
	})
}

// staged makes Lab, puts ana in it and gives it operator on one printer.
func staged(t *testing.T, f *fixture) string {
	t.Helper()

	var lab struct {
		ID int64 `json:"id"`
	}

	f.call(t, http.MethodPost, "/groups", `{"name":"Lab"}`, &lab)
	f.call(t, http.MethodPost, "/people", `{"subject":"ana","name":"Ana"}`, nil)

	id := strconv.FormatInt(lab.ID, 10)

	if rec := f.call(t, http.MethodPut, "/people/user:ana/group", `{"group_id":`+id+`}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("putting ana in Lab answered %d: %s", rec.Code, rec.Body)
	}

	if rec := f.call(t, http.MethodPut, "/groups/"+id+"/access",
		`{"object_type":"device","object_id":"p1","role":"operator"}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("giving Lab a printer answered %d: %s", rec.Code, rec.Body)
	}

	return id
}

func TestAGroupsAccessIsPlannedAndRecorded(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, nil)
		id := staged(t, f)

		var held struct {
			Access []struct {
				ObjectType string `json:"object_type"`
				ObjectID   string `json:"object_id"`
				Role       string `json:"role"`
			} `json:"access"`
		}

		f.call(t, http.MethodGet, "/groups/"+id+"/access", "", &held)

		if len(held.Access) != 1 || held.Access[0].Role != "operator" {
			t.Fatalf("the group's access reads %+v", held.Access)
		}

		var planned plan

		f.call(t, http.MethodGet, "/access/plan", "", &planned)

		if len(planned.Add) != 1 || planned.Add[0] != (grant{"Ana", "user:ana", "device", "p1", "operator"}) ||
			len(planned.Remove) != 0 || planned.Total != 1 {
			t.Fatalf("the plan reads %+v", planned)
		}

		var recorded struct {
			Recorded int     `json:"recorded"`
			Refused  []grant `json:"refused"`
		}

		if rec := f.call(t, http.MethodPost, "/access/applied",
			`{"grants":[{"subject":"user:ana","object_type":"device","object_id":"p1","role":"operator"}]}`, &recorded); rec.Code != http.StatusOK ||
			recorded.Recorded != 1 || len(recorded.Refused) != 0 {
			t.Fatalf("recording the grant answered %d, %+v", rec.Code, recorded)
		}

		// The role is taken from the group: the grant is to be withdrawn.
		f.call(t, http.MethodPut, "/groups/"+id+"/access", `{"object_type":"device","object_id":"p1","role":""}`, &held)
		f.call(t, http.MethodGet, "/access/plan", "", &planned)

		if len(planned.Add) != 0 || len(planned.Remove) != 1 || planned.Remove[0].Role != "operator" {
			t.Fatalf("the plan after the role went reads %+v", planned)
		}

		f.call(t, http.MethodPost, "/access/applied",
			`{"grants":[{"subject":"user:ana","object_type":"device","object_id":"p1","role":"operator","withdrawn":true}]}`, &recorded)
		f.call(t, http.MethodGet, "/access/plan", "", &planned)

		if recorded.Recorded != 1 || len(planned.Add)+len(planned.Remove)+planned.Total != 0 {
			t.Errorf("the plan after the withdrawal reads %+v", planned)
		}

		refused(t, f.call(t, http.MethodPut, "/groups/999/access", `{"object_type":"device","object_id":"p1","role":"viewer"}`, nil), http.StatusNotFound, "GROUP_NOT_FOUND")
	})
}

// The page applies the plan as the administrator signed in. So whoever may
// change what is planned decides what an administrator hands out, and only
// an administrator may. The host lets an operator of the extensions, and
// every other extension, reach each of these routes.
func TestOnlyAnAdministratorChangesAnything(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, func(context.Context) (directory.Provided, error) {
			return directory.Provided{People: []directory.Person{{Subject: "user:synced"}}}, nil
		})
		id := staged(t, f)

		writes := []struct{ method, target, body string }{
			{http.MethodPost, "/people", `{"subject":"mallory"}`},
			{http.MethodDelete, "/people/user:ana", ""},
			{http.MethodPut, "/people/user:operator/group", `{"group_id":` + id + `}`},
			{http.MethodPost, "/groups", `{"name":"Mine"}`},
			{http.MethodPatch, "/groups/" + id, `{"name":"Mine"}`},
			{http.MethodDelete, "/groups/" + id, ""},
			{http.MethodPut, "/groups/" + id + "/access", `{"object_type":"org","object_id":"local","role":"operator"}`},
			{http.MethodPost, "/access/applied", `{"grants":[{"subject":"user:ana","object_type":"device","object_id":"p1","role":"operator"}]}`},
			{http.MethodPost, "/sync", `{"force":true}`},
			// A route nobody registered is held to the same rule.
			{http.MethodPost, "/access/plan", ""},
			{http.MethodPut, "/anything/else", "{}"},
		}

		f.gate.down = "user:down"

		for who, reason := range map[string]string{
			operator:              "ADMINISTRATOR_REQUIRED",
			ana:                   "ADMINISTRATOR_REQUIRED",
			"user:down":           "ADMINISTRATOR_REQUIRED",
			"":                    "ADMINISTRATOR_REQUIRED",
			"user:Not A Subject":  "ADMINISTRATOR_REQUIRED",
			queue:                 "NOT_FOR_EXTENSIONS",
			"service_account:ci":  "NOT_FOR_EXTENSIONS",
			"node:other":          "NOT_FOR_EXTENSIONS",
			"sink:" + admin:       "NOT_FOR_EXTENSIONS",
			"group:admins#member": "NOT_FOR_EXTENSIONS",
		} {
			for _, w := range writes {
				refused(t, f.as(t, who, w.method, w.target, w.body, nil), http.StatusForbidden, reason)
			}
		}

		// Nothing any of them sent was taken.
		var (
			groups struct {
				Groups []struct {
					Name string `json:"name"`
				} `json:"groups"`
			}
			planned plan
			people  struct {
				Total int `json:"total"`
			}
		)

		f.call(t, http.MethodGet, "/groups", "", &groups)
		f.call(t, http.MethodGet, "/access/plan", "", &planned)
		f.call(t, http.MethodGet, "/people?q=mallory", "", &people)

		if len(groups.Groups) != 1 || groups.Groups[0].Name != "Lab" || people.Total != 0 ||
			planned.Total != 1 || planned.Add[0] != (grant{"Ana", "user:ana", "device", "p1", "operator"}) {
			t.Errorf("after the refused writes there are groups %+v, plan %+v, %d mallory", groups.Groups, planned, people.Total)
		}

		// The question asked of the host is the one it takes for a grant on
		// a resource kind, about the person calling.
		last := f.gate.asked[len(f.gate.asked)-1]
		if want := (accessapi.CheckParams{Subject: admin, Action: "configure_resource", ObjectType: "resource_kind", ObjectID: "sink"}); last != want {
			t.Errorf("the host was asked %+v, want %+v", last, want)
		}

		// An administrator under an id of another grammar is one all the
		// same, and is not stored under it.
		if rec := f.as(t, oddAdmin, http.MethodPost, "/groups", `{"name":"Odd"}`, nil); rec.Code != http.StatusCreated {
			t.Errorf("an administrator under an odd id answered %d: %s", rec.Code, rec.Body)
		}

		if _, err := f.store.Person(context.Background(), oddAdmin); !errors.Is(err, directory.ErrNoPerson) {
			t.Errorf("a caller under an id the server could not hold was stored: %v", err)
		}

		// An administrator still may.
		if rec := f.call(t, http.MethodPost, "/sync", "", nil); rec.Code != http.StatusOK {
			t.Errorf("the administrator's sync answered %d: %s", rec.Code, rec.Body)
		}
	})
}

// The directory names everybody who can sign in, with their addresses, and
// the plan names what each is to hold. Only an administrator reads them. An
// operator of the extensions, whom the host lets read, is told what any
// other person is: of themselves.
func TestAPersonWhoIsNoAdministratorSeesOnlyThemselves(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, func(context.Context) (directory.Provided, error) {
			return directory.Provided{}, errors.New("https://authentik.example refused")
		})
		id := staged(t, f)

		f.call(t, http.MethodPost, "/groups", `{"name":"Shop"}`, nil)
		f.call(t, http.MethodPost, "/sync", "", nil)

		for _, who := range []string{ana, operator} {
			var people struct {
				People []map[string]any `json:"people"`
				Total  int              `json:"total"`
			}

			// Opening the page puts each caller in the directory.
			f.as(t, who, http.MethodGet, "/people?q=a&limit=500", "", &people)

			if len(people.People) != 1 || people.Total != 1 || people.People[0]["subject"] != who {
				t.Errorf("%s is told of %+v", who, people.People)
			}

			refused(t, f.as(t, who, http.MethodGet, "/people/"+admin, "", nil), http.StatusNotFound, "PERSON_NOT_FOUND")
			refused(t, f.as(t, who, http.MethodGet, "/people/user:nobody", "", nil), http.StatusNotFound, "PERSON_NOT_FOUND")
			refused(t, f.as(t, who, http.MethodGet, "/access/plan", "", nil), http.StatusForbidden, "ADMINISTRATOR_REQUIRED")
			refused(t, f.as(t, who, http.MethodGet, "/groups/"+id+"/access", "", nil), http.StatusForbidden, "ADMINISTRATOR_REQUIRED")
			refused(t, f.as(t, who, http.MethodHead, "/access/plan", "", nil), http.StatusForbidden, "ADMINISTRATOR_REQUIRED")

			var read map[string]any

			f.as(t, who, http.MethodGet, "/status", "", &read)

			if read["principal"] != who || read["sees_all"] != false || read["provider"] != "" ||
				read["sync_error"] != "" || read["synced_at"] != "" || read["sync_refused"] != false {
				t.Errorf("%s reads the status %+v", who, read)
			}
		}

		var own map[string]any

		if rec := f.as(t, ana, http.MethodGet, "/people/"+ana, "", &own); rec.Code != http.StatusOK || own["name"] != "Ana" {
			t.Errorf("ana reads herself as %d, %+v", rec.Code, own)
		}

		// A person is told the groups they are in, by id and name, and
		// nothing of any other.
		for who, want := range map[string]string{
			ana:      `{"groups":[{"id":` + id + `,"name":"Lab"}]}`,
			operator: `{"groups":[]}`,
		} {
			if got := strings.TrimSpace(f.as(t, who, http.MethodGet, "/groups", "", nil).Body.String()); got != want {
				t.Errorf("%s is told the groups %s, want %s", who, got, want)
			}
		}

		if got := own["groups"]; fmt.Sprint(got) != fmt.Sprintf("[map[id:%s name:Lab]]", id) {
			t.Errorf("ana's own groups read %v", got)
		}

		var read status

		f.call(t, http.MethodGet, "/status", "", &read)

		if !read.SeesAll || read.Provider != "authentik" || !strings.Contains(read.SyncError, "refused") {
			t.Errorf("the administrator reads the status %+v", read)
		}

		var everybody struct {
			Total int `json:"total"`
		}

		// The administrator, ana, the operator and the server's own account.
		if f.call(t, http.MethodGet, "/people", "", &everybody); everybody.Total != 4 {
			t.Errorf("the administrator is told of %d people", everybody.Total)
		}
	})
}

// Another extension asks for a person's default group, as the README says it
// may. It is told the subject and the group and nothing else of anybody, and
// reads no other route. The host makes no check of its own for it.
func TestAnotherExtensionReadsSubjectsAndGroupsOnly(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, nil)
		id := staged(t, f)

		f.call(t, http.MethodPost, "/people", `{"subject":"bo","name":"Bo","email":"bo@example.test"}`, nil)

		if got, want := strings.TrimSpace(f.as(t, queue, http.MethodGet, "/people/user:ana", "", nil).Body.String()),
			`{"subject":"user:ana","group":{"id":`+id+`,"name":"Lab"}}`; got != want {
			t.Errorf("the extension reads ana as %s, want %s", got, want)
		}

		if got, want := strings.TrimSpace(f.as(t, queue, http.MethodGet, "/people/user:bo", "", nil).Body.String()),
			`{"subject":"user:bo"}`; got != want {
			t.Errorf("the extension reads bo as %s, want %s", got, want)
		}

		refused(t, f.as(t, queue, http.MethodGet, "/people/user:nobody", "", nil), http.StatusNotFound, "PERSON_NOT_FOUND")

		// A search is not run for it: it would say whose address holds a text.
		want := `{"people":[{"subject":"user:admin"},{"subject":"user:ana","group":{"id":` + id +
			`,"name":"Lab"}},{"subject":"user:bo"}],"total":3}`

		if got := strings.TrimSpace(f.as(t, queue, http.MethodGet, "/people?q=example.test", "", nil).Body.String()); got != want {
			t.Errorf("the extension reads the people as %s, want %s", got, want)
		}

		var paged struct {
			People []map[string]any `json:"people"`
			Total  int              `json:"total"`
		}

		if f.as(t, queue, http.MethodGet, "/people?limit=1&offset=2", "", &paged); len(paged.People) != 1 ||
			paged.People[0]["subject"] != "user:bo" || paged.Total != 3 {
			t.Errorf("the extension's second page reads %+v", paged)
		}

		for _, target := range []string{"/status", "/groups", "/groups/" + id + "/access", "/access/plan"} {
			refused(t, f.as(t, queue, http.MethodGet, target, "", nil), http.StatusForbidden, "NOT_FOR_EXTENSIONS")
		}

		// An extension is nobody who signs in, and is not listed.
		if _, err := f.store.Person(context.Background(), queue); !errors.Is(err, directory.ErrNoPerson) {
			t.Errorf("the extension is in the directory: %v", err)
		}

		if len(f.gate.asked) > 0 && f.gate.asked[len(f.gate.asked)-1].Subject == queue {
			t.Error("the host was asked what an extension may do")
		}
	})
}

// Only what the server has can be staged for an administrator to apply, and
// only a person it could hold.
func TestWhatCanBeStagedIsChecked(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, nil)
		id := staged(t, f)

		for _, body := range []string{
			`{"object_type":"org","object_id":"local","role":"manager"}`,
			`{"object_type":"org","object_id":"local","role":"admin"}`,
			`{"object_type":"org","object_id":"other","role":"viewer"}`,
			`{"object_type":"resource_kind","object_id":"driver","role":"manager"}`,
			`{"object_type":"resource_kind","object_id":"*","role":"viewer"}`,
			`{"object_type":"device","object_id":"../p1","role":"viewer"}`,
			`{"object_type":"device","object_id":"P1","role":"viewer"}`,
			`{"object_type":"device","object_id":"p1","role":"owner"}`,
			`{"object_type":"group","object_id":"admins","role":"viewer"}`,
			`{"object_type":"device","object_id":"p1","role":"viewer"} {"object_type":"org","object_id":"local","role":"operator"}`,
			`{"object_type":"device","object_id":"p1","role":"viewer","subject":"user:ana"}`,
			`[]`,
		} {
			refused(t, f.call(t, http.MethodPut, "/groups/"+id+"/access", body, nil), http.StatusBadRequest, "INVALID_REQUEST")
		}

		long := strings.Repeat("a", 64)

		for _, body := range []string{
			`{"subject":"a b"}`,
			`{"subject":"Ana"}`,
			`{"subject":"ana@example.test"}`,
			`{"subject":"user:"}`,
			`{"subject":"sink:queue"}`,
			`{"subject":"ana#member"}`,
			`{"subject":"-ana"}`,
			`{"subject":"` + long + `"}`,
			`{"subject":"ana","name":"` + strings.Repeat("n", 201) + `"}`,
			`{"subject":"ana","name":"A\u0007na"}`,
			`{"subject":"ana","email":"` + strings.Repeat("e", 255) + `"}`,
			`{"subject":"ana","email":"a\nb"}`,
			`{"subject":"ana"}{"subject":"bo"}`,
			`{"subject":"ana"} trailing`,
		} {
			refused(t, f.call(t, http.MethodPost, "/people", body, nil), http.StatusBadRequest, "INVALID_REQUEST")
		}

		for _, body := range []string{
			`{"name":"` + strings.Repeat("g", 101) + `"}`,
			`{"name":"La\tb"}`,
			`{"name":"One"}{"name":"Two"}`,
		} {
			refused(t, f.call(t, http.MethodPost, "/groups", body, nil), http.StatusBadRequest, "INVALID_REQUEST")
			refused(t, f.call(t, http.MethodPatch, "/groups/"+id, body, nil), http.StatusBadRequest, "INVALID_REQUEST")
		}

		// The bounds themselves are taken, counted in characters.
		if rec := f.call(t, http.MethodPost, "/people",
			`{"subject":"`+long[:63]+`","name":"`+strings.Repeat("ň", 200)+`","email":"`+strings.Repeat("e", 254)+`"}`, nil); rec.Code != http.StatusCreated {
			t.Errorf("a person at the bounds answered %d: %s", rec.Code, rec.Body)
		}

		if rec := f.call(t, http.MethodPost, "/groups", `{"name":"`+strings.Repeat("ž", 100)+`"}`, nil); rec.Code != http.StatusCreated {
			t.Errorf("a group at the bound answered %d: %s", rec.Code, rec.Body)
		}

		var planned plan

		if f.call(t, http.MethodGet, "/access/plan", "", &planned); planned.Total != 1 {
			t.Errorf("after the refused roles the plan reads %+v", planned)
		}
	})
}

// A record of a grant is what later withdraws it. One the plan does not
// hold is not kept, whoever sends it.
func TestOnlyAGrantOfThePlanIsRecorded(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, nil)
		staged(t, f)

		var recorded struct {
			Recorded int `json:"recorded"`
			Refused  []struct {
				grant

				Withdrawn bool `json:"withdrawn"`
			} `json:"refused"`
		}

		rec := f.call(t, http.MethodPost, "/access/applied", `{"grants":[
			{"subject":"user:boss","object_type":"org","object_id":"local","role":"operator"},
			{"subject":"user:ana","object_type":"device","object_id":"p1","role":"manager"},
			{"subject":"sink:queue","object_type":"device","object_id":"p1","role":"operator"},
			{"subject":"user:ana","object_type":"device","object_id":"p1","role":"operator","withdrawn":true},
			{"subject":"user:ana","object_type":"device","object_id":"p1","role":"operator"}
		]}`, &recorded)

		if rec.Code != http.StatusOK || recorded.Recorded != 1 || len(recorded.Refused) != 4 ||
			recorded.Refused[0].Subject != "user:boss" || !recorded.Refused[3].Withdrawn {
			t.Fatalf("the record answered %d, %+v", rec.Code, recorded)
		}

		// Nothing forged is planned for withdrawal later.
		var planned plan

		if f.call(t, http.MethodGet, "/access/plan", "", &planned); planned.Total != 0 {
			t.Errorf("after the record the plan reads %+v", planned)
		}

		one := `{"subject":"user:ana","object_type":"device","object_id":"p1","role":"operator"}`

		for _, body := range []string{
			`{"grants":[]}`,
			`{}`,
			one,
			`{"grants":[` + strings.TrimSuffix(strings.Repeat(one+",", 101), ",") + `]}`,
			`{"grants":[` + one + `]} {"grants":[` + one + `]}`,
		} {
			refused(t, f.call(t, http.MethodPost, "/access/applied", body, nil), http.StatusBadRequest, "INVALID_REQUEST")
		}
	})
}

// Opening the page writes the directory once in a while, not on every
// request, and the server's accounts are read in at most once a minute.
func TestWhoCallsIsRecordedOnceInAWhile(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, nil)

		at := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
		f.h.ClockFrom(func() time.Time { return at })

		written := func() string {
			var stamp string
			if err := db.QueryRowContext(context.Background(),
				`SELECT updated_at FROM people WHERE subject = $1`, admin).Scan(&stamp); err != nil {
				t.Fatal(err)
			}

			return stamp
		}

		f.call(t, http.MethodGet, "/people", "", nil)

		first := written()

		for range 5 {
			time.Sleep(time.Millisecond)
			f.call(t, http.MethodGet, "/people", "", nil)
			f.call(t, http.MethodGet, "/status", "", nil)
		}

		if written() != first || f.accounts.asked != 1 {
			t.Errorf("within the minute the caller was written again (%v) and the accounts were asked for %d times",
				written() != first, f.accounts.asked)
		}

		at = at.Add(61 * time.Second)

		if f.call(t, http.MethodGet, "/people", "", nil); written() != first || f.accounts.asked != 2 {
			t.Errorf("after a minute the caller was written again (%v) and the accounts were asked for %d times",
				written() != first, f.accounts.asked)
		}

		at = at.Add(10 * time.Minute)

		if f.call(t, http.MethodGet, "/status", "", nil); written() == first {
			t.Error("after ten minutes the caller was not written again")
		}

		// Somebody who is no administrator has the accounts read for nobody.
		if f.as(t, ana, http.MethodGet, "/people", "", nil); f.accounts.asked != 2 {
			t.Errorf("a person's listing asked for the accounts: %d times", f.accounts.asked)
		}
	})
}

func TestPeopleArePagedAndSearched(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, nil)
		f.accounts.people = nil

		for _, body := range []string{
			`{"subject":"ana","name":"Ana Lopez","email":"ana@example.test"}`,
			`{"subject":"bo","name":"Bo"}`,
			`{"subject":"cy","name":"Cy"}`,
		} {
			f.call(t, http.MethodPost, "/people", body, nil)
		}

		subjects := func(target string) (string, int) {
			var listing struct {
				People []person `json:"people"`
				Total  int      `json:"total"`
			}

			f.call(t, http.MethodGet, target, "", &listing)

			out := make([]string, 0, len(listing.People))
			for _, p := range listing.People {
				out = append(out, strings.TrimPrefix(p.Subject, "user:"))
			}

			return strings.Join(out, " "), listing.Total
		}

		for target, want := range map[string]string{
			"/people":                      "admin ana bo cy of 4",
			"/people?limit=2":              "admin ana of 4",
			"/people?limit=2&offset=2":     "bo cy of 4",
			"/people?offset=9":             " of 4",
			"/people?q=LOPEZ":              "ana of 1",
			"/people?q=example.test":       "ana of 1",
			"/people?q=user:c":             "cy of 1",
			"/people?q=%25":                " of 0",
			"/people?limit=9999&q=o":       "ana bo of 2",
			"/people?q=o&limit=1&offset=1": "bo of 2",
		} {
			if got, total := subjects(target); got+" of "+strconv.Itoa(total) != want {
				t.Errorf("%s answered %q of %d, want %q", target, got, total, want)
			}
		}

		for _, target := range []string{
			"/people?limit=0", "/people?limit=-1", "/people?limit=x", "/people?offset=-1", "/people?offset=1.5",
			"/people?q=" + strings.Repeat("a", 201),
		} {
			refused(t, f.call(t, http.MethodGet, target, "", nil), http.StatusBadRequest, "INVALID_REQUEST")
		}
	})
}

// The host turns an answer over 1 MiB into a failure with no body, which
// would shut an administrator of a large server out of the page. Every
// listing stays under it however long the names are.
func TestALargeDirectoryAnswersUnderTheHostsBound(t *testing.T) {
	const (
		people = 5000
		bound  = 1 << 20
	)

	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		provided := directory.Provided{Groups: []directory.ProvidedGroup{{ExternalID: "g1", Name: strings.Repeat("G", 100)}}}

		for i := range people {
			subject := fmt.Sprintf("user:person-%04d-%s", i, strings.Repeat("x", 40))
			provided.People = append(provided.People, directory.Person{
				// The longest a name and an address may be, in characters
				// that take several bytes or are escaped in JSON.
				Subject: subject, Name: strings.Repeat("<ň", 100), Email: strings.Repeat("&", 254),
			})
			provided.Groups[0].Members = append(provided.Groups[0].Members, subject)
		}

		f := served(t, db, func(context.Context) (directory.Provided, error) { return provided, nil })
		f.accounts.people = nil

		if rec := f.call(t, http.MethodPost, "/sync", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("the sync answered %d: %s", rec.Code, rec.Body)
		}

		for _, a := range []string{
			`{"object_type":"org","object_id":"local","role":"operator"}`,
			`{"object_type":"resource_kind","object_id":"storage","role":"operator"}`,
			`{"object_type":"resource_kind","object_id":"sink","role":"viewer"}`,
			`{"object_type":"device","object_id":"` + strings.Repeat("p", 63) + `","role":"manager"}`,
		} {
			if rec := f.call(t, http.MethodPut, "/groups/1/access", a, nil); rec.Code != http.StatusOK {
				t.Fatalf("giving the group access answered %d: %s", rec.Code, rec.Body)
			}
		}

		var listing struct {
			People []json.RawMessage `json:"people"`
			Total  int               `json:"total"`
		}

		// The whole directory is read a page after a page, each under the bound.
		for _, who := range []string{admin, queue} {
			read := 0

			for _, limit := range []string{"", "&limit=500", "&limit=500", "&limit=100000"} {
				rec := f.as(t, who, http.MethodGet, "/people?offset="+strconv.Itoa(read)+limit, "", &listing)
				if rec.Code != http.StatusOK || rec.Body.Len() >= bound || len(listing.People) == 0 || len(listing.People) > 500 {
					t.Fatalf("a page for %s answered %d with %d bytes and %d people", who, rec.Code, rec.Body.Len(), len(listing.People))
				}

				read += len(listing.People)
			}

			// The administrator who synced is in it as well.
			if listing.Total != people+1 || read < 400 {
				t.Errorf("%s read %d people of %d", who, read, listing.Total)
			}
		}

		var planned plan

		rec := f.call(t, http.MethodGet, "/access/plan", "", &planned)
		if rec.Code != http.StatusOK || rec.Body.Len() >= bound {
			t.Fatalf("the plan answered %d with %d bytes", rec.Code, rec.Body.Len())
		}

		if planned.Total != 4*people || len(planned.Add) == 0 || len(planned.Add) > 500 || len(planned.Remove) != 0 {
			t.Errorf("the plan holds %d of %d grants", len(planned.Add), planned.Total)
		}

		for _, target := range []string{"/status", "/groups", "/groups/1/access"} {
			if rec = f.call(t, http.MethodGet, target, "", nil); rec.Code != http.StatusOK || rec.Body.Len() >= bound {
				t.Errorf("%s answered %d with %d bytes", target, rec.Code, rec.Body.Len())
			}
		}
	})
}
