package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/dev"
)

// lockedBuffer is a bytes.Buffer safe for the dev goroutines that log to it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// devTestServer is a running `huan dev` on a minimal site.
type devTestServer struct {
	gate    *dev.Gate
	liveDir string
	baseURL string
	client  *http.Client
}

// freeTCPPort returns a loopback port that was free a moment ago.
func freeTCPPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

// startDevServer runs the real dev command on site until the test ends.
// extraArgs are appended to the dev flags.
func startDevServer(t *testing.T, site string, extraArgs ...string) *devTestServer {
	t.Helper()
	snapshotTestEnv(t)
	port := freeTCPPort(t)

	type started struct {
		gate    *dev.Gate
		liveDir string
	}
	startedCh := make(chan started, 1)
	oldHook, oldSource := devStartHook, sourceDir
	devStartHook = func(g *dev.Gate, dir string) { startedCh <- started{g, dir} }
	sourceDir = site

	cmd := newDevCmd()
	if err := cmd.ParseFlags(append([]string{"--port", port, "--debounce", "50ms"}, extraArgs...)); err != nil {
		t.Fatal(err)
	}
	var out, errOut lockedBuffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	ctx, cancel := context.WithCancel(context.Background())
	cmd.SetContext(ctx)
	errCh := make(chan error, 1)
	go func() { errCh <- runDev(cmd, nil) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("dev returned %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("dev did not stop")
		}
		devStartHook, sourceDir = oldHook, oldSource
		if t.Failed() {
			t.Logf("dev stdout:\n%s\ndev stderr:\n%s", out.String(), errOut.String())
		}
	})

	var s started
	select {
	case s = <-startedCh:
	case err := <-errCh:
		errCh <- err // for the cleanup
		t.Fatalf("dev exited during startup: %v\nstderr:\n%s", err, errOut.String())
	case <-time.After(60 * time.Second):
		t.Fatal("dev startup build did not finish")
	}
	srv := &devTestServer{
		gate:    s.gate,
		liveDir: s.liveDir,
		baseURL: "http://127.0.0.1:" + port,
		client:  &http.Client{Timeout: 60 * time.Second},
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := srv.client.Get(srv.baseURL + "/posts/beta/")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return srv
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("dev server not serving: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// get fetches path and returns the status and body.
func (s *devTestServer) get(t *testing.T, path string) (int, string) {
	t.Helper()
	resp, err := s.client.Get(s.baseURL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp.StatusCode, string(body)
}

// edit writes a site file and waits until the watcher has closed the gate
// for it, so the next request must see the rebuild of this edit.
func (s *devTestServer) edit(t *testing.T, site, name, data string) {
	t.Helper()
	before := s.gate.Generation()
	writeSnapshotSiteFile(t, site, name, data)
	deadline := time.Now().Add(10 * time.Second)
	for s.gate.Generation() == before {
		if time.Now().After(deadline) {
			t.Fatalf("watcher did not report the edit of %s", name)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDevRebuildInPlaceServesLatest(t *testing.T) {
	site := writeSnapshotSite(t, "")
	srv := startDevServer(t, site)

	betaPath := filepath.Join(srv.liveDir, "posts", "beta", "index.html")
	betaBefore, err := os.Stat(betaPath)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := srv.get(t, "/posts/alpha/"); code != http.StatusOK || !strings.Contains(body, "Alpha body.") {
		t.Fatalf("before edit: %d %q", code, body)
	}

	srv.edit(t, site, "content/posts/alpha.md", "---\ntitle: \"Alpha\"\ndate: 2026-07-01T00:00:00Z\n---\nAlpha edited marker.\n")
	code, body := srv.get(t, "/posts/alpha/")
	if code != http.StatusOK || !strings.Contains(body, "Alpha edited marker.") {
		t.Fatalf("right after the edit: %d %q, want the new body", code, body)
	}

	betaAfter, err := os.Stat(betaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(betaBefore, betaAfter) {
		t.Fatal("unchanged page was replaced: the rebuild swapped directories instead of updating in place")
	}
	if _, err := os.Stat(srv.liveDir + ".next"); !os.IsNotExist(err) {
		t.Fatalf("in-place rebuild left %s.next (err=%v)", srv.liveDir, err)
	}
}

// With --noSnapshot dev keeps its old path: every rebuild builds a fresh
// directory and swaps it in, still under the gate.
func TestDevNoSnapshotSwapsEveryRebuild(t *testing.T) {
	site := writeSnapshotSite(t, "")
	srv := startDevServer(t, site, "--noSnapshot")

	betaPath := filepath.Join(srv.liveDir, "posts", "beta", "index.html")
	betaBefore, err := os.Stat(betaPath)
	if err != nil {
		t.Fatal(err)
	}
	srv.edit(t, site, "content/posts/alpha.md", "---\ntitle: \"Alpha\"\ndate: 2026-07-01T00:00:00Z\n---\nAlpha swapped marker.\n")
	code, body := srv.get(t, "/posts/alpha/")
	if code != http.StatusOK || !strings.Contains(body, "Alpha swapped marker.") {
		t.Fatalf("right after the edit: %d %q, want the new body", code, body)
	}
	betaAfter, err := os.Stat(betaPath)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(betaBefore, betaAfter) {
		t.Fatal("unchanged page kept its file: the rebuild ran in place although --noSnapshot was set")
	}
	if _, err := os.Stat(filepath.Join(site, ".huan")); !os.IsNotExist(err) {
		t.Fatalf("dev --noSnapshot created .huan (err=%v)", err)
	}
}

func TestDevRebuildFailureServes503ThenRecovers(t *testing.T) {
	site := writeSnapshotSite(t, "")
	srv := startDevServer(t, site)
	const single = "layouts/_default/single.html"

	srv.edit(t, site, single, "<!DOCTYPE html><html><head><title>{{ .Title </title></head><body></body></html>\n")
	code, body := srv.get(t, "/posts/alpha/")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "rebuild failed") {
		t.Fatalf("broken template: %d %q, want 503 with the rebuild error", code, body)
	}

	srv.edit(t, site, single, "<!DOCTYPE html><html><head><title>{{ .Title }}</title></head>\n"+
		"<body><article><h1>{{ .Title }} fixed marker</h1><div class=\"body\">{{ .Content }}</div></article></body></html>\n")
	code, body = srv.get(t, "/posts/alpha/")
	if code != http.StatusOK || !strings.Contains(body, "Alpha fixed marker") || !strings.Contains(body, "Alpha body.") {
		t.Fatalf("fixed template: %d %q, want 200 with the new layout", code, body)
	}
}

func TestDevRebuildPanicIsAFailedRebuild(t *testing.T) {
	live := t.TempDir()
	var errOut lockedBuffer
	cmd := newDevCmd()
	cmd.SetErr(&errOut)
	r := &devRebuilder{
		cmd:      cmd,
		liveDir:  live,
		nextDir:  live + ".next",
		swapper:  &build.BuildDirSwapper{},
		runBuild: func(build.Options) error { panic("boom") },
		prev:     &snapshot.Snapshot{},
	}
	t.Cleanup(func() { _ = os.RemoveAll(r.nextDir) })

	// reg is nil, so the rebuild has no session and takes the full path.
	err := r.safeRebuild(build.Options{})
	if err == nil || !strings.Contains(err.Error(), "rebuild panicked: boom") {
		t.Fatalf("safeRebuild = %v, want the panic as an error", err)
	}
	if r.prev != nil {
		t.Fatal("prev kept after a panicked rebuild")
	}
	if _, err := os.Stat(r.nextDir); !os.IsNotExist(err) {
		t.Fatalf("nextDir left behind (err=%v)", err)
	}
	if !strings.Contains(errOut.String(), "rebuild panic: boom") {
		t.Fatalf("panic not logged: %q", errOut.String())
	}

	// With a session, the panic finishes it with an error: nothing is saved
	// and a later Finish(nil) cannot save either.
	session := snapshot.Open(snapshot.SessionOptions{
		PublishDir: live,
		Header:     snapshot.Header{Format: snapshot.FormatVersion},
	})
	if err := r.buildInto(build.Options{}, live, session); err == nil {
		t.Fatal("buildInto returned nil for a panicking build")
	}
	if err := session.Finish(nil); err != nil {
		t.Fatalf("second Finish: %v", err)
	}
	if session.Result() != nil {
		t.Fatal("session saved a result: the panicked build did not finish it")
	}
	if r.prev != nil {
		t.Fatal("prev set after a panicked build")
	}
}
