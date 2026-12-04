// Package routes is the module's HTTP surface: the people, the groups, and
// the sync with the identity provider.
//
// Every path is relative to the mount. The host decides who may call: it
// takes view_resource on the module's instance before a GET and
// operate_resource before anything else.
package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"

	"github.com/hanzov69/pcl-access-groups/internal/directory"
)

// maxBody is the largest request body a route reads.
const maxBody = 64 << 10

// personPrefix is how the subject of a person begins.
const personPrefix = "user:"

// syncedKey and syncErrorKey are where the store keeps when the provider was
// last read, and what went wrong the last time it was not.
const (
	syncedKey    = "idp.synced_at"
	syncErrorKey = "idp.error"
)

// Accounts lists the accounts the server itself holds. It answers nobody on a
// server that signs people in through an identity provider.
type Accounts interface {
	People(ctx context.Context) ([]accessapi.Person, error)
}

// Access asks the host whether a person may take an action, as
// accessapi.Client does.
type Access interface {
	Check(ctx context.Context, params accessapi.CheckParams) (accessapi.Decision, error)
}

// The question that tells an administrator from a person who may only look:
// whether they may operate the instances of this kind, which is what every
// write of this module takes.
const (
	actionOperate = "operate_resource"
	objectKind    = "resource_kind"
	kindSink      = "sink"
)

// Provider reads the identity provider. Nil means none is configured.
type Provider func(ctx context.Context) (directory.Provided, error)

// Changed is what the module tells other modules when a person's group
// changes.
type Changed struct {
	Subject   string `json:"subject"`
	GroupID   int64  `json:"group_id,omitempty"`
	GroupName string `json:"group_name,omitempty"`
}

// Routes serves the module's surface on one directory.
type Routes struct {
	store    *directory.Store
	accounts Accounts
	provider Provider
	kind     string
	notify   func(context.Context, Changed)
	access   Access
	who      func(*http.Request) string
	log      *slog.Logger
	mux      *http.ServeMux
}

// New returns the routes on a directory. accounts and provider may be nil,
// and kind names the provider, empty for none. notify is called for each
// person whose default group changed, and may be nil. access may be nil, and
// then everybody who may call sees everybody.
func New(store *directory.Store, accounts Accounts, provider Provider, kind string,
	notify func(context.Context, Changed), access Access, log *slog.Logger,
) *Routes {
	if notify == nil {
		notify = func(context.Context, Changed) {}
	}

	rt := &Routes{
		store: store, accounts: accounts, provider: provider, kind: kind, notify: notify,
		access: access, who: routesapi.PrincipalOf, log: log,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", rt.status)
	mux.HandleFunc("GET /people", rt.people)
	mux.HandleFunc("POST /people", rt.addPerson)
	mux.HandleFunc("GET /people/{subject}", rt.person)
	mux.HandleFunc("DELETE /people/{subject}", rt.removePerson)
	mux.HandleFunc("PUT /people/{subject}/group", rt.setGroup)
	mux.HandleFunc("GET /groups", rt.groups)
	mux.HandleFunc("POST /groups", rt.addGroup)
	mux.HandleFunc("PATCH /groups/{id}", rt.renameGroup)
	mux.HandleFunc("DELETE /groups/{id}", rt.deleteGroup)
	mux.HandleFunc("GET /groups/{id}/access", rt.groupAccess)
	mux.HandleFunc("PUT /groups/{id}/access", rt.setGroupAccess)
	mux.HandleFunc("GET /access/plan", rt.plan)
	mux.HandleFunc("POST /access/applied", rt.applied)
	mux.HandleFunc("POST /sync", rt.sync)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		refuse(w, r, RouteNotFound.
			New("this module serves no route at "+r.URL.Path).
			With(fault.StringParam("path", r.URL.Path)))
	})

	rt.mux = mux

	return rt
}

// PrincipalFrom replaces how the caller is read off a request, for a test:
// only the host can put the person it authorized in a request's context.
func (rt *Routes) PrincipalFrom(who func(*http.Request) string) { rt.who = who }

// own answers the one person the caller may see, and false for a caller who
// sees everybody: one who may also operate this module. When the host cannot
// say, the caller is shown only themselves.
func (rt *Routes) own(r *http.Request) (string, bool) {
	who := rt.who(r)
	if rt.access == nil || who == "" {
		return "", false
	}

	decision, err := rt.access.Check(r.Context(), accessapi.CheckParams{
		Subject: who, Action: actionOperate, ObjectType: objectKind, ObjectID: kindSink,
	})
	if err != nil {
		rt.log.DebugContext(r.Context(), "the host could not say what the caller may do", "error", err)
	}

	if err == nil && decision.Allowed {
		return "", false
	}

	return who, true
}

// ServeHTTP notes who is calling, so a person who opens the page is in the
// directory even on a server that lists nobody.
func (rt *Routes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if who := rt.who(r); strings.HasPrefix(who, personPrefix) {
		if err := rt.store.SeePerson(r.Context(), directory.Person{Subject: who, Source: directory.SourceSeen}); err != nil {
			rt.log.WarnContext(r.Context(), "the caller could not be recorded", "error", err)
		}
	}

	rt.mux.ServeHTTP(w, r)
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	_ = json.NewEncoder(w).Encode(body)
}

func invalid(w http.ResponseWriter, r *http.Request, field, why string) {
	refuse(w, r, InvalidRequest.New(field+": "+why).With(fault.StringParam("field", field)))
}

// fail answers a refusal of the directory by its code, and anything else as
// the module's own failure.
func (rt *Routes) fail(w http.ResponseWriter, r *http.Request, err error, subject, group string) {
	switch {
	case errors.Is(err, directory.ErrNoPerson):
		refuse(w, r, PersonNotFound.New("no person "+subject).With(fault.StringParam("subject", subject)))
	case errors.Is(err, directory.ErrNoGroup):
		refuse(w, r, GroupNotFound.New("no group "+group).With(fault.StringParam("group_id", group)))
	case errors.Is(err, directory.ErrNameTaken):
		refuse(w, r, GroupNameTaken.New("another group has that name").With(fault.StringParam("name", group)))
	case errors.Is(err, directory.ErrInvalidAccess):
		invalid(w, r, "role", "write viewer, operator or manager on an org, a device or a resource_kind")
	case errors.Is(err, directory.ErrProvided):
		refuse(w, r, HeldElsewhere.New("that is changed at the identity provider or in the server's accounts"))
	default:
		rt.log.ErrorContext(r.Context(), "a request failed", "path", r.URL.Path, "error", err)
		refuse(w, r, Internal.New(err.Error()))
	}
}

func read(w http.ResponseWriter, r *http.Request, v any) bool {
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(v); err != nil {
		invalid(w, r, "body", "send a JSON object with the fields openapi.json names")

		return false
	}

	return true
}

type groupBody struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Source  string `json:"source"`
	Members int    `json:"members"`
}

func groupOf(g directory.Group) groupBody {
	return groupBody{ID: g.ID, Name: g.Name, Source: string(g.Source), Members: g.Members}
}

type personBody struct {
	Subject string      `json:"subject"`
	Name    string      `json:"name"`
	Email   string      `json:"email,omitempty"`
	Source  string      `json:"source"`
	Group   *groupBody  `json:"group,omitempty"`
	Groups  []groupBody `json:"groups"`
}

func personOf(m directory.Member) personBody {
	out := personBody{
		Subject: m.Subject, Name: m.Name, Email: m.Email, Source: string(m.Source),
		Groups: make([]groupBody, 0, len(m.Groups)),
	}

	for _, g := range m.Groups {
		out.Groups = append(out.Groups, groupOf(g))
	}

	if m.Group != nil {
		g := groupOf(*m.Group)
		out.Group = &g
	}

	return out
}

func (rt *Routes) status(w http.ResponseWriter, r *http.Request) {
	_, restricted := rt.own(r)

	synced, err := rt.store.Value(r.Context(), syncedKey)
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	failure, err := rt.store.Value(r.Context(), syncErrorKey)
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	answer(w, http.StatusOK, map[string]any{
		"principal":  rt.who(r),
		"sees_all":   !restricted,
		"provider":   rt.kind,
		"synced_at":  synced,
		"sync_error": failure,
	})
}

// people answers the directory, after reading the server's own accounts into
// it when the server lists any.
func (rt *Routes) people(w http.ResponseWriter, r *http.Request) {
	who, restricted := rt.own(r)

	if rt.accounts != nil && !restricted {
		// A server that signs people in through an identity provider, or one
		// that did not grant list_people, refuses or lists nobody.
		listed, err := rt.accounts.People(r.Context())
		if err != nil {
			rt.log.DebugContext(r.Context(), "the server listed no accounts", "error", err)
		}

		for _, p := range listed {
			if err = rt.store.SeePerson(r.Context(), directory.Person{
				Subject: p.Subject, Name: p.Name, Source: directory.SourceDirectory,
			}); err != nil {
				rt.fail(w, r, err, "", "")

				return
			}
		}
	}

	members, err := rt.store.People(r.Context())
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	out := make([]personBody, 0, len(members))

	for _, m := range members {
		// A person who is no administrator is told only of themselves.
		if restricted && m.Subject != who {
			continue
		}

		out = append(out, personOf(m))
	}

	answer(w, http.StatusOK, map[string]any{"people": out})
}

func (rt *Routes) person(w http.ResponseWriter, r *http.Request) {
	subject := r.PathValue("subject")

	if who, restricted := rt.own(r); restricted && subject != who {
		rt.fail(w, r, directory.ErrNoPerson, subject, "")

		return
	}

	m, err := rt.store.Person(r.Context(), subject)
	if err != nil {
		rt.fail(w, r, err, subject, "")

		return
	}

	answer(w, http.StatusOK, personOf(m))
}

func (rt *Routes) addPerson(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Subject string `json:"subject"`
		Name    string `json:"name"`
		Email   string `json:"email"`
	}

	if !read(w, r, &body) {
		return
	}

	subject := strings.TrimSpace(body.Subject)
	if !strings.HasPrefix(subject, personPrefix) {
		subject = personPrefix + subject
	}

	if len(subject) == len(personPrefix) || strings.ContainsAny(subject, " \t\n/#") {
		invalid(w, r, "subject", "write the name the person signs in under, such as ana or user:ana")

		return
	}

	if err := rt.store.SeePerson(r.Context(), directory.Person{
		Subject: subject, Name: strings.TrimSpace(body.Name), Email: strings.TrimSpace(body.Email),
		Source: directory.SourceManual,
	}); err != nil {
		rt.fail(w, r, err, subject, "")

		return
	}

	m, err := rt.store.Person(r.Context(), subject)
	if err != nil {
		rt.fail(w, r, err, subject, "")

		return
	}

	answer(w, http.StatusCreated, personOf(m))
}

func (rt *Routes) removePerson(w http.ResponseWriter, r *http.Request) {
	subject := r.PathValue("subject")

	if err := rt.store.RemovePerson(r.Context(), subject); err != nil {
		rt.fail(w, r, err, subject, "")

		return
	}

	rt.notify(r.Context(), Changed{Subject: subject})
	w.WriteHeader(http.StatusNoContent)
}

func (rt *Routes) setGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		GroupID *int64 `json:"group_id"`
	}

	if !read(w, r, &body) {
		return
	}

	subject, group := r.PathValue("subject"), ""
	if body.GroupID != nil {
		group = strconv.FormatInt(*body.GroupID, 10)
	}

	if err := rt.store.SetGroup(r.Context(), subject, body.GroupID); err != nil {
		rt.fail(w, r, err, subject, group)

		return
	}

	m, err := rt.store.Person(r.Context(), subject)
	if err != nil {
		rt.fail(w, r, err, subject, group)

		return
	}

	rt.tell(r.Context(), m)
	answer(w, http.StatusOK, personOf(m))
}

// tell announces a person's default group as it is now.
func (rt *Routes) tell(ctx context.Context, m directory.Member) {
	changed := Changed{Subject: m.Subject}
	if m.Group != nil {
		changed.GroupID, changed.GroupName = m.Group.ID, m.Group.Name
	}

	rt.notify(ctx, changed)
}

func (rt *Routes) groups(w http.ResponseWriter, r *http.Request) {
	groups, err := rt.store.Groups(r.Context())
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	out := make([]groupBody, 0, len(groups))
	for _, g := range groups {
		out = append(out, groupOf(g))
	}

	answer(w, http.StatusOK, map[string]any{"groups": out})
}

// named reads the one field a group is made or renamed with.
func named(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Name string `json:"name"`
	}

	if !read(w, r, &body) {
		return "", false
	}

	name := strings.TrimSpace(body.Name)
	if name == "" || len(name) > 100 {
		invalid(w, r, "name", "write a name of 1 to 100 characters")

		return "", false
	}

	return name, true
}

func (rt *Routes) addGroup(w http.ResponseWriter, r *http.Request) {
	name, ok := named(w, r)
	if !ok {
		return
	}

	g, err := rt.store.AddGroup(r.Context(), name)
	if err != nil {
		rt.fail(w, r, err, "", name)

		return
	}

	answer(w, http.StatusCreated, groupOf(g))
}

func groupID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		refuse(w, r, GroupNotFound.New("no group "+r.PathValue("id")).
			With(fault.StringParam("group_id", r.PathValue("id"))))

		return 0, false
	}

	return id, true
}

func (rt *Routes) renameGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := groupID(w, r)
	if !ok {
		return
	}

	name, ok := named(w, r)
	if !ok {
		return
	}

	if err := rt.store.RenameGroup(r.Context(), id, name); err != nil {
		group := r.PathValue("id")
		if errors.Is(err, directory.ErrNameTaken) {
			group = name
		}

		rt.fail(w, r, err, "", group)

		return
	}

	answer(w, http.StatusOK, map[string]any{"id": id, "name": name})
}

func (rt *Routes) deleteGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := groupID(w, r)
	if !ok {
		return
	}

	members, err := rt.store.DeleteGroup(r.Context(), id)
	if err != nil {
		rt.fail(w, r, err, "", r.PathValue("id"))

		return
	}

	rt.announce(r.Context(), members)
	w.WriteHeader(http.StatusNoContent)
}

// announce tells other modules the default group of each person named, as it
// is now.
func (rt *Routes) announce(ctx context.Context, subjects []string) {
	if len(subjects) == 0 {
		return
	}

	people, err := rt.store.People(ctx)
	if err != nil {
		rt.log.WarnContext(ctx, "the changed memberships were not announced", "error", err)

		return
	}

	wanted := map[string]bool{}
	for _, s := range subjects {
		wanted[s] = true
	}

	for _, m := range people {
		if wanted[m.Subject] {
			rt.tell(ctx, m)
		}
	}
}

type accessBody struct {
	ObjectType string `json:"object_type"`
	ObjectID   string `json:"object_id"`
	Role       string `json:"role"`
}

type grantBody struct {
	Subject string `json:"subject"`
	accessBody
}

func grantsOf(grants []directory.Grant) []grantBody {
	out := make([]grantBody, 0, len(grants))
	for _, g := range grants {
		out = append(out, grantBody{Subject: g.Subject, accessBody: accessBody{g.ObjectType, g.ObjectID, g.Role}})
	}

	return out
}

func (rt *Routes) answerGroupAccess(w http.ResponseWriter, r *http.Request, id int64) {
	held, err := rt.store.GroupAccess(r.Context(), id)
	if err != nil {
		rt.fail(w, r, err, "", r.PathValue("id"))

		return
	}

	out := make([]accessBody, 0, len(held))
	for _, a := range held {
		out = append(out, accessBody{a.ObjectType, a.ObjectID, a.Role})
	}

	answer(w, http.StatusOK, map[string]any{"access": out})
}

func (rt *Routes) groupAccess(w http.ResponseWriter, r *http.Request) {
	if id, ok := groupID(w, r); ok {
		rt.answerGroupAccess(w, r, id)
	}
}

// setGroupAccess gives a group a role on one object, or takes it away. It
// writes no grant on the host: the plan then says what an administrator's
// browser has to write for the group's members.
func (rt *Routes) setGroupAccess(w http.ResponseWriter, r *http.Request) {
	id, ok := groupID(w, r)
	if !ok {
		return
	}

	var body accessBody
	if !read(w, r, &body) {
		return
	}

	if err := rt.store.SetGroupAccess(r.Context(), id, directory.Access{
		ObjectType: body.ObjectType, ObjectID: body.ObjectID, Role: body.Role,
	}); err != nil {
		rt.fail(w, r, err, "", r.PathValue("id"))

		return
	}

	rt.answerGroupAccess(w, r, id)
}

// plan answers the grants to write and to withdraw on the host so that
// every person holds what their groups give them.
func (rt *Routes) plan(w http.ResponseWriter, r *http.Request) {
	// The plan names people and what they are to hold, and only an
	// administrator can carry it out.
	if _, restricted := rt.own(r); restricted {
		answer(w, http.StatusOK, map[string]any{"add": []grantBody{}, "remove": []grantBody{}})

		return
	}
	add, remove, err := rt.store.Plan(r.Context())
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	answer(w, http.StatusOK, map[string]any{"add": grantsOf(add), "remove": grantsOf(remove)})
}

// applied records that an administrator's browser wrote or withdrew one
// grant of the plan on the host.
func (rt *Routes) applied(w http.ResponseWriter, r *http.Request) {
	var body struct {
		grantBody

		Withdrawn bool `json:"withdrawn"`
	}

	if !read(w, r, &body) {
		return
	}

	grant := directory.Grant{
		Subject: body.Subject,
		Access:  directory.Access{ObjectType: body.ObjectType, ObjectID: body.ObjectID, Role: body.Role},
	}

	var err error
	if body.Withdrawn {
		err = rt.store.Withdrawn(r.Context(), grant)
	} else {
		err = rt.store.Applied(r.Context(), grant)
	}

	if err != nil {
		rt.fail(w, r, err, body.Subject, "")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (rt *Routes) sync(w http.ResponseWriter, r *http.Request) {
	if rt.provider == nil {
		refuse(w, r, ProviderNotConfigured.New("the module has no identity provider set"))

		return
	}

	people, groups, err := rt.Sync(r.Context())
	if err != nil {
		refuse(w, r, ProviderFailed.New(err.Error()))

		return
	}

	answer(w, http.StatusOK, map[string]any{"people": people, "groups": groups})
}

// Sync reads the identity provider into the directory and answers how many
// people and groups it holds. It records the outcome, so the status says
// when the provider was last read and why not when it was not. It tells
// other modules about every person whose default group changed.
func (rt *Routes) Sync(ctx context.Context) (int, int, error) {
	before, err := rt.defaults(ctx)
	if err != nil {
		return 0, 0, err
	}

	provided, err := rt.provider(ctx)
	if err == nil {
		err = rt.store.Sync(ctx, provided)
	}

	failure := ""
	if err != nil {
		failure = time.Now().UTC().Format(time.RFC3339) + " " + err.Error()
	}

	if keepErr := rt.store.SetValue(ctx, syncErrorKey, failure); keepErr != nil {
		rt.log.WarnContext(ctx, "the outcome of the sync was not recorded", "error", keepErr)
	}

	if err != nil {
		return 0, 0, err
	}

	after, err := rt.store.People(ctx)
	if err != nil {
		return 0, 0, err
	}

	for _, m := range after {
		now := int64(0)
		if m.Group != nil {
			now = m.Group.ID
		}

		if was, held := before[m.Subject]; !held || was != now {
			rt.tell(ctx, m)
		}
	}

	return len(provided.People), len(provided.Groups), nil
}

// defaults answers each person's default group, zero for none.
func (rt *Routes) defaults(ctx context.Context) (map[string]int64, error) {
	people, err := rt.store.People(ctx)
	if err != nil {
		return nil, err
	}

	out := make(map[string]int64, len(people))

	for _, m := range people {
		out[m.Subject] = 0
		if m.Group != nil {
			out[m.Subject] = m.Group.ID
		}
	}

	return out, nil
}
