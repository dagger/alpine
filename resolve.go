package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"

	goapk "chainguard.dev/apko/pkg/apk/apk"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// resolveChildArg is the argument that starts this binary as the process that
// resolves one request (see resolveInChild), instead of serving a function
// call.
const resolveChildArg = "resolve-packages"

func init() {
	if len(os.Args) == 2 && os.Args[1] == resolveChildArg {
		os.Exit(resolveChild(os.Stdin, os.Stdout))
	}
}

// resolveRequest is what resolving packages needs: the repositories to read
// the indexes of, the keys to verify them with, and the packages to resolve.
type resolveRequest struct {
	Repositories []string          `json:"repositories"`
	Keys         map[string][]byte `json:"keys"`
	Arch         string            `json:"arch"`
	Packages     []string          `json:"packages"`
}

// resolvedPackage is what the rest of a call needs of a resolved package.
type resolvedPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	URL     string `json:"url"`
}

// resolveResponse is what the resolving process answers with.
type resolveResponse struct {
	Packages  []resolvedPackage `json:"packages,omitempty"`
	Conflicts []string          `json:"conflicts,omitempty"`
	// Error is the message of the error that stopped the resolve, if any.
	Error string `json:"error,omitempty"`
}

// resolveInChild resolves req in a child process: this binary, started with
// resolveChildArg. apko keeps every index it parses and every resolver it
// builds in process-wide caches it never clears: for Wolfi's indexes that is
// 150 MB, and about 40 MB for Alpine's. Left in this process, they would stay
// for as long as the call, which spends nearly all of it waiting on the
// engine. In the child they last as long as the resolve, a second or so, and
// only the packages come back.
func resolveInChild(ctx context.Context, req resolveRequest) ([]resolvedPackage, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("failed to find the resolver: %w", err)
	}
	input, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the resolve request: %w", err)
	}

	// The request goes in on stdin, not in the arguments, since extra
	// repositories can carry credentials. The child shares this process's
	// environment, so it reaches the repositories and the call's telemetry
	// the way this process does.
	cmd := exec.CommandContext(ctx, exe, resolveChildArg)
	cmd.Stdin = bytes.NewReader(input)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("resolving packages: %w", err)
	}

	var res resolveResponse
	if err := json.Unmarshal(output.Bytes(), &res); err != nil {
		return nil, fmt.Errorf("failed to decode the resolved packages: %w", err)
	}
	if res.Error != "" {
		return nil, errors.New(res.Error)
	}
	if len(res.Conflicts) > 0 {
		// conflicts aren't fatal, the most common one is "musl" on Wolfi, which only
		// happens because some packages there explicitly say it cannot be a dependency
		// (i.e. it's dependent on musl not being installed because it wants glibc).
		fmt.Printf("unfatal package conflicts: %v\n", res.Conflicts)
	}
	return res.Packages, nil
}

// resolveChild is the resolving process: it reads a resolveRequest from in
// and writes a resolveResponse to out, and returns the exit code.
func resolveChild(in io.Reader, out io.Writer) int {
	// The call's trace and its collector come in the environment, as for the
	// call itself; without them, the spans of apko's work are lost.
	ctx := telemetry.InitEmbedded(context.Background(), resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceNameKey.String("dagger-go-sdk"),
	))

	var req resolveRequest
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		fmt.Fprintf(os.Stderr, "failed to read the resolve request: %v\n", err)
		return 2
	}
	res := resolveRequestPackages(ctx, req)
	// os.Exit skips deferred calls, so spans are flushed first.
	telemetry.Close()

	if err := json.NewEncoder(out).Encode(res); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write the resolved packages: %v\n", err)
		return 2
	}
	return 0
}

// resolveRequestPackages reads the repositories' indexes and resolves the
// packages in req, with all their dependencies, in install order.
func resolveRequestPackages(ctx context.Context, req resolveRequest) resolveResponse {
	indexes, err := goapk.GetRepositoryIndexes(ctx, req.Repositories, req.Keys, req.Arch, goapk.WithHTTPClient(http.DefaultClient))
	if err != nil {
		return resolveResponse{Error: fmt.Sprintf("failed to get indexes: %v", err)}
	}
	repoPkgs, conflicts, err := resolvePackages(ctx, indexes, req.Packages)
	if err != nil {
		return resolveResponse{Error: err.Error()}
	}
	return resolveResponse{Packages: resolvedPackages(repoPkgs), Conflicts: conflicts}
}

// resolvedPackages is what the rest of a call needs of repoPkgs.
func resolvedPackages(repoPkgs []*goapk.RepositoryPackage) []resolvedPackage {
	pkgs := make([]resolvedPackage, len(repoPkgs))
	for i, pkg := range repoPkgs {
		pkgs[i] = resolvedPackage{Name: pkg.Name, Version: pkg.Version, URL: pkg.URL()}
	}
	return pkgs
}

// resolvePackages resolves pkgs, with all their dependencies, against
// indexes, in install order. It also returns the conflicts apko found, which
// don't stop the resolve.
func resolvePackages(ctx context.Context, indexes []goapk.NamedIndex, pkgs []string) ([]*goapk.RepositoryPackage, []string, error) {
	pkgResolver := goapk.NewPkgResolver(ctx, indexes)
	repoPkgs, conflicts, err := pkgResolver.GetPackagesWithDependencies(ctx, pkgs, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get packages: %w", err)
	}
	return repoPkgs, conflicts, nil
}
