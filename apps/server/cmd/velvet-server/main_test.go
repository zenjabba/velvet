package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Velvet-Project/velvet-server/internal/buildinfo"
)

func TestCheckHealthAcceptsReadyEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	if err := checkHealth(context.Background(), server.URL); err != nil {
		t.Fatalf("healthy readiness endpoint should pass: %v", err)
	}
}

func TestCheckHealthRejectsUnavailableEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	if err := checkHealth(context.Background(), server.URL); err == nil {
		t.Fatal("unavailable readiness endpoint should fail")
	}
}

func TestNoArgumentsStartsTheServer(t *testing.T) {
	served := false
	var stdout, stderr bytes.Buffer
	status := runCommand(nil, &stdout, &stderr, func() error { served = true; return nil })
	if status != 0 || !served {
		t.Fatalf("no arguments must start the server: status=%d served=%v", status, served)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("starting the server must not print usage: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestVersionPrintsBuildMetadataWithoutServing(t *testing.T) {
	previous := [...]string{buildinfo.Version, buildinfo.Commit, buildinfo.BuiltAt}
	buildinfo.Version, buildinfo.Commit, buildinfo.BuiltAt = "1.2.3", "abc123", "2026-11-28T00:00:00Z"
	t.Cleanup(func() { buildinfo.Version, buildinfo.Commit, buildinfo.BuiltAt = previous[0], previous[1], previous[2] })
	t.Setenv("VELVET_DATABASE_DSN", "postgres://unreachable.invalid/velvet")

	var stdout, stderr bytes.Buffer
	status := runCommand([]string{"version"}, &stdout, &stderr, func() error {
		t.Fatal("version must not start the server")
		return nil
	})
	if status != 0 {
		t.Fatalf("version exit status = %d, stderr=%q", status, stderr.String())
	}
	var got map[string]string
	decoder := json.NewDecoder(&stdout)
	if err := decoder.Decode(&got); err != nil {
		t.Fatalf("version must print one JSON object: %v", err)
	}
	if decoder.More() {
		t.Fatal("version must print exactly one JSON object")
	}
	want := map[string]string{
		"version": "1.2.3", "commit": "abc123", "builtAt": "2026-11-28T00:00:00Z",
		"packageType": buildinfo.PackageType, "goVersion": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("version = %v, want %v", got, want)
	}
}

func TestUnknownArgumentsAreUsageErrors(t *testing.T) {
	for _, arguments := range [][]string{{"serve"}, {"--version"}, {"verison"}, {"version", "extra"}, {"transcode-worker", "extra"}, {""}} {
		var stdout, stderr bytes.Buffer
		status := runCommand(arguments, &stdout, &stderr, func() error {
			t.Fatalf("%q must not start the server", arguments)
			return nil
		})
		if status != 2 {
			t.Fatalf("%q exit status = %d, want 2", arguments, status)
		}
		if stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
			t.Fatalf("%q must print usage to stderr only: stdout=%q stderr=%q", arguments, stdout.String(), stderr.String())
		}
	}
}

func TestHelpPrintsUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if status := runCommand([]string{"help"}, &stdout, &stderr, func() error { t.Fatal("help must not serve"); return nil }); status != 0 {
		t.Fatalf("help exit status = %d", status)
	}
	if !strings.Contains(stdout.String(), "velvet-server version") ||
		!strings.Contains(stdout.String(), "velvet-server transcode-worker") {
		t.Fatalf("help must list the commands: %q", stdout.String())
	}
}

func TestExistingSubcommandsStillDispatch(t *testing.T) {
	var stdout, stderr bytes.Buffer
	// Wrong arity reaches each subcommand's own validation (exit 1), not the unknown-argument path.
	for _, arguments := range [][]string{{"healthcheck"}, {"backup"}} {
		stdout.Reset()
		stderr.Reset()
		if status := runCommand(arguments, &stdout, &stderr, func() error { t.Fatal("must not serve"); return nil }); status != 1 {
			t.Fatalf("%q exit status = %d, want the subcommand's own error (1)", arguments, status)
		}
		if strings.Contains(stderr.String(), "unknown argument") {
			t.Fatalf("%q must reach its subcommand: %q", arguments, stderr.String())
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) { response.WriteHeader(http.StatusOK) }))
	defer server.Close()
	if status := runCommand([]string{"healthcheck", server.URL}, &stdout, &stderr, func() error { t.Fatal("must not serve"); return nil }); status != 0 {
		t.Fatalf("healthcheck of a ready endpoint exit status = %d", status)
	}
}
