package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// releaseArchive builds a tar.gz holding one `kanea` file, the shape
// release.yml publishes.
func releaseArchive(t *testing.T, contents string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: "kanea", Mode: 0o755, Size: int64(len(contents)), Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(contents)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeRelease serves the GitHub surface selfUpdate speaks: the /releases/latest
// redirect and the per-asset download URLs. No signature assets: the
// checksum-only posture, which is also the honest CI environment.
func fakeRelease(t *testing.T, tag string, assets map[string][]byte) *releaseSource {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases/tag/"+tag, http.StatusFound)
	})
	mux.HandleFunc("/releases/tag/", func(_ http.ResponseWriter, _ *http.Request) {})
	mux.HandleFunc("/releases/download/", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		body, ok := assets[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &releaseSource{base: server.URL, client: &http.Client{Timeout: 5 * time.Second}}
}

func TestLatestResolvesFromTheRedirect(t *testing.T) {
	source := fakeRelease(t, "v9.9.9", nil)
	tag, err := source.latest(context.Background())
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	if tag != "v9.9.9" {
		t.Fatalf("tag = %q, want v9.9.9", tag)
	}
}

// A repository with no release redirects to /releases, and the literal
// "releases" must not compose into an archive name: the install script's
// lesson, kept in the binary.
func TestLatestRefusesANonReleaseRedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases", http.StatusFound)
	})
	mux.HandleFunc("/releases", func(_ http.ResponseWriter, _ *http.Request) {})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	source := &releaseSource{base: server.URL, client: &http.Client{Timeout: 5 * time.Second}}

	if _, err := source.latest(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "no published release") {
		t.Fatalf("err = %v, want the no-release refusal", err)
	}
}

func TestChecksumForFindsTheAssetLine(t *testing.T) {
	sums := []byte("abc123  kanea_1.0.0_linux_amd64.tar.gz\ndef456  kanea_1.0.0_linux_arm64.tar.gz\n")
	got, err := checksumFor(sums, "kanea_1.0.0_linux_arm64.tar.gz")
	if err != nil || got != "def456" {
		t.Fatalf("checksumFor = %q, %v; want def456", got, err)
	}
	if _, err := checksumFor(sums, "kanea_1.0.0_linux_riscv64.tar.gz"); err == nil ||
		!strings.Contains(err.Error(), "no entry") {
		t.Fatalf("err = %v, want the missing-entry refusal", err)
	}
}

func TestSelfUpdateInstallsAVerifiedRelease(t *testing.T) {
	archive := releaseArchive(t, "the new binary")
	sum := sha256.Sum256(archive)
	asset := "kanea_9.9.9_linux_amd64.tar.gz"
	source := fakeRelease(t, "v9.9.9", map[string][]byte{
		asset:           archive,
		"checksums.txt": []byte(hex.EncodeToString(sum[:]) + "  " + asset + "\n"),
	})

	target := filepath.Join(t.TempDir(), "kanea")
	if err := os.WriteFile(target, []byte("the old binary"), 0o755); err != nil { // #nosec G306: a binary
		t.Fatal(err)
	}

	notes, err := source.selfUpdate(context.Background(), "v9.9.9", asset, target, false)
	if err != nil {
		t.Fatalf("selfUpdate: %v", err)
	}
	got, err := os.ReadFile(target) // #nosec G304; a test path
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "the new binary" {
		t.Fatalf("target holds %q, want the new binary", got)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "installed v9.9.9") {
		t.Errorf("notes = %q, want the install note", joined)
	}
	// The signature posture is always said out loud, whichever branch ran;
	// cosign absent and signature absent both read as "not fully verified".
	if !strings.Contains(joined, "signature") && !strings.Contains(joined, "cosign") {
		t.Errorf("notes = %q, want the signature posture stated", joined)
	}
}

// stagingDirs lists the upgrade staging directories beside a target.
func stagingDirs(t *testing.T, target string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(filepath.Dir(target), stagingPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// /tmp is a tmpfs on Debian 13, and an upgrade staged there was charged to
// memory: on a 1 GB node the CLI was killed mid-download. The download lands
// beside the binary it replaces, and nothing of it outlives the run.
func TestSelfUpdateStagesBesideTheTarget(t *testing.T) {
	archive := releaseArchive(t, "the new binary")
	sum := sha256.Sum256(archive)
	asset := "kanea_9.9.9_linux_amd64.tar.gz"
	source := fakeRelease(t, "v9.9.9", map[string][]byte{
		asset:           archive,
		"checksums.txt": []byte(hex.EncodeToString(sum[:]) + "  " + asset + "\n"),
	})

	target := filepath.Join(t.TempDir(), "kanea")
	if err := os.WriteFile(target, []byte("the old binary"), 0o755); err != nil { // #nosec G306: a binary
		t.Fatal(err)
	}

	// Asked while the checksums are being served, which is after the archive
	// was written: wherever the archive went is where the staging is.
	var duringDownload []string
	inner := source.client.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	source.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/checksums.txt") {
			for _, dir := range stagingDirs(t, target) {
				if _, err := os.Stat(filepath.Join(dir, asset)); err == nil {
					duringDownload = append(duringDownload, dir)
				}
			}
		}
		return inner.RoundTrip(req)
	})

	if _, err := source.selfUpdate(context.Background(), "v9.9.9", asset, target, false); err != nil {
		t.Fatalf("selfUpdate: %v", err)
	}
	if len(duringDownload) != 1 {
		t.Errorf("the archive was not downloaded into a directory beside the target (found %v)", duringDownload)
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "kanea" {
		t.Errorf("the upgrade left more than the binary behind: %v", entries)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A killed upgrade leaves its staging directory where nothing sweeps, so the
// next run removes it. Only an old one: a young one may be an upgrade the
// dashboard started a minute ago.
func TestSelfUpdateRemovesOnlyStaleStagingDirectories(t *testing.T) {
	archive := releaseArchive(t, "the new binary")
	sum := sha256.Sum256(archive)
	asset := "kanea_9.9.9_linux_amd64.tar.gz"
	source := fakeRelease(t, "v9.9.9", map[string][]byte{
		asset:           archive,
		"checksums.txt": []byte(hex.EncodeToString(sum[:]) + "  " + asset + "\n"),
	})

	dir := t.TempDir()
	target := filepath.Join(dir, "kanea")
	if err := os.WriteFile(target, []byte("the old binary"), 0o755); err != nil { // #nosec G306: a binary
		t.Fatal(err)
	}
	leftover := func(name string, age time.Duration) string {
		path := filepath.Join(dir, stagingPrefix+name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, asset), []byte("half an archive"), 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
		return path
	}
	killed := leftover("killed", 2*time.Hour)
	running := leftover("running", 10*time.Minute)

	if _, err := source.selfUpdate(context.Background(), "v9.9.9", asset, target, false); err != nil {
		t.Fatalf("selfUpdate: %v", err)
	}
	if _, err := os.Stat(killed); !os.IsNotExist(err) {
		t.Errorf("a two-hour-old staging directory survived (stat: %v)", err)
	}
	if _, err := os.Stat(filepath.Join(running, asset)); err != nil {
		t.Errorf("a ten-minute-old staging directory was removed: %v", err)
	}
}

// A directory the upgrade cannot write is found before the download, and the
// error names it.
func TestSelfUpdateFailsBeforeDownloadingWithoutAStagingDirectory(t *testing.T) {
	asset := "kanea_9.9.9_linux_amd64.tar.gz"
	source := fakeRelease(t, "v9.9.9", nil)
	requests := 0
	source.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("nothing may be fetched")
	})

	// A directory that does not exist, not one made read-only: root writes
	// through a mode, and the tests run as root in some containers.
	dir := filepath.Join(t.TempDir(), "gone")
	_, err := source.selfUpdate(context.Background(), "v9.9.9", asset, filepath.Join(dir, "kanea"), false)
	if err == nil {
		t.Fatal("an upgrade with nowhere to stage succeeded")
	}
	for _, want := range []string{"create a staging directory in " + dir, "(are you root?)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
	if requests != 0 {
		t.Errorf("%d requests were made before the staging directory failed", requests)
	}
}

// The checksum gate is not optional and there is no flag to skip it.
func TestSelfUpdateRefusesACorruptArchive(t *testing.T) {
	archive := releaseArchive(t, "the new binary")
	asset := "kanea_9.9.9_linux_amd64.tar.gz"
	source := fakeRelease(t, "v9.9.9", map[string][]byte{
		asset:           archive,
		"checksums.txt": []byte(strings.Repeat("0", 64) + "  " + asset + "\n"),
	})

	target := filepath.Join(t.TempDir(), "kanea")
	if err := os.WriteFile(target, []byte("the old binary"), 0o755); err != nil { // #nosec G306: a binary
		t.Fatal(err)
	}

	_, err := source.selfUpdate(context.Background(), "v9.9.9", asset, target, false)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v, want the checksum refusal", err)
	}
	got, _ := os.ReadFile(target) // #nosec G304: a test path
	if string(got) != "the old binary" {
		t.Fatal("a refused archive still replaced the binary")
	}
}

func TestSelfUpdateRefusesAReleaseMissingItsChecksums(t *testing.T) {
	asset := "kanea_9.9.9_linux_amd64.tar.gz"
	source := fakeRelease(t, "v9.9.9", map[string][]byte{
		asset: releaseArchive(t, "x"),
		// no checksums.txt
	})
	target := filepath.Join(t.TempDir(), "kanea")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil { // #nosec G306; a binary
		t.Fatal(err)
	}
	if _, err := source.selfUpdate(context.Background(), "v9.9.9", asset, target, false); err == nil {
		t.Fatal("a release without checksums.txt was installed")
	}
}

func TestExtractBinaryIgnoresStrayEntriesAndFindsKanea(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range []struct{ name, body string }{
		{"README", "not it"},
		{"./kanea", "it"},
	} {
		if err := tw.WriteHeader(&tar.Header{
			Name: entry.name, Mode: 0o755, Size: int64(len(entry.body)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	archive := filepath.Join(dir, "a.tar.gz")
	if err := os.WriteFile(archive, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "out")
	if err := extractBinary(archive, dest); err != nil {
		t.Fatalf("extractBinary: %v", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "it" { // #nosec G304; a test path
		t.Fatalf("extracted %q, want the kanea entry", got)
	}
}

func TestExtractBinaryRefusesAnArchiveWithoutKanea(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: "something-else", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("xx")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "a.tar.gz")
	if err := os.WriteFile(archive, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractBinary(archive, filepath.Join(dir, "out")); err == nil ||
		!strings.Contains(err.Error(), "no kanea binary") {
		t.Fatalf("err = %v, want the no-binary refusal", err)
	}
}

func TestAssetNameMatchesTheReleaseContract(t *testing.T) {
	// The naming is a contract with release.yml (and install.sh); this test
	// is the tripwire for renaming one side without the other.
	name, err := assetName("v1.2.3")
	if err != nil {
		// Not linux: the refusal must say so rather than compose a URL that
		// 404s. (CI is linux; a dev laptop may not be.)
		if !strings.Contains(err.Error(), "linux") {
			t.Fatalf("err = %v, want the linux-only refusal", err)
		}
		return
	}
	if !strings.HasPrefix(name, "kanea_1.2.3_linux_") || !strings.HasSuffix(name, ".tar.gz") {
		t.Fatalf("assetName = %q, want kanea_1.2.3_linux_<arch>.tar.gz", name)
	}
}

func TestReleaseTagGrammar(t *testing.T) {
	for tag, want := range map[string]bool{
		"v0.12.0":         true,
		"v10.2.33":        true,
		"releases":        false,
		"0.12.0":          false,
		"v0.12":           false,
		"v0.12.0/../evil": false,
	} {
		if got := releaseTag.MatchString(tag); got != want {
			t.Errorf("releaseTag(%q) = %v, want %v", tag, got, want)
		}
	}
}

func TestInstallOverIsAtomicAcrossFilesystemsByCopy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "staged")
	target := filepath.Join(dir, "kanea")
	if err := os.WriteFile(src, []byte("new"), 0o755); err != nil { // #nosec G306; a binary
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil { // #nosec G306; a binary
		t.Fatal(err)
	}
	if err := installOver(src, target); err != nil {
		t.Fatalf("installOver: %v", err)
	}
	got, err := os.ReadFile(target) // #nosec G304; a test path
	if err != nil || string(got) != "new" {
		t.Fatalf("target = %q, %v; want the new binary", got, err)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("target mode = %v, want 0755", fi.Mode())
	}
	if _, err := os.Stat(target + ".next"); !os.IsNotExist(err) {
		t.Fatal("the staging file was left behind")
	}
}

// Under a root umask of 077 the staged binary is 0700 however it got there,
// and installing it as it was replaced the edge's binary with one the edge's
// user could not execute.
func TestInstallOverOpensTheBinaryUnderARestrictiveUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	dir := t.TempDir()
	src := filepath.Join(dir, "staged")
	target := filepath.Join(dir, "kanea")
	if err := os.WriteFile(src, []byte("new"), 0o755); err != nil { // #nosec G306; a binary
		t.Fatal(err)
	}
	if fi, err := os.Stat(src); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the staged binary is %v, want the 0700 a umask of 077 leaves", fi.Mode())
	}
	if err := installOver(src, target); err != nil {
		t.Fatalf("installOver: %v", err)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("target mode = %v, want 0755", fi.Mode())
	}
}

func TestSelfUpdateBaseURLComposition(t *testing.T) {
	// upgrade.repo, like the install script's KANEA_REPO: a fork upgrades
	// from itself.
	source := newReleaseSource("someone/fork")
	if want := "https://github.com/someone/fork"; source.base != want {
		t.Fatalf("base = %q, want %q", source.base, want)
	}
	// The environment variable the daemon used to read is not consulted:
	// one place to configure a node means one place.
	t.Setenv("KANEA_REPO", "another/fork")
	if got := newReleaseSource(defaultRepo).base; got != "https://github.com/"+defaultRepo {
		t.Fatalf("base = %q; KANEA_REPO must no longer reach the daemon", got)
	}
}

// --require-signature (v1.105): the two soft endings become refusals. In CI
// the release publishes no signature, and where cosign is absent the refusal
// comes even earlier; either way the required run must fail closed without
// touching the installed binary.
func TestRequireSignatureFailsClosed(t *testing.T) {
	archive := releaseArchive(t, "the new binary")
	sum := sha256.Sum256(archive)
	asset := "kanea_9.9.9_linux_amd64.tar.gz"
	source := fakeRelease(t, "v9.9.9", map[string][]byte{
		asset:           archive,
		"checksums.txt": []byte(hex.EncodeToString(sum[:]) + "  " + asset + "\n"),
		// no checksums.txt.sig / .pem
	})

	target := filepath.Join(t.TempDir(), "kanea")
	if err := os.WriteFile(target, []byte("the old binary"), 0o755); err != nil { // #nosec G306: a binary
		t.Fatal(err)
	}

	_, err := source.selfUpdate(context.Background(), "v9.9.9", asset, target, true)
	if err == nil || !strings.Contains(err.Error(), "--require-signature") {
		t.Fatalf("err = %v, want the require-signature refusal", err)
	}
	got, _ := os.ReadFile(target) // #nosec G304: a test path
	if string(got) != "the old binary" {
		t.Fatal("a refused archive still replaced the binary")
	}
}
