package routes_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"

	"github.com/hanzov69/pcl-access-groups/internal/dbtest"
	"github.com/hanzov69/pcl-access-groups/internal/directory"
	"github.com/hanzov69/pcl-access-groups/internal/routes"
)

type accounts []accessapi.Person

func (a accounts) People(context.Context) ([]accessapi.Person, error) { return a, nil }

type fixture struct {
	h    http.Handler
	told []routes.Changed
}

func served(t *testing.T, db *sql.DB, provider routes.Provider) *fixture {
	t.Helper()

	f := &fixture{}
	kind := ""

	if provider != nil {
		kind = "authentik"
	}

	f.h = routes.New(directory.New(db, time.Now), accounts{{Subject: "user:local", Name: "Local Account"}}, provider, kind,
		func(_ context.Context, c routes.Changed) { f.told = append(f.told, c) }, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	return f
}

func (f *fixture) call(t *testing.T, method, target, body string, into any) *httptest.ResponseRecorder {
	t.Helper()

	recorder := httptest.NewRecorder()
	f.h.ServeHTTP(recorder, httptest.NewRequest(method, target, strings.NewReader(body)))

	if into != nil {
		if err := json.Unmarshal(recorder.Body.Bytes(), into); err != nil {
			t.Fatalf("%s %s answered %d and not JSON: %v\n%s", method, target, recorder.Code, err, recorder.Body)
		}
	}

	return recorder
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
		}

		f.call(t, http.MethodGet, "/people", "", &listing)

		// The server's own account is read in beside the one added by hand.
		if len(listing.People) != 2 || listing.People[0].Subject != "user:local" || listing.People[0].Source != "directory" {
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
		refused(t, f.call(t, http.MethodPost, "/people", `{"subject":"a b"}`, nil), http.StatusBadRequest, "INVALID_REQUEST")
		refused(t, f.call(t, http.MethodPost, "/sync", "", nil), http.StatusConflict, "PROVIDER_NOT_CONFIGURED")

		if rec := f.call(t, http.MethodDelete, "/people/user:mccheese", "", nil); rec.Code != http.StatusNoContent {
			t.Errorf("forgetting the person answered %d", rec.Code)
		}
	})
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
		f.call(t, http.MethodPost, "/sync", "", nil)

		if len(f.told) != 2 {
			t.Errorf("a sync that changed nothing told %+v", f.told[2:])
		}

		var status struct {
			Provider  string `json:"provider"`
			SyncedAt  string `json:"synced_at"`
			SyncError string `json:"sync_error"`
		}

		f.call(t, http.MethodGet, "/status", "", &status)

		if status.Provider != "authentik" || status.SyncedAt == "" || status.SyncError != "" {
			t.Errorf("the status reads %+v", status)
		}

		down = true

		refused(t, f.call(t, http.MethodPost, "/sync", "", nil), http.StatusBadGateway, "PROVIDER_FAILED")
		f.call(t, http.MethodGet, "/status", "", &status)

		if !strings.Contains(status.SyncError, "the provider is away") {
			t.Errorf("the status after a failed sync reads %+v", status)
		}
	})
}

func TestAGroupsAccessIsPlannedAndRecorded(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		f := served(t, db, nil)

		var lab struct {
			ID int64 `json:"id"`
		}

		f.call(t, http.MethodPost, "/groups", `{"name":"Lab"}`, &lab)
		f.call(t, http.MethodPost, "/people", `{"subject":"ana"}`, nil)

		id := strconv.FormatInt(lab.ID, 10)
		f.call(t, http.MethodPut, "/people/user:ana/group", `{"group_id":`+id+`}`, nil)

		var held struct {
			Access []struct {
				ObjectType string `json:"object_type"`
				ObjectID   string `json:"object_id"`
				Role       string `json:"role"`
			} `json:"access"`
		}

		f.call(t, http.MethodPut, "/groups/"+id+"/access", `{"object_type":"device","object_id":"p1","role":"operator"}`, &held)

		if len(held.Access) != 1 || held.Access[0].Role != "operator" {
			t.Fatalf("the group's access reads %+v", held.Access)
		}

		type grant struct {
			Subject    string `json:"subject"`
			ObjectType string `json:"object_type"`
			ObjectID   string `json:"object_id"`
			Role       string `json:"role"`
		}

		var plan struct {
			Add    []grant `json:"add"`
			Remove []grant `json:"remove"`
		}

		f.call(t, http.MethodGet, "/access/plan", "", &plan)

		if len(plan.Add) != 1 || plan.Add[0] != (grant{"user:ana", "device", "p1", "operator"}) || len(plan.Remove) != 0 {
			t.Fatalf("the plan reads %+v", plan)
		}

		if rec := f.call(t, http.MethodPost, "/access/applied",
			`{"subject":"user:ana","object_type":"device","object_id":"p1","role":"operator"}`, nil); rec.Code != http.StatusNoContent {
			t.Fatalf("recording the grant answered %d", rec.Code)
		}

		// The role is taken from the group: the grant is to be withdrawn.
		f.call(t, http.MethodPut, "/groups/"+id+"/access", `{"object_type":"device","object_id":"p1","role":""}`, &held)
		f.call(t, http.MethodGet, "/access/plan", "", &plan)

		if len(plan.Add) != 0 || len(plan.Remove) != 1 || plan.Remove[0].Role != "operator" {
			t.Fatalf("the plan after the role went reads %+v", plan)
		}

		f.call(t, http.MethodPost, "/access/applied",
			`{"subject":"user:ana","object_type":"device","object_id":"p1","role":"operator","withdrawn":true}`, nil)
		f.call(t, http.MethodGet, "/access/plan", "", &plan)

		if len(plan.Add)+len(plan.Remove) != 0 {
			t.Errorf("the plan after the withdrawal reads %+v", plan)
		}

		refused(t, f.call(t, http.MethodPut, "/groups/"+id+"/access", `{"object_type":"device","object_id":"p1","role":"owner"}`, nil), http.StatusBadRequest, "INVALID_REQUEST")
		refused(t, f.call(t, http.MethodPut, "/groups/999/access", `{"object_type":"device","object_id":"p1","role":"viewer"}`, nil), http.StatusNotFound, "GROUP_NOT_FOUND")
		refused(t, f.call(t, http.MethodPost, "/access/applied", `{"subject":"","object_type":"device","object_id":"p1","role":"viewer"}`, nil), http.StatusBadRequest, "INVALID_REQUEST")
	})
}

// gate is the host's answer to what a person may do: admin operates this
// kind of module, and nobody else does.
type gate struct{}

func (gate) Check(_ context.Context, p accessapi.CheckParams) (accessapi.Decision, error) {
	return accessapi.Decision{Allowed: p.Subject == "user:admin" && p.Action == "operate_resource"}, nil
}

func TestAPersonWhoIsNoAdministratorSeesOnlyThemselves(t *testing.T) {
	dbtest.Each(t, func(t *testing.T, db *sql.DB) {
		store := directory.New(db, time.Now)
		h := routes.New(store, nil, nil, "", nil, gate{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		h.PrincipalFrom(func(r *http.Request) string { return r.Header.Get("Test-Principal") })

		as := func(who, method, target, body string, into any) *httptest.ResponseRecorder {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(method, target, strings.NewReader(body))
			request.Header.Set("Test-Principal", who)
			h.ServeHTTP(recorder, request)

			if into != nil {
				if err := json.Unmarshal(recorder.Body.Bytes(), into); err != nil {
					t.Fatalf("%s %s as %s answered %d and not JSON: %v", method, target, who, recorder.Code, err)
				}
			}

			return recorder
		}

		as("user:admin", http.MethodPost, "/people", `{"subject":"ana"}`, nil)
		as("user:admin", http.MethodPost, "/groups", `{"name":"Lab"}`, nil)
		as("user:admin", http.MethodPut, "/people/user:ana/group", `{"group_id":1}`, nil)
		as("user:admin", http.MethodPut, "/groups/1/access", `{"object_type":"device","object_id":"p1","role":"operator"}`, nil)

		var people struct {
			People []person `json:"people"`
		}

		// Opening the page puts each caller in the directory.
		as("user:ana", http.MethodGet, "/people", "", &people)

		if len(people.People) != 1 || people.People[0].Subject != "user:ana" || people.People[0].Group == nil {
			t.Errorf("ana is told of %+v", people.People)
		}

		as("user:admin", http.MethodGet, "/people", "", &people)

		if len(people.People) != 2 {
			t.Errorf("the administrator is told of %+v", people.People)
		}

		refused(t, as("user:ana", http.MethodGet, "/people/user:admin", "", nil), http.StatusNotFound, "PERSON_NOT_FOUND")

		var plan struct {
			Add []struct{} `json:"add"`
		}

		as("user:ana", http.MethodGet, "/access/plan", "", &plan)

		if len(plan.Add) != 0 {
			t.Errorf("ana is told the plan: %+v", plan)
		}

		as("user:admin", http.MethodGet, "/access/plan", "", &plan)

		if len(plan.Add) != 1 {
			t.Errorf("the administrator's plan reads %+v", plan)
		}

		var status struct {
			SeesAll bool `json:"sees_all"`
		}

		if as("user:ana", http.MethodGet, "/status", "", &status); status.SeesAll {
			t.Error("ana is told she sees everybody")
		}
	})
}
