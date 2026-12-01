package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	goapk "chainguard.dev/apko/pkg/apk/apk"
)

const testKeyName = "test.rsa.pub"

var testKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

func testKeys(t *testing.T) map[string][]byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&testKey().PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{testKeyName: pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})}
}

// signedIndex is an APKINDEX.tar.gz as a repository publishes it: the
// signature in a gzip stream of its own, with no end of archive, then the
// index in another, which the signature is over.
func signedIndex(t *testing.T, index string) []byte {
	t.Helper()

	archive := func(name, content string, end bool) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if end {
			err := tw.Close()
			if err != nil {
				t.Fatal(err)
			}
		} else if err := tw.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	body := archive("APKINDEX", index, true)
	digest := sha256.Sum256(body)
	signature, err := rsa.SignPKCS1v15(rand.Reader, testKey(), crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return append(archive(".SIGN.RSA256."+testKeyName, string(signature), false), body...)
}

// testRepository serves a repository with the index, for aarch64, and
// returns its URL.
func testRepository(t *testing.T, index string) string {
	t.Helper()
	published := signedIndex(t, index)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/os/aarch64/APKINDEX.tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(published)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/os"
}

// resolveHere is resolveInChild's request resolved in this process, as the
// module did before it had a child.
func resolveHere(ctx context.Context, req resolveRequest) ([]resolvedPackage, error) {
	indexes, err := goapk.GetRepositoryIndexes(ctx, req.Repositories, req.Keys, req.Arch, goapk.WithHTTPClient(http.DefaultClient))
	if err != nil {
		return nil, fmt.Errorf("failed to get indexes: %w", err)
	}
	pkgs, _, err := resolvePackages(ctx, indexes, req.Packages)
	if err != nil {
		return nil, err
	}
	return resolvedPackages(pkgs), nil
}

func TestChildResolvesTheSamePackages(t *testing.T) {
	t.Parallel()

	repo := testRepository(t, baseIndex)
	req := resolveRequest{
		Repositories: []string{repo},
		Keys:         testKeys(t),
		Arch:         "aarch64",
		Packages:     []string{"busybox", "git"},
	}

	got, err := resolveInChild(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	want, err := resolveHere(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the child resolved %v, resolving here gives %v", got, want)
	}

	// And not by both being empty: these are the packages, with the URLs the
	// engine downloads them from.
	sorted := slices.SortedFunc(slices.Values(got), func(a, b resolvedPackage) int { return strings.Compare(a.Name, b.Name) })
	pkgs := []resolvedPackage{
		{"busybox", "1.37.0-r0", repo + "/aarch64/busybox-1.37.0-r0.apk"},
		{"git", "2.50.0-r0", repo + "/aarch64/git-2.50.0-r0.apk"},
		{"libcurl", "8.0.0-r0", repo + "/aarch64/libcurl-8.0.0-r0.apk"},
	}
	if !slices.Equal(sorted, pkgs) {
		t.Errorf("the child resolved %v, want %v", sorted, pkgs)
	}
}

func TestChildFailsWithTheSameErrors(t *testing.T) {
	t.Parallel()

	repo := testRepository(t, baseIndex)
	req := resolveRequest{
		Repositories: []string{repo},
		Keys:         testKeys(t),
		Arch:         "aarch64",
		Packages:     []string{"nosuchpackage"},
	}
	// The index of a repository that serves none.
	missing := resolveRequest{
		Repositories: []string{repo + "/elsewhere"},
		Keys:         req.Keys,
		Arch:         req.Arch,
		Packages:     []string{"busybox"},
	}

	for name, req := range map[string]resolveRequest{
		"a package no repository has": req,
		"an index that can't be read": missing,
	} {
		t.Run(name, func(t *testing.T) {
			_, want := resolveHere(t.Context(), req)
			if want == nil {
				t.Fatal("resolving here succeeded")
			}
			_, got := resolveInChild(t.Context(), req)
			if got == nil || got.Error() != want.Error() {
				t.Errorf("the child failed with %v, resolving here fails with %v", got, want)
			}
		})
	}
}

// bigIndex is an index of n libraries, each depending on one other, so that a
// resolve of one library comes to a few packages out of a great many, as it
// does on Wolfi.
func bigIndex(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "P:lib%[1]d\nV:1.%[1]d.0-r0\nA:aarch64\nS:12345\nI:67890\nT:Library number %[1]d\nU:https://example.com/lib%[1]d\nL:MIT\no:lib%[1]d\nm:Maintainer <maintainer@example.com>\nt:1700000000\np:so:lib%[1]d.so.1=1 cmd:lib%[1]d=1.%[1]d.0\n", i)
		if i > 0 {
			fmt.Fprintf(&b, "D:lib%d\n", (i-1)/2)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// liveHeap is what the heap holds that is still reachable.
func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

// The point of the child: what apko keeps of a resolve's indexes must not stay
// in the process that serves the call.
func TestChildKeepsNoIndexInThisProcess(t *testing.T) {
	// Not parallel: it measures this process's heap, which other tests'
	// work would move.
	req := resolveRequest{
		Repositories: []string{testRepository(t, bigIndex(20000))},
		Keys:         testKeys(t),
		Arch:         "aarch64",
		Packages:     []string{"lib19999"},
	}

	before := liveHeap()
	pkgs, err := resolveInChild(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	keptByChild := int64(liveHeap() - before)
	if len(pkgs) < 10 {
		t.Fatalf("resolved only %v", pkgs)
	}

	// The same resolve here leaves the indexes in apko's caches, which shows
	// that there is something to keep.
	before = liveHeap()
	if _, err := resolveHere(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	keptHere := int64(liveHeap() - before)

	t.Logf("a resolve of %d packages kept %d KiB of heap through a child, %d KiB here", 20000, keptByChild>>10, keptHere>>10)
	if keptHere < 10<<20 {
		t.Fatalf("resolving here kept only %d KiB, too little to tell whether the child keeps any", keptHere>>10)
	}
	if keptByChild > keptHere/10 {
		t.Errorf("resolving through a child kept %d KiB, resolving here %d KiB", keptByChild>>10, keptHere>>10)
	}
}
