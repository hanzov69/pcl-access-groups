package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/extension"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"

	"github.com/hanzov69/pcl-access-groups/internal/routes"
)

// TestTheManifestPublishesTheCodesDefaults holds module.yaml and this code to
// the same defaults.
func TestTheManifestPublishesTheCodesDefaults(t *testing.T) {
	manifest, err := os.ReadFile("module.yaml")
	if err != nil {
		t.Fatalf("read module.yaml: %v", err)
	}

	for _, value := range []string{defaultSubject, "15"} {
		if declared := `default: "` + value + `"`; !strings.Contains(string(manifest), declared) {
			t.Errorf("module.yaml does not declare %s", declared)
		}
	}

	if defaultSyncMinutes != 15 {
		t.Error("the default sync interval and the manifest's differ")
	}
}

func TestNoSettingIsReadFromTheEnvironment(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}

	if strings.Contains(string(source), "os.Getenv") {
		t.Fatal("main.go reads an environment variable. Declare the setting in module.yaml instead")
	}
}

func TestTheChildReportsTheManifestsNameAndVersion(t *testing.T) {
	if name != "access-groups" || release == "" {
		t.Fatalf("the child reports name %q and version %q", name, release)
	}
}

// TestTheNamespaceIsTheModulePaths holds the namespace the error codes carry
// to what the host derives from the Go module path.
func TestTheNamespaceIsTheModulePaths(t *testing.T) {
	mod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}

	path, _, _ := strings.Cut(strings.TrimPrefix(string(mod), "module "), "\n")

	derived, err := extension.NamespaceOf(strings.TrimSpace(path))
	if err != nil || derived.String() != routes.Namespace {
		t.Fatalf("the host derives %q from %s (%v), and the codes are under %q", derived, path, err, routes.Namespace)
	}
}

func TestSettingsAreChecked(t *testing.T) {
	if read, kind, _, err := provider(Settings{}); err != nil || read != nil || kind != "" {
		t.Fatalf("no settings read as %q, %v", kind, err)
	}

	read, kind, every, err := provider(Settings{
		IDP: " Authentik ", IDPURL: "http://authentik.example", IDPToken: "t", IDPSyncMinutes: 5,
	})
	if err != nil || read == nil || kind != "authentik" || every != 5*time.Minute {
		t.Fatalf("the settings read as %q every %s, %v", kind, every, err)
	}

	for what, sent := range map[string]Settings{
		"an unknown provider": {IDP: "okta", IDPURL: "http://x", IDPToken: "t"},
		"no address":          {IDP: "authentik", IDPToken: "t"},
		"no token":            {IDP: "authentik", IDPURL: "http://x"},
		"an unknown subject":  {IDP: "authentik", IDPURL: "http://x", IDPToken: "t", IDPSubject: "hashed"},
		"a negative interval": {IDP: "authentik", IDPURL: "http://x", IDPToken: "t", IDPSyncMinutes: -1},
	} {
		if _, _, _, err = provider(sent); err == nil {
			t.Errorf("%s was taken", what)
		}
	}
}

// TestEveryRouteIsDocumented holds openapi.json to the routes the process
// serves.
func TestEveryRouteIsDocumented(t *testing.T) {
	if _, err := routesapi.ParseFragment(openAPI); err != nil {
		t.Fatalf("the host would refuse openapi.json: %v", err)
	}

	var document struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}

	if err := json.Unmarshal(openAPI, &document); err != nil {
		t.Fatalf("openapi.json is not JSON: %v", err)
	}

	served := map[string][]string{
		"/status":                 {http.MethodGet},
		"/people":                 {http.MethodGet, http.MethodPost},
		"/people/{subject}":       {http.MethodGet, http.MethodDelete},
		"/people/{subject}/group": {http.MethodPut},
		"/groups":                 {http.MethodGet, http.MethodPost},
		"/groups/{id}":            {http.MethodPatch, http.MethodDelete},
		"/sync":                   {http.MethodPost},
		"/groups/{id}/access":     {http.MethodGet, http.MethodPut},
		"/access/plan":            {http.MethodGet},
		"/access/applied":         {http.MethodPost},
	}

	count := 0

	for path, methods := range served {
		for _, method := range methods {
			count++

			if _, ok := document.Paths[path][strings.ToLower(method)]; !ok {
				t.Errorf("openapi.json does not describe %s %s", method, path)
			}
		}
	}

	documented := 0
	for _, operations := range document.Paths {
		documented += len(operations)
	}

	if documented != count {
		t.Errorf("openapi.json describes %d operations and the process serves %d", documented, count)
	}
}
