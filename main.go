// A Dagger Module to integrate with Alpine Linux

package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	goapk "chainguard.dev/apko/pkg/apk/apk"
	"dagger.io/dagger/core"
	"github.com/dagger/alpine/internal/dagger"
	"golang.org/x/mod/semver"
)

type Distro string

const (
	DistroAlpine Distro = "ALPINE"
	DistroWolfi  Distro = "WOLFI"
)

func New(
	// Hardware architecture to build for
	// +optional
	arch string,
	// Alpine branch to download packages from
	// +optional
	// +default="edge"
	branch string,
	// APK packages to install
	// +optional
	packages []string,
	// Extra repositories to add to the package resolver
	// +optional
	extraRepositories []string,
	// Extra keys needed to authenticate the extra repositories
	// +optional
	extraKeyURLs []string,

	// Alpine distribution to use
	// +optional
	// +default="ALPINE"
	distro Distro,

	// Make apk work in Container: record the installed packages in the apk
	// database, configure /etc/apk, and on Wolfi add the apk-tools package.
	// This affects Container and Resolve. Directory ignores it.
	//
	// The install scripts of these packages still don't run, and apk treats
	// the packages as installed, so it doesn't run them later either.
	//
	// On Alpine, the first "apk add" may also install packages that apk
	// selects itself (install_if), or switch to a provider that apk prefers.
	//
	// Packages pinned to a version, as Resolve returns them, stay pinned in
	// /etc/apk/world. The extraRepositories are written to
	// /etc/apk/repositories as given, including any credentials in their URLs.
	// +optional
	enableApk bool,
) (Alpine, error) {
	if arch == "" {
		arch = runtime.GOARCH
	}
	goArch := arch
	if apkArch := goapk.ArchToAPK(arch); apkArch != arch {
		arch = apkArch
	}

	switch {
	case branch == "edge":
	case semver.IsValid("v" + branch):
		branch = "v" + branch
		fallthrough
	case semver.IsValid(branch):
		// discard anything after major.minor (that's how alpine branches are named)
		branch = semver.MajorMinor(branch)
	default:
		return Alpine{}, fmt.Errorf("invalid branch %s", branch)
	}

	return Alpine{
		Distro:            distro,
		Branch:            branch,
		Arch:              arch,
		Packages:          packages,
		ExtraRepositories: extraRepositories,
		ExtraKeyURLs:      extraKeyURLs,
		EnableApk:         enableApk,

		GoArch: goArch,
	}, nil
}

// An Alpine Linux configuration
type Alpine struct {
	// The distro to use
	Distro Distro
	// The hardware architecture to build for
	Arch string
	// The Alpine branch to download packages from
	Branch string
	// The APK packages to install
	Packages []string
	// Extra repositories to add to the package resolver
	ExtraRepositories []string
	// Where to download additional keys from
	ExtraKeyURLs []string
	// Whether apk works in Container
	EnableApk bool

	// the GOARCH equivalent of Arch
	// +private
	GoArch string
}

// Build an Alpine Linux container
func (m *Alpine) Container(ctx context.Context) (*dagger.Container, error) {
	res, err := m.resolve(ctx, true)
	if err != nil {
		return nil, err
	}

	ctr := core.NewContainer(dagger.ContainerOpts{Platform: dagger.Platform("linux/" + m.GoArch)})
	ctr, err = m.withPkgs(ctx, ctr, res.pkgs)
	if err != nil {
		return nil, fmt.Errorf("failed to create package container: %w", err)
	}

	ctr = ctr.WithEnvVariable("PATH", strings.Join([]string{
		"/usr/local/sbin",
		"/usr/local/bin",
		"/usr/sbin",
		"/usr/bin",
		"/sbin",
		"/bin",
	}, ":"))

	// By default "apk add" does not work in this container. Generally this is a
	// good thing since it's more efficient to install all packages here and
	// keep the output container immutable. EnableApk adds what apk needs.
	if m.EnableApk {
		ctr = m.withApk(ctr, res)
	}

	return ctr, nil
}

// Resolve the packages Container would install, with all their dependencies,
// to the exact versions the repositories offer now. Each entry is
// "name=version", so passing the result back as packages installs this same
// set for as long as the repositories keep these versions.
// +cache="session"
func (m *Alpine) Resolve(ctx context.Context) ([]string, error) {
	res, err := m.resolve(ctx, true)
	if err != nil {
		return nil, err
	}
	return packagePins(res.pkgs), nil
}

// The packages' files, with all their dependencies, merged into one
// directory with nothing run: no install scripts, no busybox links, and none
// of the base packages Container adds. Nothing in it has to run on the
// engine, so it can hold another architecture's files, such as a sysroot to
// cross-compile against, or packages to add to an image with its own base.
func (m *Alpine) Directory(ctx context.Context) (*dagger.Directory, error) {
	res, err := m.resolve(ctx, false)
	if err != nil {
		return nil, err
	}
	dir := core.NewDirectory()
	for _, pkg := range m.unpackPkgs(res.pkgs) {
		dir = dir.WithDirectory("/", pkg.dir)
	}
	return dir, nil
}

// packagePins returns each package as "name=version".
func packagePins(pkgs []*goapk.RepositoryPackage) []string {
	pins := make([]string, len(pkgs))
	for i, pkg := range pkgs {
		pins[i] = pkg.Name + "=" + pkg.Version
	}
	return pins
}

// resolution is the packages to install, in install order, with the
// repositories and keys they were resolved from.
type resolution struct {
	pkgs  []*goapk.RepositoryPackage
	repos []string
	keys  map[string][]byte
}

// resolve reads the repositories' current indexes and resolves the packages,
// with all their dependencies, in install order. withBase adds the distro's
// base packages, which Container installs and Directory leaves out.
func (m *Alpine) resolve(ctx context.Context, withBase bool) (*resolution, error) {
	var branch *goapk.ReleaseBranch
	var repos []string

	switch m.Distro {
	case DistroAlpine:
		releases, err := alpineReleases()
		if err != nil {
			return nil, fmt.Errorf("failed to get alpine releases: %w", err)
		}
		branch = releases.GetReleaseBranch(m.Branch)
		if branch == nil {
			return nil, fmt.Errorf("failed to get alpine release %q", m.Branch)
		}
		repos = alpineRepositories(*branch)
	case DistroWolfi:
		releases := wolfiReleases()
		if m.Branch != "edge" {
			return nil, fmt.Errorf("failed to get wolfi release %q", m.Branch)
		}
		branch = releases.GetReleaseBranch("main")
		if branch == nil {
			return nil, fmt.Errorf("failed to get wolfi release %q", m.Branch)
		}
		repos = wolfiRepositories()
	default:
		return nil, fmt.Errorf("unknown distro %q", m.Distro)
	}

	keys, err := fetchKeys(*branch, m.Arch, m.ExtraKeyURLs)
	if err != nil {
		return nil, fmt.Errorf("failed to get keys: %w", err)
	}
	if m.ExtraRepositories != nil {
		repos = append(repos, m.ExtraRepositories...)
	}
	indexes, err := goapk.GetRepositoryIndexes(ctx, repos, keys, m.Arch, goapk.WithHTTPClient(http.DefaultClient))
	if err != nil {
		return nil, fmt.Errorf("failed to get indexes: %w", err)
	}
	pkgs, err := resolvePackages(ctx, indexes, m.request(withBase))
	if err != nil {
		return nil, err
	}
	return &resolution{pkgs: pkgs, repos: repos, keys: keys}, nil
}

// request is the packages to resolve: the configured ones, after the
// distro's base packages when withBase is set.
func (m *Alpine) request(withBase bool) []string {
	var basePkgs []string
	if withBase {
		switch m.Distro {
		case DistroAlpine:
			basePkgs = []string{"alpine-baselayout", "alpine-release", "busybox", "apk-tools"}
		case DistroWolfi:
			basePkgs = []string{"busybox"}
			// Alpine's base already has apk.
			if m.EnableApk {
				basePkgs = append(basePkgs, "apk-tools")
			}
		}
	}
	allPkgs := make([]string, 0, len(m.Packages)+len(basePkgs))
	allPkgs = append(allPkgs, basePkgs...)
	allPkgs = append(allPkgs, m.Packages...)
	return allPkgs
}

// world is what /etc/apk/world lists: each requested package once.
func (m *Alpine) world() []string {
	world := m.request(true)
	slices.Sort(world)
	return slices.Compact(world)
}

// resolvePackages resolves pkgs, with all their dependencies, against
// indexes, in install order.
func resolvePackages(ctx context.Context, indexes []goapk.NamedIndex, pkgs []string) ([]*goapk.RepositoryPackage, error) {
	pkgResolver := goapk.NewPkgResolver(ctx, indexes)
	repoPkgs, conflicts, err := pkgResolver.GetPackagesWithDependencies(ctx, pkgs, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get packages: %w", err)
	}
	if len(conflicts) > 0 {
		// conflicts aren't fatal, the most common one is "musl" on Wolfi, which only
		// happens because some packages there explicitly say it cannot be a dependency
		// (i.e. it's dependent on musl not being installed because it wants glibc).
		fmt.Printf("unfatal package conflicts: %v\n", conflicts)
	}
	return repoPkgs, nil
}

// apkPkg is one package, unpacked.
type apkPkg struct {
	name string
	dir  *dagger.Directory
}

// unpackPkgs unpacks each package on its own, on the engine's architecture,
// whatever the packages' architecture: unpacking runs nothing from them.
func (m *Alpine) unpackPkgs(repoPkgs []*goapk.RepositoryPackage) []*apkPkg {
	setupBase := core.NewContainer().From("busybox")

	// Nothing here reads a package, so nothing is unpacked until something
	// needs the container's files. Each package's unpack stays its own result,
	// shared by every image that installs that package.
	alpinePkgs := make([]*apkPkg, len(repoPkgs))
	for i, pkg := range repoPkgs {
		url := pkg.URL()
		mntPath := filepath.Join("/mnt", filepath.Base(url))
		outDir := "/out"

		unpacked := setupBase.
			WithMountedFile(mntPath, core.HTTP(url)).
			WithMountedDirectory(outDir, core.NewDirectory()).
			WithWorkdir(outDir).
			WithExec([]string{"tar", "-xf", mntPath, "--exclude=.*"})

		dir := unpacked.Directory(outDir)

		// HACK: /lib64 is a link, so don't overwrite it
		// - wolfi-baselayout links /lib64 -> /lib
		// - ld-linux installs to /lib64
		// TODO: this should *probably* apply to /usr/lib64/ and
		// /usr/local/lib64/ as well
		//
		// Checking whether the package has a lib64 would unpack it now, so the
		// move applies to every package: a step after the unpack makes sure
		// lib64 exists, which leaves the unpack the result every image shares.
		// A lib64 link is left alone, to be resolved inside the package as
		// before. A package with neither lib nor lib64 now carries an empty lib.
		if m.Distro == DistroWolfi && pkg.PackageName() != "wolfi-baselayout" {
			dir = unpacked.WithExec([]string{"sh", "-c", "[ -L lib64 ] || mkdir -p lib64"}).Directory(outDir)
			dir = dir.
				WithDirectory("/lib", dir.Directory("/lib64")).
				WithoutDirectory("/lib64")
		}

		alpinePkgs[i] = &apkPkg{
			name: pkg.PackageName(),
			dir:  dir,
		}
	}
	return alpinePkgs
}

func (m *Alpine) withPkgs(
	ctx context.Context,
	ctr *dagger.Container,
	repoPkgs []*goapk.RepositoryPackage,
) (*dagger.Container, error) {
	alpinePkgs := m.unpackPkgs(repoPkgs)

	// Layering a package onto a container that has nothing left to run copies
	// it at once, so the packages up to busybox are stacked as a directory and
	// become the root filesystem in one lazy step. Later packages layer onto
	// the busybox exec, which is still to run.
	installBusyboxSymlinks := false
	rootfs := core.NewDirectory()
	for _, pkg := range alpinePkgs {
		if installBusyboxSymlinks {
			ctr = ctr.WithDirectory("/", pkg.dir)
			continue
		}
		rootfs = rootfs.WithDirectory("/", pkg.dir)

		if pkg.name == "busybox" || pkg.name == "busybox-full" {
			// We copy apko and don't run scripts, but with a special exception for busybox,
			// whose symlinks are usually installed by a script.
			installBusyboxSymlinks = true

			// Run now to install basic symlinks for things like `sh`, `ls`, etc.
			// This is load-bearing for the corner case of the engine having custom CA certs that
			// it will try to install in this container if/when the ca-certificates package is
			// installed.
			ctr = ctr.WithRootfs(rootfs).WithExec([]string{"/bin/busybox", "--install", "-s"})
		}
	}

	// run again at the end to ensure all symlinks are installed, including those
	// normally only created after /etc/busybox-paths.d/busybox is updated
	if installBusyboxSymlinks {
		ctr = ctr.WithExec([]string{"/bin/busybox", "--install", "-s"})
	} else {
		ctr = ctr.WithRootfs(rootfs)
	}

	return ctr, nil
}

// apkInstall installs the packages with apk into a scratch root and returns
// the database apk wrote for them, which records each package with its files
// and scripts. Like unpackPkgs, it runs no install scripts and checks no
// package signatures, and it runs nothing from the packages, so it works for
// any architecture.
func (m *Alpine) apkInstall(repoPkgs []*goapk.RepositoryPackage) *dagger.Directory {
	// apk 2.14 from Alpine 3.22, for every target: apk 3 writes a
	// scripts.tar.gz, which apk 2 doesn't read.
	helper := core.NewContainer().From("alpine:3.22")
	for i, pkg := range repoPkgs {
		mntPath := fmt.Sprintf("/mnt/%06d-%s", i, pkg.Filename())
		helper = helper.WithMountedFile(mntPath, core.HTTP(pkg.URL()))
	}

	script := []string{"set -eu", "mkdir /scratch"}
	if m.Distro == DistroWolfi {
		// wolfi-baselayout links /lib to usr/lib, so apk has to find that
		// link rather than make a real /lib.
		script = append(script, "mkdir -p /scratch/usr/lib", "ln -s usr/lib /scratch/lib")
	}
	script = append(script,
		`apk --root /scratch --arch "$1" --initdb --no-scripts --no-network --allow-untrusted add /mnt/*.apk`,
		"cp -a /scratch/lib/apk/db/. /db/",
		// Only the database is kept.
		"rm -rf /scratch",
	)

	return helper.
		WithMountedDirectory("/db", core.NewDirectory()).
		WithExec([]string{"sh", "-c", strings.Join(script, "\n"), "sh", m.Arch}).
		Directory("/db")
}

// withApk adds to ctr what apk needs to work: its database and configuration.
func (m *Alpine) withApk(ctr *dagger.Container, res *resolution) *dagger.Container {
	// On Wolfi /lib is a link, which a real /lib directory would replace.
	lib := "/lib"
	if m.Distro == DistroWolfi {
		lib = "/usr/lib"
	}

	dir := core.NewDirectory().
		WithDirectory(lib+"/apk/db", m.apkInstall(res.pkgs)).
		WithDirectory(lib+"/apk/exec", core.NewDirectory()).
		WithDirectory("/var/cache/apk", core.NewDirectory()).
		WithNewFile("/etc/apk/arch", m.Arch+"\n").
		WithNewFile("/etc/apk/repositories", strings.Join(res.repos, "\n")+"\n").
		WithNewFile("/etc/apk/world", strings.Join(m.world(), "\n")+"\n")
	// In a fixed order, so the same keys give the same cached directory.
	for _, name := range slices.Sorted(maps.Keys(res.keys)) {
		dir = dir.WithNewFile("/etc/apk/keys/"+name, string(res.keys[name]))
	}

	return ctr.WithDirectory("/", dir)
}

func fetchKeys(branch goapk.ReleaseBranch, arch string, extraKeyURLs []string) (map[string][]byte, error) {
	urls := branch.KeysFor(arch, time.Now())
	if extraKeyURLs != nil {
		urls = append(urls, extraKeyURLs...)
	}
	keys := make(map[string][]byte)
	for _, u := range urls {
		res, err := http.Get(u)
		if err != nil {
			return nil, fmt.Errorf("failed to get alpine key at %s: %w", u, err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("unable to get alpine key at %s: %v", u, res.Status)
		}
		keyBytes, err := io.ReadAll(res.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read alpine key at %s: %w", u, err)
		}

		// URL may have %40 instead of @, which confuses later goapk code that looks for
		// this key name
		u = strings.ReplaceAll(u, "%40", "@")

		keys[filepath.Base(u)] = keyBytes
	}
	return keys, nil
}
