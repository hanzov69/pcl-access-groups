// Package idp reads the people and the groups an identity provider holds.
//
// A server that signs people in through an identity provider keeps no list of
// them, so the provider is the only place the module can learn who exists
// before they have done anything. authentik is the one provider read so far.
package idp

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hanzov69/pcl-access-groups/internal/directory"
)

// The ways a provider can be told to name a person to the server, which is
// what the subject after user: is.
const (
	SubjectUsername = "username"
	SubjectEmail    = "email"
	SubjectUUID     = "uuid"
	SubjectID       = "id"
)

// The bounds of one read.
const (
	pageSize = 100
	maxPages = 100
	maxBody  = 8 << 20
)

// ErrProvider reports a provider that did not answer as its API documents.
var ErrProvider = errors.New("idp: the identity provider did not answer")

// errRedirect stops a redirect. The token is sent to the address the
// operator wrote and to no other.
var errRedirect = errors.New("idp: a redirect is not followed")

// The host's rule for the id of a person an identity provider names, which
// PrincipalID mirrors. It is in the host's internal/platform/auth/oidc.
const (
	// derivedPrefix starts every id made from an issuer and a subject.
	derivedPrefix = "oidc-"
	// derivedChars is how much of the hash is kept.
	derivedChars = 32
	// maxSubjectBytes is the longest subject the host signs anybody in with.
	maxSubjectBytes = 255
)

// derivedEncoding is base32 in lowercase, without padding.
//
//nolint:gochecknoglobals // an encoding built once; a const cannot hold one.
var derivedEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// PrincipalID answers the id the server gives a person the provider at issuer
// names subject, and false when it gives none. A subject that is already an
// id of the server, and does not begin with oidc-, is the id unchanged. Any
// other becomes oidc- and 32 characters of the SHA-256 of the issuer and the
// subject, as the host derives it. That needs the issuer the server signs
// people in with: with none, such a subject has no id here. A subject the
// host signs nobody in with has none either: an empty one, one over 255
// bytes, or one with a space or a control character.
func PrincipalID(issuer, subject string) (string, bool) {
	if subject == "" || len(subject) > maxSubjectBytes {
		return "", false
	}

	for _, c := range subject {
		if c <= ' ' || c == 0x7f {
			return "", false
		}
	}

	if directory.ValidID(subject) && !strings.HasPrefix(subject, derivedPrefix) {
		return subject, true
	}

	if issuer == "" {
		return "", false
	}

	sum := sha256.Sum256([]byte(strings.TrimSuffix(issuer, "/") + "\x00" + subject))

	return derivedPrefix + derivedEncoding.EncodeToString(sum[:])[:derivedChars], true
}

// Authentik reads an authentik server through its API.
type Authentik struct {
	// URL is the server's address, such as https://authentik.example.
	URL string
	// AllowHTTP lets URL be an http address. The token then travels in the
	// clear, so it is off unless the operator asks for it.
	AllowHTTP bool
	// Token is an API token of an account that may list users.
	Token string
	// Subject is the provider's subject mode for the server's application:
	// one of the Subject constants. Empty is the username.
	Subject string
	// Issuer is the issuer the server signs people in with, its
	// core.auth.issuer. With it a subject that is no id of the server, such
	// as an address, is given the id the server derives. Without it such a
	// person is left out.
	Issuer string
	// Only narrows to the members of one group, by its name: the group that
	// may sign in to the server. Empty reads everybody.
	Only string
	// Groups says whether the provider's groups become groups here.
	Groups bool
	// Prefix narrows the groups taken to those whose name begins with it,
	// and is taken off the name. Empty takes every group but Only.
	Prefix string
	// Client makes the requests. Nil is http.DefaultClient. No redirect is
	// followed whichever it is.
	Client *http.Client
}

type authentikUser struct {
	PK       int64  `json:"pk"`
	Username string `json:"username"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	UUID     string `json:"uuid"`
	Groups   []struct {
		PK   string `json:"pk"`
		Name string `json:"name"`
	} `json:"groups_obj"`
}

// Read answers the active people the provider holds and the groups they are
// in. A person the server could not hold is counted and left out.
func (a Authentik) Read(ctx context.Context) (directory.Provided, error) {
	base, err := url.Parse(strings.TrimRight(a.URL, "/"))
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return directory.Provided{}, fmt.Errorf("%w: idp_url is not an https address", ErrProvider)
	}

	if base.Scheme == "http" && !a.AllowHTTP {
		return directory.Provided{}, fmt.Errorf(
			"%w: idp_url is an http address, which sends the token in the clear. Use https, or set idp_allow_http",
			ErrProvider)
	}

	var (
		out    directory.Provided
		groups = map[string]*directory.ProvidedGroup{}
		order  []string
	)

	for page := 1; ; page++ {
		// More people than the bound is said, never cut short: a sync of a
		// part would take the rest out of their groups.
		if page > maxPages {
			return directory.Provided{}, fmt.Errorf("%w: %s lists more than %d people, the most that are read",
				ErrProvider, base.Host, maxPages*pageSize)
		}

		query := url.Values{
			"type": {"internal"}, "is_active": {"true"},
			"page": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(pageSize)},
		}
		if a.Only != "" {
			query.Set("groups_by_name", a.Only)
		}

		var body struct {
			Pagination struct {
				Next int `json:"next"`
			} `json:"pagination"`
			Results []authentikUser `json:"results"`
		}

		if err = a.get(ctx, base, "/api/v3/core/users/?"+query.Encode(), &body); err != nil {
			return directory.Provided{}, err
		}

		for _, u := range body.Results {
			subject, held := a.subjectOf(u)
			if !held {
				out.Skipped++

				continue
			}

			out.People = append(out.People, directory.Person{Subject: subject, Name: u.Name, Email: u.Email})

			if !a.Groups {
				continue
			}

			for _, g := range u.Groups {
				name, taken := a.groupName(g.Name)
				if !taken {
					continue
				}

				held, ok := groups[g.PK]
				if !ok {
					held = &directory.ProvidedGroup{ExternalID: g.PK, Name: name}
					groups[g.PK] = held
					order = append(order, g.PK)
				}

				held.Members = append(held.Members, subject)
			}
		}

		if body.Pagination.Next == 0 || len(body.Results) == 0 {
			break
		}
	}

	for _, id := range order {
		out.Groups = append(out.Groups, *groups[id])
	}

	return out, nil
}

// subjectOf is the subject the server knows the person under, and false for
// a person it could not hold.
func (a Authentik) subjectOf(u authentikUser) (string, bool) {
	named := u.Username

	switch a.Subject {
	case SubjectEmail:
		named = u.Email
	case SubjectUUID:
		named = u.UUID
	case SubjectID:
		named = strconv.FormatInt(u.PK, 10)
	}

	id, held := PrincipalID(a.Issuer, named)

	return directory.PersonPrefix + id, held
}

// groupName says whether a provider's group becomes a group here, and under
// what name. The group that only says who may sign in is not a department.
func (a Authentik) groupName(name string) (string, bool) {
	if a.Only != "" && strings.EqualFold(name, a.Only) {
		return "", false
	}

	if a.Prefix == "" {
		return name, true
	}

	rest, found := strings.CutPrefix(name, a.Prefix)
	rest = strings.TrimSpace(rest)

	return rest, found && rest != ""
}

// get reads one page. What it reports of a failure is the provider's host
// and a short reason, never the address asked: that is kept as the sync's
// error and shown on the page.
func (a Authentik) get(ctx context.Context, base *url.URL, path string, into any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String()+path, nil)
	if err != nil {
		return fmt.Errorf("%w: idp_url is not an address a request can be sent to", ErrProvider)
	}

	request.Header.Set("Authorization", "Bearer "+a.Token)
	request.Header.Set("Accept", "application/json")

	client := http.Client{}
	if a.Client != nil {
		client = *a.Client
	}

	// A redirect would carry the token to wherever the answer points.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirect }

	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %s: %s", ErrProvider, base.Host, reason(err))
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: %s refused the token (HTTP %d). Check idp_token and that its account may list users",
			ErrProvider, base.Host, response.StatusCode)
	}

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s answered HTTP %d", ErrProvider, base.Host, response.StatusCode)
	}

	if err = json.NewDecoder(io.LimitReader(response.Body, maxBody)).Decode(into); err != nil {
		return fmt.Errorf("%w: the answer of %s is not the JSON its API documents", ErrProvider, base.Host)
	}

	return nil
}

// maxReason is the longest reason a failed request is reported with.
const maxReason = 200

// reason says why a request failed, without the address it was sent to.
func reason(err error) string {
	if errors.Is(err, errRedirect) {
		return "it answered with a redirect, which is not followed"
	}

	// The error of a request names its whole address. What it wraps does not.
	if failed, ok := errors.AsType[*url.Error](err); ok {
		if failed.Timeout() {
			return "it did not answer in time"
		}

		err = failed.Err
	}

	why := err.Error()
	if len(why) > maxReason {
		why = why[:maxReason]
	}

	return why
}
