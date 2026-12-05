// The codes this module refuses a caller with.
//
// A refusal a person or a client can see is a registered code, never a bare
// English sentence. The code is what the browser half switches on to choose a
// translation, and the English sentence travels beside it so a log line and
// an untranslated screen still read.
package routes

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/prusa3d/prusa-connect/sdk/fault"
)

// Namespace is this module's namespace, which the host derives from the Go
// module path github.com/hanzov69/pcl-access-groups. It is the first half of
// every code below.
const Namespace = "com.github.aux.hanzov69.pcl-access-groups"

//nolint:gochecknoglobals // a domain built once at start-up; a const cannot hold one.
var faultDomain = mustDomain(Namespace)

// The codes this module raises. Add a code here, and nowhere else, so the
// list a client branches on is one file.
//
//nolint:gochecknoglobals // definitions built once at start-up.
var (
	// RouteNotFound is a path this module does not serve.
	RouteNotFound = fault.Register(faultDomain, "ROUTE_NOT_FOUND", http.StatusNotFound, fault.Document(
		"This module does not serve that path",
		"Read openapi.json. Every path in it is relative to the mount the operator gave this module.",
		fault.RetryNever,
		fault.ShowDetail,
		"path",
	))
	// NotConfigured is a request that arrived before the module had a
	// database.
	NotConfigured = fault.Register(faultDomain, "NOT_CONFIGURED", http.StatusServiceUnavailable, fault.Document(
		"The module has no database yet",
		"Approve the module's database request in Settings, Extensions, then try again.",
		fault.RetryAllowed,
		fault.ShowDetail,
	))
	// InvalidRequest is a request whose query or body this module cannot
	// read.
	InvalidRequest = fault.Register(faultDomain, "INVALID_REQUEST", http.StatusBadRequest, fault.Document(
		"The request is not one this module can read",
		"Correct the field the detail names and send the request again.",
		fault.RetryNever,
		fault.ShowDetail,
		"field",
	))
	// AdministratorRequired is a caller who is no administrator of the
	// server asking for what only one may read or change.
	AdministratorRequired = fault.Register(faultDomain, "ADMINISTRATOR_REQUIRED", http.StatusForbidden, fault.Document(
		"Only an administrator of the server may do that",
		"Sign in as an admin of the server, or as a person given Manager on Extensions.",
		fault.RetryNever,
		fault.ShowDetail,
	))
	// NotForExtensions is another extension asking for anything but the
	// people and their default groups.
	NotForExtensions = fault.Register(faultDomain, "NOT_FOR_EXTENSIONS", http.StatusForbidden, fault.Document(
		"Another extension may not call that route",
		"Call GET /people or GET /people/{subject}. Every other route is for a person signed in.",
		fault.RetryNever,
		fault.ShowDetail,
	))
	// PersonNotFound is a subject the directory does not hold.
	PersonNotFound = fault.Register(faultDomain, "PERSON_NOT_FOUND", http.StatusNotFound, fault.Document(
		"The directory holds no person with that subject",
		"List the people and use a subject the listing answers, or add the person first.",
		fault.RetryNever,
		fault.ShowDetail,
		"subject",
	))
	// GroupNotFound is a group the directory does not hold.
	GroupNotFound = fault.Register(faultDomain, "GROUP_NOT_FOUND", http.StatusNotFound, fault.Document(
		"The directory holds no group with that id",
		"List the groups and use an id the listing answers.",
		fault.RetryNever,
		fault.ShowDetail,
		"group_id",
	))
	// GroupNameTaken is a name another group already has.
	GroupNameTaken = fault.Register(faultDomain, "GROUP_NAME_TAKEN", http.StatusConflict, fault.Document(
		"Another group already has that name",
		"Choose another name. Names differing only by case count as the same.",
		fault.RetryNever,
		fault.ShowDetail,
		"name",
	))
	// HeldElsewhere is a change to a person or a group the identity provider
	// or the server's own directory holds.
	HeldElsewhere = fault.Register(faultDomain, "HELD_ELSEWHERE", http.StatusConflict, fault.Document(
		"That is held by the identity provider or by the server's own accounts",
		"Make the change there. The next sync brings it here.",
		fault.RetryNever,
		fault.ShowDetail,
	))
	// ProviderNotConfigured is a sync asked of a module with no identity
	// provider set.
	ProviderNotConfigured = fault.Register(faultDomain, "PROVIDER_NOT_CONFIGURED", http.StatusConflict, fault.Document(
		"No identity provider is configured",
		"Set idp_url and idp_token in the module's settings, then sync again.",
		fault.RetryNever,
		fault.ShowDetail,
	))
	// ProviderFailed is an identity provider that did not answer.
	ProviderFailed = fault.Register(faultDomain, "PROVIDER_FAILED", http.StatusBadGateway, fault.Document(
		"The identity provider did not answer",
		"Check idp_url and idp_token in the module's settings and that the provider is reachable from the server.",
		fault.RetryAllowed,
		fault.ShowDetail,
	))
	// SyncRefused is a read of the identity provider that would remove more
	// than half of what it gave before, and was not applied.
	SyncRefused = fault.Register(faultDomain, "SYNC_REFUSED", http.StatusConflict, fault.Document(
		"The identity provider lists far less than before, so nothing was changed",
		"Check the provider and idp_only_group. To apply it anyway, send force with the sync.",
		fault.RetryNever,
		fault.ShowDetail,
	))
	// Internal is a failure of the module's own, such as its database.
	Internal = fault.Register(faultDomain, "INTERNAL", http.StatusInternalServerError, fault.Document(
		"The module could not answer",
		"Try again. If it keeps failing, read the server's log for this module.",
		fault.RetryAllowed,
		fault.RedactDetail,
	))
)

func mustDomain(name string) fault.Domain {
	domain, err := fault.NewDomain(name)
	if err != nil {
		panic(fmt.Sprintf("access-groups: %s is not a fault domain: %v", name, err))
	}

	return domain
}

// refuse writes one refusal as RFC 9457 frames it, which is the shape the
// generated client reads.
func refuse(w http.ResponseWriter, r *http.Request, raised *fault.Fault) {
	problem := raised.ProblemJSON(r.URL.Path)

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(problem.Status)

	_ = json.NewEncoder(w).Encode(problem)
}

// Unconfigured answers every request before the module has a database.
//
//nolint:gochecknoglobals // a handler with no state.
var Unconfigured = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	refuse(w, r, NotConfigured.New("the module has not been given a database"))
})
