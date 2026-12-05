// Command access-groups is a module with both halves: this process, which
// keeps a directory of the people who can sign in and the groups they are in,
// and a browser bundle under ui/, which draws it and sets what each person
// may do.
//
// # The routes
//
//	GET    /status                    the identity provider, and when it was last read
//	GET    /people                    the people, each with their groups, a page at a time
//	POST   /people                    add a person by the name they sign in under
//	GET    /people/{subject}          one person
//	DELETE /people/{subject}          forget a person added by hand
//	PUT    /people/{subject}/group    set or clear a person's default group
//	GET    /groups                    the groups
//	POST   /groups                    make a group
//	PATCH  /groups/{id}               rename a group
//	DELETE /groups/{id}               delete a group
//	GET    /groups/{id}/access        what a group's members may do
//	PUT    /groups/{id}/access        give a group a role on the server, the storage or a printer
//	GET    /access/plan               the grants to withdraw and write for the groups' members
//	POST   /access/applied            record the grants the administrator's browser wrote or withdrew
//	POST   /sync                      read the identity provider now
//
// Each path is relative to the mount. The host takes view_resource on the
// instance before a read and operate_resource before a write, and nothing of
// another extension. The routes themselves let only an administrator of the
// server change anything or read the whole directory. The handlers are in
// internal/routes.
//
// # What it does not do
//
// It writes no grant. What a person may do on a printer is written by the
// browser half, as the administrator who is signed in, through the host's
// own grants API: a module's process has no way to write one. For a group,
// this process keeps the roles and answers a plan of the grants its members
// need. The browser half shows them to the administrator, writes the ones
// the administrator confirms, and reports them back.
//
// # Settings
//
// module.yaml declares every setting this module reads. Nothing here reads
// an environment variable.
package main

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	// The two drivers the database may need. sdk/moduledb imports none.
	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/busapi"
	"github.com/prusa3d/prusa-connect/sdk/extension"
	"github.com/prusa3d/prusa-connect/sdk/moduledb"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/prusa3d/prusa-connect/sdk/wire"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"

	"github.com/hanzov69/pcl-access-groups/internal/directory"
	"github.com/hanzov69/pcl-access-groups/internal/idp"
	"github.com/hanzov69/pcl-access-groups/internal/routes"
)

//go:embed module.yaml
var manifestYAML []byte

//nolint:gochecknoglobals // read once from the embedded manifest.
var (
	name    = manifestScalar(manifestYAML, "name")
	release = extension.Version(manifestScalar(manifestYAML, "version"))
)

// manifestScalar is the value of a top-level `key: value` line of the
// manifest, without a trailing comment or quotes.
func manifestScalar(document []byte, key string) string {
	for line := range strings.SplitSeq(string(document), "\n") {
		value, found := strings.CutPrefix(line, key+":")
		if !found {
			continue
		}

		if comment := strings.Index(value, " #"); comment >= 0 {
			value = value[:comment]
		}

		return strings.Trim(strings.TrimSpace(value), `"'`)
	}

	return ""
}

// The defaults of the settings, the same words module.yaml publishes.
const (
	defaultSubject     = idp.SubjectUsername
	defaultSyncMinutes = 15
	providerAuthentik  = "authentik"
	membershipEndpoint = "membership"
	providerTimeout    = 30 * time.Second
)

// Settings is what an operator writes under this instance's config block.
type Settings struct {
	IDP            string `json:"idp"`
	IDPURL         string `json:"idp_url"`
	IDPAllowHTTP   bool   `json:"idp_allow_http"`
	IDPToken       string `json:"idp_token"`
	IDPSubject     string `json:"idp_subject"`
	IDPIssuer      string `json:"idp_issuer"`
	IDPOnlyGroup   string `json:"idp_only_group"`
	IDPSyncGroups  bool   `json:"idp_sync_groups"`
	IDPGroupPrefix string `json:"idp_group_prefix"`
	IDPSyncMinutes int    `json:"idp_sync_minutes"`
}

var (
	errProvider   = errors.New("idp must be authentik or empty")
	errSubject    = errors.New("idp_subject must be username, email, uuid or id")
	errIncomplete = errors.New("idp is set, and idp_url or idp_token is empty")
	errMinutes    = errors.New("idp_sync_minutes must be zero or more")
	errAddress    = errors.New("idp_url must be an https or http address")
	errNoDatabase = errors.New("the operator granted this module no database. Approve its needs.database request")
)

// provider checks what the operator sent and answers how to read the
// identity provider, nil for none, and how often.
func provider(sent Settings) (routes.Provider, string, time.Duration, error) {
	kind := strings.ToLower(strings.TrimSpace(sent.IDP))
	if kind == "" {
		return nil, "", 0, nil
	}

	if kind != providerAuthentik {
		return nil, "", 0, fmt.Errorf("%w, and it is %q", errProvider, sent.IDP)
	}

	subject := strings.TrimSpace(sent.IDPSubject)
	if subject == "" {
		subject = defaultSubject
	}

	switch subject {
	case idp.SubjectUsername, idp.SubjectEmail, idp.SubjectUUID, idp.SubjectID:
	default:
		return nil, "", 0, fmt.Errorf("%w, and it is %q", errSubject, sent.IDPSubject)
	}

	if strings.TrimSpace(sent.IDPURL) == "" || sent.IDPToken == "" {
		return nil, "", 0, errIncomplete
	}

	if sent.IDPSyncMinutes < 0 {
		return nil, "", 0, errMinutes
	}

	// An http address without idp_allow_http is not refused here: a setup
	// from before that setting would then not start after an upgrade. It
	// starts, the provider is not read, and the page says why.
	address, err := url.Parse(strings.TrimSpace(sent.IDPURL))
	if err != nil || address.Host == "" || (address.Scheme != "https" && address.Scheme != "http") {
		return nil, "", 0, errAddress
	}

	reader := idp.Authentik{
		URL: strings.TrimSpace(sent.IDPURL), AllowHTTP: sent.IDPAllowHTTP, Token: sent.IDPToken,
		Subject: subject, Issuer: strings.TrimSpace(sent.IDPIssuer),
		Only: strings.TrimSpace(sent.IDPOnlyGroup), Groups: sent.IDPSyncGroups,
		Prefix: sent.IDPGroupPrefix, Client: &http.Client{Timeout: providerTimeout},
	}

	return reader.Read, kind, time.Duration(sent.IDPSyncMinutes) * time.Minute, nil
}

//go:embed openapi.json
var openAPI []byte

//go:embed migrations/sqlite/* migrations/postgres/*
var migrations embed.FS

//nolint:gochecknoglobals // a fixed description of the embedded files.
var schema = moduledb.Schema{Migrations: migrations}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	line, err := wire.Handshake{
		Protocol: wire.ProtocolMajor,
		MinMinor: wire.MinMinor,
		MaxMinor: wire.MaxMinor,
		Address:  wire.StdioAddress,
	}.Line()
	if err != nil {
		return fmt.Errorf("render the handshake: %w", err)
	}

	if _, err = os.Stdout.WriteString(line); err != nil {
		return fmt.Errorf("write the handshake: %w", err)
	}

	opened := &database{}
	defer opened.close()

	serves := wirerpc.Methods{}

	conn, err := wirerpc.NewConn(stdio{}, wirerpc.Options{Role: wirerpc.RoleChild, Methods: serves})
	if err != nil {
		return fmt.Errorf("build the session: %w", err)
	}

	maps.Copy(serves, methods(opened, conn))

	fmt.Fprintf(os.Stderr, "%s %s is serving on stdio as pid %d\n", name, release, os.Getpid())

	if err = conn.Serve(ctx); err != nil {
		return fmt.Errorf("serve: %w", err)
	}

	return nil
}

func methods(opened *database, conn *wirerpc.Conn) wirerpc.Methods {
	return wirerpc.Methods{
		wirerpc.MethodInfo: func(context.Context, wirerpc.Call) (any, error) {
			return routesapi.Describe(
				wirerpc.Info{
					Name:     name,
					Version:  release,
					Contract: wirerpc.Contract,
					Serves:   []wirerpc.Method{wirerpc.MethodConfigure},
				}, openAPI)
		},
		wirerpc.MethodConfigure: wirerpc.ConfigureReporting(
			func(ctx context.Context, sent Settings, grants wirerpc.Grants) (wirerpc.Configured, error) {
				read, kind, every, err := provider(sent)
				if err != nil {
					return wirerpc.Configured{}, err
				}

				if grants.Database == nil {
					return wirerpc.Configured{}, errNoDatabase
				}

				db, report, err := moduledb.Open(ctx, *grants.Database, schema)
				if err != nil {
					return wirerpc.Configured{}, fmt.Errorf("%w (the database is %s)", err, grants.Database)
				}

				log := slog.New(slog.NewTextHandler(os.Stderr, nil))
				bus := busapi.NewClient(conn)
				store := directory.New(db, time.Now)

				// What an earlier release let in and this one refuses goes
				// before anything is served or planned from it.
				dropped, err := store.Tidy(ctx)
				if err != nil {
					_ = db.Close()

					return wirerpc.Configured{}, err
				}

				if dropped > 0 {
					log.WarnContext(ctx, "rows this release does not take were dropped", "rows", dropped)
				}

				served := routes.New(store, accessapi.NewClient(conn), read, kind,
					// A module is silent until an operator says what it may
					// publish, so a refused emission is not a failure.
					func(ctx context.Context, c routes.Changed) {
						if emitErr := bus.Emit(ctx, membershipEndpoint, c.Subject, c); emitErr != nil {
							log.DebugContext(ctx, "the change was not announced", "subject", c.Subject, "error", emitErr)
						}
					}, accessapi.NewClient(conn), log)

				opened.swap(db, served, func(ctx context.Context) { follow(ctx, served, read != nil, every, log) })

				fmt.Fprintf(os.Stderr, "%s keeps its directory in %s\n", name, grants.Database)

				return wirerpc.Configured{Database: report.State()}, nil
			}),
		wirerpc.MethodShutdown: func(context.Context, wirerpc.Call) (any, error) {
			fmt.Fprintf(os.Stderr, "%s was asked to stop\n", name)

			opened.close()

			return nil, nil
		},
		routesapi.MethodServe: routesapi.Serve(opened),
	}
}

// follow reads the identity provider once at the start and then every so
// often, until ctx ends. A read that fails is recorded by Sync and tried
// again at the next turn.
func follow(ctx context.Context, served *routes.Routes, configured bool, every time.Duration, log *slog.Logger) {
	if !configured {
		return
	}

	for {
		if people, groups, err := served.Sync(ctx, false); err != nil {
			log.WarnContext(ctx, "the identity provider was not read", "error", err)
		} else {
			log.InfoContext(ctx, "the identity provider was read", "people", people, "groups", groups)
		}

		if every <= 0 {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// database is the handle plugin.configure opened, the routes it serves, and
// what runs beside them. A second configure replaces them all.
type database struct {
	// turn is held for the whole of one swap. mu guards the fields.
	turn        sync.Mutex
	mu          sync.Mutex
	db          *sql.DB
	served      http.Handler
	stopRunning func()
}

func (d *database) swap(next *sql.DB, served http.Handler, runners ...func(context.Context)) {
	// One swap at a time, so what one stops is what the one before started.
	d.turn.Lock()
	defer d.turn.Unlock()

	d.mu.Lock()
	old, stopOld := d.db, d.stopRunning
	d.mu.Unlock()

	// What ran beside the old routes stops before anything new starts, so
	// two loops never read the provider or write the directory at once.
	if stopOld != nil {
		stopOld()
	}

	ctx, cancel := context.WithCancel(context.Background())

	var running sync.WaitGroup

	for _, run := range runners {
		running.Go(func() { run(ctx) })
	}

	d.mu.Lock()
	d.db, d.served, d.stopRunning = next, served, func() { cancel(); running.Wait() }
	d.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}
}

func (d *database) close() { d.swap(nil, nil) }

func (d *database) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	served := d.served
	d.mu.Unlock()

	if served == nil {
		served = routes.Unconfigured
	}

	served.ServeHTTP(w, r)
}

type stdio struct{}

func (stdio) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdio) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdio) Close() error                { return os.Stdin.Close() }
