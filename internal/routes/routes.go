// Package routes is the module's HTTP surface: the people, the groups, and
// the sync with the identity provider.
//
// Every path is relative to the mount. The host lets a person in who may
// view the module's instance for a GET and operate it for anything else, and
// lets another extension in with no check at all. That is not enough here:
// an administrator's browser writes the grants this module plans, so whoever
// may write here decides what an administrator hands out. ServeHTTP therefore
// asks the host once who the caller is, and every route is held to it.
package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"

	"github.com/hanzov69/pcl-access-groups/internal/directory"
)

// maxBody is the largest request body a route reads.
const maxBody = 64 << 10

// The bounds of one answer. The host turns an answer over 1 MiB into a
// failure with no body, so every listing is paged and held under it.
const (
	// defaultPage and maxPage are how many people GET /people answers.
	defaultPage = 200
	maxPage     = 500
	// maxPlan is how many grants GET /access/plan answers.
	maxPlan = 500
	// maxApplied is how many grants one POST /access/applied records.
	maxApplied = 100
	// maxSearch is the longest text GET /people searches for.
	maxSearch = 200
	// budget is the most bytes the rows of one answer take.
	budget = 900 << 10
)

// How often the directory is written for what changes rarely.
const (
	// seenEvery is how often one caller is recorded as seen.
	seenEvery = 10 * time.Minute
	// accountsEvery is how often the server's own accounts are read in.
	accountsEvery = time.Minute
	// maxSeen bounds the callers remembered.
	maxSeen = 10000
)

// Where the store keeps when the provider was last read, what went wrong the
// last time it was not, and whether that was a sync refused for removing too
// much.
const (
	syncedKey      = "idp.synced_at"
	syncErrorKey   = "idp.error"
	syncRefusedKey = "idp.refused"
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

// The question that tells an administrator from everybody else: whether the
// person may configure the extensions. It is the action the host itself takes
// before it lets a person write a grant on a resource kind, and the one an
// admin of the organization holds on every kind. The host answers no question
// about the organization itself, so this is the nearest one it does answer.
const (
	actionAdminister = "configure_resource"
	objectKind       = "resource_kind"
	kindSink         = "sink"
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
	clock    func() time.Time
	log      *slog.Logger
	mux      *http.ServeMux

	// syncing lets one read of the provider run at a time.
	syncing sync.Mutex

	// mu guards what was written when.
	mu     sync.Mutex
	seen   map[string]time.Time
	listed time.Time
}

// New returns the routes on a directory. accounts and provider may be nil,
// and kind names the provider, empty for none. notify is called for each
// person whose default group changed, and may be nil. access may be nil, and
// then nobody is an administrator.
func New(store *directory.Store, accounts Accounts, provider Provider, kind string,
	notify func(context.Context, Changed), access Access, log *slog.Logger,
) *Routes {
	if notify == nil {
		notify = func(context.Context, Changed) {}
	}

	rt := &Routes{
		store: store, accounts: accounts, provider: provider, kind: kind, notify: notify,
		access: access, who: routesapi.PrincipalOf, clock: time.Now, log: log,
		mux: http.NewServeMux(), seen: map[string]time.Time{},
	}

	rt.read("/status", forPeople, rt.status)
	rt.read("/people", forEverybody, rt.people)
	rt.write(http.MethodPost, "/people", rt.addPerson)
	rt.read("/people/{subject}", forEverybody, rt.person)
	rt.write(http.MethodDelete, "/people/{subject}", rt.removePerson)
	rt.write(http.MethodPut, "/people/{subject}/group", rt.setGroup)
	rt.read("/groups", forPeople, rt.groups)
	rt.write(http.MethodPost, "/groups", rt.addGroup)
	rt.write(http.MethodPatch, "/groups/{id}", rt.renameGroup)
	rt.write(http.MethodDelete, "/groups/{id}", rt.deleteGroup)
	rt.read("/groups/{id}/access", forAdministrators, rt.groupAccess)
	rt.write(http.MethodPut, "/groups/{id}/access", rt.setGroupAccess)
	rt.read("/access/plan", forAdministrators, rt.plan)
	rt.write(http.MethodPost, "/access/applied", rt.applied)
	rt.write(http.MethodPost, "/sync", rt.sync)
	rt.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		refuse(w, r, RouteNotFound.
			New("this module serves no route at "+r.URL.Path).
			With(fault.StringParam("path", r.URL.Path)))
	})

	return rt
}

// PrincipalFrom replaces how the caller is read off a request, for a test:
// only the host can put the person it authorized in a request's context.
func (rt *Routes) PrincipalFrom(who func(*http.Request) string) { rt.who = who }

// ClockFrom replaces the clock that says how long ago a caller was recorded,
// for a test.
func (rt *Routes) ClockFrom(clock func() time.Time) { rt.clock = clock }

// caller is who the host says is calling, and what they are here.
type caller struct {
	principal string
	// person is a person signed in. A caller with a principal who is no
	// person is another extension.
	person bool
	// admin is a person who may set access for the whole server.
	admin bool
}

type callerKey struct{}

func callerOf(r *http.Request) caller {
	c, _ := r.Context().Value(callerKey{}).(caller)

	return c
}

// identify answers who is calling. Nobody is an administrator when the host
// cannot be asked, when it cannot say, or when it names no person.
func (rt *Routes) identify(r *http.Request) caller {
	c := caller{principal: rt.who(r)}
	c.person = strings.HasPrefix(c.principal, directory.PersonPrefix)

	// The caller is whoever the host says, under whatever id it gave them.
	// The grammar of an id is held to what is stored, not to who calls.
	if !c.person || rt.access == nil {
		return c
	}

	decision, err := rt.access.Check(r.Context(), accessapi.CheckParams{
		Subject: c.principal, Action: actionAdminister, ObjectType: objectKind, ObjectID: kindSink,
	})
	if err != nil {
		rt.log.DebugContext(r.Context(), "the host could not say what the caller may do", "error", err)

		return c
	}

	c.admin = decision.Allowed

	return c
}

// audience is who a route that reads answers.
type audience int

const (
	// forAdministrators is the zero value, so a route registered with no
	// thought answers the fewest.
	forAdministrators audience = iota
	// forPeople is every person signed in. The handler narrows what each is
	// told to what is their own.
	forPeople
	// forEverybody is every person, and another extension, which is answered a
	// reduced body.
	forEverybody
)

// read registers a GET, and holds it to who it answers.
func (rt *Routes) read(path string, to audience, handler http.HandlerFunc) {
	rt.mux.HandleFunc(http.MethodGet+" "+path, func(w http.ResponseWriter, r *http.Request) {
		c := callerOf(r)

		switch {
		case c.admin:
		case c.person && to != forAdministrators:
		case !c.person && c.principal != "" && to == forEverybody:
		default:
			refuse(w, r, notAllowed(c))

			return
		}

		handler(w, r)
	})
}

// write registers a route that changes something. ServeHTTP has already
// refused everybody but an administrator.
func (rt *Routes) write(method, path string, handler http.HandlerFunc) {
	rt.mux.HandleFunc(method+" "+path, handler)
}

func notAllowed(c caller) *fault.Fault {
	if !c.person && c.principal != "" {
		return NotForExtensions.New("another extension reads GET /people and GET /people/{subject}, and nothing else")
	}

	return AdministratorRequired.New("only an administrator of the server may do this")
}

// ServeHTTP is the one gate. It asks the host who is calling, notes a person
// so that one who opens the page is in the directory even on a server that
// lists nobody, and lets only an administrator past for anything but a read.
// No route can forget the rule, since none is reached before it.
func (rt *Routes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := rt.identify(r)
	if c.person {
		rt.note(r.Context(), c.principal)
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead && !c.admin {
		refuse(w, r, notAllowed(c))

		return
	}

	rt.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, c)))
}

// note records a caller as seen, at most once in seenEvery. The mark is set
// before the write, so many requests of one person write once, and cleared
// when the write fails.
func (rt *Routes) note(ctx context.Context, who string) {
	if !directory.ValidSubject(who) {
		return
	}

	now := rt.clock()

	rt.mu.Lock()

	if last, held := rt.seen[who]; held && now.Sub(last) < seenEvery {
		rt.mu.Unlock()

		return
	}

	if len(rt.seen) >= maxSeen {
		clear(rt.seen)
	}

	rt.seen[who] = now
	rt.mu.Unlock()

	if err := rt.store.SeePerson(ctx, directory.Person{Subject: who, Source: directory.SourceSeen}); err != nil {
		rt.log.WarnContext(ctx, "the caller could not be recorded", "error", err)

		rt.mu.Lock()
		delete(rt.seen, who)
		rt.mu.Unlock()
	}
}

// readAccounts reads the server's own accounts into the directory, at most
// once in accountsEvery and in one transaction.
func (rt *Routes) readAccounts(ctx context.Context) {
	if rt.accounts == nil {
		return
	}

	now := rt.clock()

	rt.mu.Lock()

	before := rt.listed
	if !before.IsZero() && now.Sub(before) < accountsEvery {
		rt.mu.Unlock()

		return
	}

	rt.listed = now
	rt.mu.Unlock()

	// A server that signs people in through an identity provider, or one
	// that did not grant list_people, refuses or lists nobody.
	listed, err := rt.accounts.People(ctx)
	if err != nil {
		rt.log.DebugContext(ctx, "the server listed no accounts", "error", err)

		return
	}

	held := make([]directory.Person, 0, len(listed))
	for _, p := range listed {
		held = append(held, directory.Person{Subject: p.Subject, Name: p.Name, Source: directory.SourceDirectory})
	}

	if err = rt.store.SeePeople(ctx, held); err != nil {
		rt.log.WarnContext(ctx, "the server's accounts could not be recorded", "error", err)

		rt.mu.Lock()
		rt.listed = before
		rt.mu.Unlock()
	}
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
		invalid(w, r, "role", "write viewer or operator on org local, or viewer, operator or manager "+
			"on a device or on resource_kind storage or sink")
	case errors.Is(err, directory.ErrProvided):
		refuse(w, r, HeldElsewhere.New("that is changed at the identity provider or in the server's accounts"))
	default:
		rt.log.ErrorContext(r.Context(), "a request failed", "path", r.URL.Path, "error", err)
		refuse(w, r, Internal.New(err.Error()))
	}
}

// read decodes the one JSON object a request carries, and refuses a field
// openapi.json does not name and anything after the object. A route whose
// body may be left out passes optional, and an empty body then reads as an
// empty object.
func read(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	sent, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err == nil && len(sent) > maxBody {
		err = errors.New("the body is too long")
	}

	if err == nil && optional && len(bytes.TrimSpace(sent)) == 0 {
		return true
	}

	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(sent))
		decoder.DisallowUnknownFields()

		if err = decoder.Decode(v); err == nil {
			if _, more := decoder.Token(); !errors.Is(more, io.EOF) {
				err = errors.New("the body holds more than one value")
			}
		}
	}

	if err != nil {
		invalid(w, r, "body", "send one JSON object with the fields openapi.json names")

		return false
	}

	return true
}

// fit answers the leading rows whose JSON fits in what is left of an
// answer's budget, and takes them off it. At least one row is answered while
// the budget is whole, so a page is never empty for its size alone.
func fit[T any](rows []T, left *int) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(rows))

	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil || (len(raw) > *left && *left < budget) {
			break
		}

		*left -= len(raw) + 1
		out = append(out, raw)
	}

	return out
}

// groupBody is a group. source and members are told to an administrator
// only.
type groupBody struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Source  string `json:"source,omitempty"`
	Members *int   `json:"members,omitempty"`
}

func groupOf(g directory.Group) groupBody {
	return groupBody{ID: g.ID, Name: g.Name, Source: string(g.Source), Members: &g.Members}
}

// namedGroup is a group as anybody but an administrator is told of it: its
// id and its name.
func namedGroup(g directory.Group) groupBody { return groupBody{ID: g.ID, Name: g.Name} }

type personBody struct {
	Subject string      `json:"subject"`
	Name    string      `json:"name"`
	Email   string      `json:"email,omitempty"`
	Source  string      `json:"source"`
	Group   *groupBody  `json:"group,omitempty"`
	Groups  []groupBody `json:"groups"`
}

// personOf is a person as an administrator, or the person, is told of them.
// group says how each of their groups is told.
func personOf(m directory.Member, group func(directory.Group) groupBody) personBody {
	out := personBody{
		Subject: m.Subject, Name: m.Name, Email: m.Email, Source: string(m.Source),
		Groups: make([]groupBody, 0, len(m.Groups)),
	}

	for _, g := range m.Groups {
		out.Groups = append(out.Groups, group(g))
	}

	if m.Group != nil {
		g := group(*m.Group)
		out.Group = &g
	}

	return out
}

// memberBody is a person as another extension is told of them: the subject
// and the default group, under the names personBody gives them, and nothing
// else.
type memberBody struct {
	Subject string     `json:"subject"`
	Group   *groupBody `json:"group,omitempty"`
}

func memberOf(m directory.Member) memberBody {
	out := memberBody{Subject: m.Subject}

	if m.Group != nil {
		g := namedGroup(*m.Group)
		out.Group = &g
	}

	return out
}

// statusBody is the status. Everything about the identity provider is told
// to an administrator only.
type statusBody struct {
	Principal string              `json:"principal"`
	SeesAll   bool                `json:"sees_all"`
	Provider  string              `json:"provider"`
	SyncedAt  string              `json:"synced_at"`
	SyncError string              `json:"sync_error"`
	Refused   bool                `json:"sync_refused"`
	Warnings  []directory.Warning `json:"sync_warnings"`
}

func (rt *Routes) status(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	out := statusBody{Principal: c.principal, SeesAll: c.admin, Warnings: []directory.Warning{}}

	if !c.admin {
		answer(w, http.StatusOK, out)

		return
	}

	out.Provider = rt.kind

	for k, into := range map[string]*string{syncedKey: &out.SyncedAt, syncErrorKey: &out.SyncError} {
		value, err := rt.store.Value(r.Context(), k)
		if err != nil {
			rt.fail(w, r, err, "", "")

			return
		}

		*into = value
	}

	refused, err := rt.store.Value(r.Context(), syncRefusedKey)
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	out.Refused = refused != ""

	warnings, err := rt.store.Warnings(r.Context())
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	if warnings != nil {
		out.Warnings = warnings
	}

	answer(w, http.StatusOK, out)
}

// page reads limit and offset off the query.
func page(w http.ResponseWriter, r *http.Request) (limit, offset int, ok bool) {
	limit = defaultPage

	for name, into := range map[string]*int{"limit": &limit, "offset": &offset} {
		sent := r.URL.Query().Get(name)
		if sent == "" {
			continue
		}

		n, err := strconv.Atoi(sent)
		if err != nil || n < 0 || (name == "limit" && n == 0) {
			invalid(w, r, name, "write a whole number, 1 to "+strconv.Itoa(maxPage)+" for limit and 0 or more for offset")

			return 0, 0, false
		}

		*into = n
	}

	return min(limit, maxPage), offset, true
}

// people answers the directory a page at a time. An administrator is told
// everybody, after the server's own accounts are read in. A person is told
// of themselves. Another extension is told each person's subject and default
// group.
func (rt *Routes) people(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)

	limit, offset, ok := page(w, r)
	if !ok {
		return
	}

	search := r.URL.Query().Get("q")
	if !directory.ValidText(search, maxSearch) {
		invalid(w, r, "q", "write at most "+strconv.Itoa(maxSearch)+" characters")

		return
	}

	var (
		members []directory.Member
		total   int
		err     error
	)

	switch {
	case c.admin:
		rt.readAccounts(r.Context())

		members, total, err = rt.store.PeoplePage(r.Context(), search, limit, offset)
	case c.person:
		// A person who is no administrator is told only of themselves.
		var own directory.Member
		if own, err = rt.store.Person(r.Context(), c.principal); err == nil {
			total = 1
			if offset == 0 {
				members = []directory.Member{own}
			}
		} else if errors.Is(err, directory.ErrNoPerson) {
			err = nil
		}
	default:
		// Another extension searches nothing: a search would tell it whose
		// name or address holds a text.
		members, total, err = rt.store.PeoplePage(r.Context(), "", limit, offset)
	}

	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	left := budget

	var rows []json.RawMessage

	switch {
	case c.admin:
		rows = fit(bodies(members, func(m directory.Member) personBody { return personOf(m, groupOf) }), &left)
	case c.person:
		rows = fit(bodies(members, func(m directory.Member) personBody { return personOf(m, namedGroup) }), &left)
	default:
		rows = fit(bodies(members, memberOf), &left)
	}

	answer(w, http.StatusOK, map[string]any{"people": rows, "total": total})
}

func bodies[T any](members []directory.Member, body func(directory.Member) T) []T {
	out := make([]T, 0, len(members))
	for _, m := range members {
		out = append(out, body(m))
	}

	return out
}

func (rt *Routes) person(w http.ResponseWriter, r *http.Request) {
	c, subject := callerOf(r), r.PathValue("subject")

	// A person who is no administrator is told only of themselves, and
	// anybody else reads as nobody.
	if c.person && !c.admin && subject != c.principal {
		rt.fail(w, r, directory.ErrNoPerson, subject, "")

		return
	}

	m, err := rt.store.Person(r.Context(), subject)
	if err != nil {
		rt.fail(w, r, err, subject, "")

		return
	}

	switch {
	case c.admin:
		answer(w, http.StatusOK, personOf(m, groupOf))
	case c.person:
		answer(w, http.StatusOK, personOf(m, namedGroup))
	default:
		answer(w, http.StatusOK, memberOf(m))
	}
}

func (rt *Routes) addPerson(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Subject string `json:"subject"`
		Name    string `json:"name"`
		Email   string `json:"email"`
	}

	if !read(w, r, &body, false) {
		return
	}

	subject := strings.TrimSpace(body.Subject)
	if !strings.HasPrefix(subject, directory.PersonPrefix) {
		subject = directory.PersonPrefix + subject
	}

	// The server knows a person under an id of its own grammar. Anything
	// else could never sign in, and a grant for it would be refused.
	if !directory.ValidSubject(subject) {
		invalid(w, r, "subject", "write the id the server knows the person under: lowercase letters, digits "+
			"and '-', at most 63, such as ana or user:ana")

		return
	}

	name, email := strings.TrimSpace(body.Name), strings.TrimSpace(body.Email)

	if !directory.ValidText(name, directory.MaxName) {
		invalid(w, r, "name", "write at most "+strconv.Itoa(directory.MaxName)+" characters and no control character")

		return
	}

	if !directory.ValidText(email, directory.MaxEmail) {
		invalid(w, r, "email", "write at most "+strconv.Itoa(directory.MaxEmail)+" characters and no control character")

		return
	}

	if err := rt.store.SeePerson(r.Context(), directory.Person{
		Subject: subject, Name: name, Email: email, Source: directory.SourceManual,
	}); err != nil {
		rt.fail(w, r, err, subject, "")

		return
	}

	m, err := rt.store.Person(r.Context(), subject)
	if err != nil {
		rt.fail(w, r, err, subject, "")

		return
	}

	answer(w, http.StatusCreated, personOf(m, groupOf))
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

	if !read(w, r, &body, false) {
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
	answer(w, http.StatusOK, personOf(m, groupOf))
}

// tell announces a person's default group as it is now.
func (rt *Routes) tell(ctx context.Context, m directory.Member) {
	changed := Changed{Subject: m.Subject}
	if m.Group != nil {
		changed.GroupID, changed.GroupName = m.Group.ID, m.Group.Name
	}

	rt.notify(ctx, changed)
}

// groups answers every group to an administrator, with how many people are
// in each. Anybody else is told the groups they are in, by id and name.
func (rt *Routes) groups(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)

	if !c.admin {
		own, err := rt.store.Person(r.Context(), c.principal)
		if err != nil && !errors.Is(err, directory.ErrNoPerson) {
			rt.fail(w, r, err, "", "")

			return
		}

		out := make([]groupBody, 0, len(own.Groups))
		for _, g := range own.Groups {
			out = append(out, namedGroup(g))
		}

		answer(w, http.StatusOK, map[string]any{"groups": out})

		return
	}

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

	if !read(w, r, &body, false) {
		return "", false
	}

	name := strings.TrimSpace(body.Name)
	if name == "" || !directory.ValidText(name, directory.MaxGroupName) {
		invalid(w, r, "name", "write a name of 1 to "+strconv.Itoa(directory.MaxGroupName)+
			" characters and no control character")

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
	for _, subject := range subjects {
		m, err := rt.store.Person(ctx, subject)
		if err != nil {
			rt.log.WarnContext(ctx, "a changed membership was not announced", "subject", subject, "error", err)

			continue
		}

		rt.tell(ctx, m)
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

// plannedBody is one grant of the plan, with the person's name beside the
// subject so the page can say whom it is for.
type plannedBody struct {
	Name string `json:"name"`
	grantBody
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
	if !read(w, r, &body, false) {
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

// plan answers the grants to withdraw and to write on the host so that every
// person holds what their groups give them: the first maxPlan of them, the
// withdrawals first, and how many there are in all. It changes nothing.
func (rt *Routes) plan(w http.ResponseWriter, r *http.Request) {
	add, remove, err := rt.store.Plan(r.Context())
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	total := len(add) + len(remove)
	remove = remove[:min(len(remove), maxPlan)]
	add = add[:min(len(add), maxPlan-len(remove))]

	subjects := make([]string, 0, len(add)+len(remove))
	for _, g := range remove {
		subjects = append(subjects, g.Subject)
	}

	for _, g := range add {
		subjects = append(subjects, g.Subject)
	}

	names, err := rt.store.Names(r.Context(), subjects)
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	planned := func(grants []directory.Grant) []plannedBody {
		out := make([]plannedBody, 0, len(grants))
		for _, g := range grants {
			out = append(out, plannedBody{
				Name:      names[g.Subject],
				grantBody: grantBody{Subject: g.Subject, accessBody: accessBody{g.ObjectType, g.ObjectID, g.Role}},
			})
		}

		return out
	}

	left := budget
	withdrawals := fit(planned(remove), &left)

	answer(w, http.StatusOK, map[string]any{
		"remove": withdrawals, "add": fit(planned(add), &left), "total": total,
	})
}

// appliedBody is one grant an administrator's browser wrote or withdrew.
type appliedBody struct {
	grantBody

	Withdrawn bool `json:"withdrawn"`
}

// applied records the grants of the plan an administrator's browser wrote
// or withdrew on the host. One the plan does not hold at that moment is not
// recorded and is answered back, so the page can undo it.
func (rt *Routes) applied(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Grants []appliedBody `json:"grants"`
	}

	if !read(w, r, &body, false) {
		return
	}

	if len(body.Grants) == 0 || len(body.Grants) > maxApplied {
		invalid(w, r, "grants", "send 1 to "+strconv.Itoa(maxApplied)+" grants")

		return
	}

	changes := make([]directory.Change, 0, len(body.Grants))
	for _, g := range body.Grants {
		changes = append(changes, directory.Change{
			Grant: directory.Grant{
				Subject: g.Subject,
				Access:  directory.Access{ObjectType: g.ObjectType, ObjectID: g.ObjectID, Role: g.Role},
			},
			Withdrawn: g.Withdrawn,
		})
	}

	refused, err := rt.store.Record(r.Context(), changes)
	if err != nil {
		rt.fail(w, r, err, "", "")

		return
	}

	out := make([]appliedBody, 0, len(refused))
	for _, i := range refused {
		out = append(out, body.Grants[i])
	}

	answer(w, http.StatusOK, map[string]any{"recorded": len(changes) - len(refused), "refused": out})
}

func (rt *Routes) sync(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Force bool `json:"force"`
	}

	if !read(w, r, &body, true) {
		return
	}

	if rt.provider == nil {
		refuse(w, r, ProviderNotConfigured.New("the module has no identity provider set"))

		return
	}

	people, groups, err := rt.Sync(r.Context(), body.Force)

	switch {
	case errors.Is(err, directory.ErrSyncRefused):
		refuse(w, r, SyncRefused.New(err.Error()))
	case err != nil:
		refuse(w, r, ProviderFailed.New(err.Error()))
	default:
		answer(w, http.StatusOK, map[string]any{"people": people, "groups": groups})
	}
}

// Sync reads the identity provider into the directory and answers how many
// people and groups it holds. It records the outcome, so the status says
// when the provider was last read and why not when it was not. It tells
// other modules about every person whose default group changed. force
// applies a read that removes most of what the provider gave before, which
// is otherwise refused.
func (rt *Routes) Sync(ctx context.Context, force bool) (int, int, error) {
	rt.syncing.Lock()
	defer rt.syncing.Unlock()

	before, err := rt.defaults(ctx)
	if err != nil {
		return 0, 0, err
	}

	provided, err := rt.provider(ctx)
	if err == nil {
		err = rt.store.Sync(ctx, provided, force)
	}

	failure, refused := "", ""
	if err != nil {
		failure = time.Now().UTC().Format(time.RFC3339) + " " + err.Error()

		if errors.Is(err, directory.ErrSyncRefused) {
			refused = "1"
		}
	}

	for k, value := range map[string]string{syncErrorKey: failure, syncRefusedKey: refused} {
		if keepErr := rt.store.SetValue(ctx, k, value); keepErr != nil {
			rt.log.WarnContext(ctx, "the outcome of the sync was not recorded", "error", keepErr)
		}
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
