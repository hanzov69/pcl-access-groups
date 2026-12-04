// Package idp reads the people and the groups an identity provider holds.
//
// A server that signs people in through an identity provider keeps no list of
// them, so the provider is the only place the module can learn who exists
// before they have done anything. authentik is the one provider read so far.
package idp

import (
	"context"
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

// Authentik reads an authentik server through its API.
type Authentik struct {
	// URL is the server's address, such as https://authentik.example.
	URL string
	// Token is an API token of an account that may list users.
	Token string
	// Subject is the provider's subject mode for the server's application:
	// one of the Subject constants. Empty is the username.
	Subject string
	// Only narrows to the members of one group, by its name: the group that
	// may sign in to the server. Empty reads everybody.
	Only string
	// Groups says whether the provider's groups become groups here.
	Groups bool
	// Prefix narrows the groups taken to those whose name begins with it,
	// and is taken off the name. Empty takes every group but Only.
	Prefix string
	// Client makes the requests. Nil is http.DefaultClient.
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
// in.
func (a Authentik) Read(ctx context.Context) (directory.Provided, error) {
	base, err := url.Parse(strings.TrimRight(a.URL, "/"))
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return directory.Provided{}, fmt.Errorf("%w: %q is not an http or https address", ErrProvider, a.URL)
	}

	var (
		out    directory.Provided
		groups = map[string]*directory.ProvidedGroup{}
		order  []string
	)

	for page := 1; page <= maxPages; page++ {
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

		if err = a.get(ctx, base.String()+"/api/v3/core/users/?"+query.Encode(), &body); err != nil {
			return directory.Provided{}, err
		}

		for _, u := range body.Results {
			subject := a.subjectOf(u)
			if subject == "" {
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

// subjectOf is the subject the server knows the person under.
func (a Authentik) subjectOf(u authentikUser) string {
	id := u.Username

	switch a.Subject {
	case SubjectEmail:
		id = u.Email
	case SubjectUUID:
		id = u.UUID
	case SubjectID:
		id = strconv.FormatInt(u.PK, 10)
	}

	if id == "" {
		return ""
	}

	return "user:" + id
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

func (a Authentik) get(ctx context.Context, address string, into any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrProvider, err)
	}

	request.Header.Set("Authorization", "Bearer "+a.Token)
	request.Header.Set("Accept", "application/json")

	client := a.Client
	if client == nil {
		client = http.DefaultClient
	}

	response, err := client.Do(request)
	if err != nil {
		// The error of a request names its address, which holds no secret:
		// the token travels in a header.
		return fmt.Errorf("%w: %w", ErrProvider, err)
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: it refused the token (HTTP %d). Check idp_token and that its account may list users",
			ErrProvider, response.StatusCode)
	}

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: HTTP %d", ErrProvider, response.StatusCode)
	}

	if err = json.NewDecoder(io.LimitReader(response.Body, maxBody)).Decode(into); err != nil {
		return fmt.Errorf("%w: its answer is not the JSON its API documents: %w", ErrProvider, err)
	}

	return nil
}
