package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestZeroDependencyGoModInvariant(t *testing.T) {
	modBytes, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	if strings.Contains(string(modBytes), "require") {
		t.Fatalf("go.mod must remain 100%% pure Go stdlib with zero require directives:\n%s", string(modBytes))
	}
	if _, err := os.Stat("go.sum"); err == nil {
		t.Fatal("go.sum must not exist in zero-dependency pure Go stdlib repository")
	}
}

func TestLogFormatAfterDirectory(t *testing.T) {
	for _, flag := range []string{"-log-format", "--log-format"} {
		got := reorderArgsForStdlibFlag([]string{"dist", flag, "json", "-spa"})
		want := []string{flag, "json", "-spa", "dist"}
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestJSONAccessLog(t *testing.T) {
	var out bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&out)
	root := t.TempDir()
	writeTestFile(t, root, "assets/app.js", "original")
	writeTestFile(t, root, "assets/app.js.br", "sidecar")
	rt, err := NewServerRuntime(Config{
		RootDir:           root,
		EnableCompression: true,
		LogFormat:         "json",
		RewriteSpecs:      []string{"^/ready$=/healthz"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	for _, tc := range []struct{ method, target, path, note string }{
		{"GET", "/assets/app.js?v=2", "/assets/app.js", "br-sidecar"},
		{"HEAD", "/ready", "/ready", "rewrite:/healthz,healthz"},
		{"GET", "/missing", "/missing", ""},
	} {
		out.Reset()
		req := httptest.NewRequest(tc.method, tc.target, nil)
		req.Header.Set("Accept-Encoding", "br")
		rec := httptest.NewRecorder()
		rt.Handler.ServeHTTP(rec, req)
		var entry struct {
			TS                 time.Time
			Method, Path, Note string
			Status, Bytes      int
			DurationUS         *int64 `json:"duration_us"`
		}
		if err := json.Unmarshal(out.Bytes(), &entry); err != nil || bytes.Count(out.Bytes(), []byte("\n")) != 1 {
			t.Fatalf("want one JSON line, got %q (%v)", out.String(), err)
		}
		if entry.TS.IsZero() || entry.Method != tc.method || entry.Path != tc.path || entry.Note != tc.note ||
			entry.Status != rec.Code || entry.Bytes != rec.Body.Len() || entry.DurationUS == nil || *entry.DurationUS < 0 {
			t.Errorf("%s %s: unexpected log %s", tc.method, tc.target, out.String())
		}
	}
}

func TestAccessLogFormats(t *testing.T) {
	var out bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&out)
	root := t.TempDir()
	for _, tc := range []struct {
		format string
		quiet  bool
	}{{"", false}, {"text", false}, {"text", true}, {"json", true}} {
		out.Reset()
		rt, err := NewServerRuntime(Config{RootDir: root, LogFormat: tc.format, Quiet: tc.quiet})
		if err != nil {
			t.Fatal(err)
		}
		rt.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
		rt.Close()
		if tc.quiet {
			if out.Len() != 0 {
				t.Errorf("quiet mode with %q logged %q", tc.format, out.String())
			}
		} else if !strings.Contains(out.String(), "GET 200 /healthz (3 B) [healthz]") {
			t.Errorf("log format %q: got %q", tc.format, out.String())
		}
	}
	if rt, err := NewServerRuntime(Config{RootDir: root, LogFormat: "xml"}); err == nil {
		rt.Close()
		t.Fatal("accepted an unknown log format")
	}
}

func TestStaticVsSPAModeAndDirListing(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "index.html", "<h1>Home</h1>")
	writeTestFile(t, root, "assets/bundle.js", strings.Repeat("console.log('hi');\n", 100))
	writeTestFile(t, root, "docs/guide.txt", "Hello guide")

	strictH, err := NewHandler(Config{
		RootDir:           root,
		SPAMode:           false,
		DirListing:        false,
		EnableCompression: true,
		Quiet:             true,
		ImmutablePrefixes: []string{"/assets/"},
	})
	if err != nil {
		t.Fatal(err)
	}

	rec404 := httptest.NewRecorder()
	strictH.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/dashboard/settings", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("strict mode unknown route = %d, want 404", rec404.Code)
	}

	spaH, err := NewHandler(Config{
		RootDir:           root,
		SPAMode:           true,
		DirListing:        true,
		EnableCompression: true,
		Quiet:             true,
		ImmutablePrefixes: []string{"/assets/"},
	})
	if err != nil {
		t.Fatal(err)
	}

	recSPA := httptest.NewRecorder()
	spaH.ServeHTTP(recSPA, httptest.NewRequest(http.MethodGet, "/dashboard/settings", nil))
	if recSPA.Code != http.StatusOK || !strings.Contains(recSPA.Body.String(), "<h1>Home</h1>") {
		t.Fatalf("SPA fallback failed: code=%d body=%q", recSPA.Code, recSPA.Body.String())
	}

	// Missing hashed chunk under /assets/* MUST return strict 404 even in SPA mode!
	recMissingChunk := httptest.NewRecorder()
	spaH.ServeHTTP(recMissingChunk, httptest.NewRequest(http.MethodGet, "/assets/rotated-old.js", nil))
	if recMissingChunk.Code != http.StatusNotFound {
		t.Fatalf("missing /assets/* chunk returned %d in SPA mode, want strict 404", recMissingChunk.Code)
	}

	recList := httptest.NewRecorder()
	spaH.ServeHTTP(recList, httptest.NewRequest(http.MethodGet, "/docs/", nil))
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), "guide.txt") {
		t.Fatalf("dir listing failed: code=%d body=%q", recList.Code, recList.Body.String())
	}
}

func TestBrotliZstdAndGzipSidecarNegotiationAndLiveGzip(t *testing.T) {
	root := t.TempDir()
	payload := strings.Repeat("export const engine = 'zerven-zero-deps';\n", 100)
	writeTestFile(t, root, "assets/app.js", payload)

	rt, err := NewServerRuntime(Config{
		RootDir:           root,
		EnableCompression: true,
		Quiet:             true,
		ImmutablePrefixes: []string{"/assets/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// 1. Live stdlib gzip works before any sidecars exist
	reqLive := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	reqLive.Header.Set("Accept-Encoding", "br, gzip")
	recLive := httptest.NewRecorder()
	rt.Handler.ServeHTTP(recLive, reqLive)
	if recLive.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("live fallback Content-Encoding=%q, want gzip", recLive.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(recLive.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	decoded, _ := io.ReadAll(gr)
	_ = gr.Close()
	if string(decoded) != payload {
		t.Fatal("live gzip decoded payload mismatch")
	}

	// 2. Write .gz, .br, and .zst sidecars and verify quality-weighted negotiation (`br > zstd > gzip`)
	if _, err := PrecompressTree(root); err != nil {
		t.Fatalf("PrecompressTree: %v", err)
	}
	writeTestFile(t, root, "assets/app.js.br", "BROTLI_SIDECAR")
	writeTestFile(t, root, "assets/app.js.zst", "ZSTD_SIDECAR")

	reqBr := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	reqBr.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	recBr := httptest.NewRecorder()
	rt.Handler.ServeHTTP(recBr, reqBr)
	if recBr.Header().Get("Content-Encoding") != "br" || recBr.Body.String() != "BROTLI_SIDECAR" {
		t.Fatalf("expected br sidecar, got enc=%q body=%q", recBr.Header().Get("Content-Encoding"), recBr.Body.String())
	}

	reqZst := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	reqZst.Header.Set("Accept-Encoding", "zstd;q=1.0, br;q=0.8")
	recZst := httptest.NewRecorder()
	rt.Handler.ServeHTTP(recZst, reqZst)
	if recZst.Header().Get("Content-Encoding") != "zstd" || recZst.Body.String() != "ZSTD_SIDECAR" {
		t.Fatalf("expected zstd sidecar, got enc=%q body=%q", recZst.Header().Get("Content-Encoding"), recZst.Body.String())
	}

	for _, ext := range []string{".gz", ".br", ".zst"} {
		rec := httptest.NewRecorder()
		rt.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js"+ext, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("direct sidecar %s returned %d, want 404", ext, rec.Code)
		}
	}
}

func TestPerIPRateLimiter(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "index.html", "ok")

	rt, err := NewServerRuntime(Config{
		RootDir:    root,
		RatePerSec: 2,
		RateBurst:  3,
		TrustProxy: true,
		Quiet:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	for i := 1; i <= 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.10")
		rec := httptest.NewRecorder()
		rt.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("burst request %d returned %d, want 200", i, rec.Code)
		}
	}

	reqBlocked := httptest.NewRequest(http.MethodGet, "/", nil)
	reqBlocked.Header.Set("X-Forwarded-For", "203.0.113.10")
	recBlocked := httptest.NewRecorder()
	rt.Handler.ServeHTTP(recBlocked, reqBlocked)
	if recBlocked.Code != http.StatusTooManyRequests || recBlocked.Header().Get("Retry-After") == "" {
		t.Fatalf("4th request = %d Retry-After=%q, want 429", recBlocked.Code, recBlocked.Header().Get("Retry-After"))
	}
}

func TestRegexRewritesAndRedirects(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "docs/v2/intro.txt", "Welcome to zerven docs")

	rt, err := NewServerRuntime(Config{
		RootDir: root,
		Quiet:   true,
		RewriteSpecs: []string{
			`^/v1/guides/([a-z0-9-]+)$=/docs/v2/$1.txt`,
			`^/legacy/(.*)$=/modern/$1:301`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	recInt := httptest.NewRecorder()
	rt.Handler.ServeHTTP(recInt, httptest.NewRequest(http.MethodGet, "/v1/guides/intro", nil))
	if recInt.Code != http.StatusOK || !strings.Contains(recInt.Body.String(), "Welcome to zerven docs") {
		t.Fatalf("internal regex rewrite = %d body=%q", recInt.Code, recInt.Body.String())
	}

	rec301 := httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec301, httptest.NewRequest(http.MethodGet, "/legacy/pricing?plan=pro", nil))
	if rec301.Code != http.StatusMovedPermanently || rec301.Header().Get("Location") != "/modern/pricing?plan=pro" {
		t.Fatalf("301 regex redirect = %d loc=%q", rec301.Code, rec301.Header().Get("Location"))
	}
}

func TestMultiBackendLoadBalancerFailoverAndHealthRecovery(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "index.html", "shell")

	var b1Healthy atomic.Bool
	b1Healthy.Store(true)

	b1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if b1Healthy.Load() {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "backend-1")
	}))
	defer b1.Close()

	b2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.WriteString(w, "backend-2")
	}))
	defer b2.Close()

	deadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadServer.URL
	deadServer.Close()

	rt, err := NewServerRuntime(Config{
		RootDir:          root,
		Quiet:            true,
		ProxyRules:       []string{"/api/=" + b1.URL + "," + b2.URL, "/failover/=" + deadURL + "," + b2.URL},
		LBStrategy:       "round-robin",
		LBHealthPath:     "/healthz",
		LBHealthInterval: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	seen := map[string]int{}
	for i := 0; i < 4; i++ {
		rec := httptest.NewRecorder()
		rt.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/items", nil))
		if rec.Header().Get("X-Upstream-Backend") != "" {
			t.Fatal("X-Upstream-Backend must NOT leak internal upstream URLs when DebugHeaders is false")
		}
		seen[rec.Body.String()]++
	}
	if seen["backend-1"] != 2 || seen["backend-2"] != 2 {
		t.Fatalf("expected 2/2 round-robin split, got %v", seen)
	}

	recFailover := httptest.NewRecorder()
	rt.Handler.ServeHTTP(recFailover, httptest.NewRequest(http.MethodGet, "/failover/ping", nil))
	if recFailover.Code != http.StatusOK || recFailover.Body.String() != "backend-2" {
		t.Fatalf("passive dial failover = %d body=%q", recFailover.Code, recFailover.Body.String())
	}

	b1Healthy.Store(false)
	time.Sleep(120 * time.Millisecond)
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		rt.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/items", nil))
		if rec.Body.String() != "backend-2" {
			t.Fatalf("expected traffic routed away from unhealthy b1, got %q", rec.Body.String())
		}
	}
}

func TestInMemoryRuntimeEnvInjectionCSPEndpointAndSelfProbe(t *testing.T) {
	root := t.TempDir()
	origHTML := "<!doctype html><html><head><title>App</title></head><body><div id=\"root\"></div></body></html>"
	writeTestFile(t, root, "index.html", origHTML)

	rt, err := NewServerRuntime(Config{
		RootDir:           root,
		SPAMode:           true,
		EnableCompression: true,
		Quiet:             true,
		ImmutablePrefixes: []string{"/assets/"},
		EnvPrefix:         "PUBLIC_,VITE_PUBLIC_",
		EnvGlobal:         "__ENV__",
		Environ: []string{
			"PUBLIC_API_URL=https://api.prod.example.com",
			"VITE_PUBLIC_XSS=</script><script>alert(1)</script>",
			"DATABASE_SECRET_URL=postgres://secret-must-never-leak",
		},
	})
	if err != nil {
		t.Fatalf("NewServerRuntime: %v", err)
	}
	defer rt.Close()

	srv := httptest.NewServer(rt.Handler)
	defer srv.Close()

	// 1. Self-healthcheck `-probe` succeeds against live `/healthz` and fails against `/missing`
	if err := RunHealthProbe(srv.URL+"/healthz", 2*time.Second); err != nil {
		t.Fatalf("RunHealthProbe(/healthz) failed: %v", err)
	}
	if err := RunHealthProbe(srv.URL+"/assets/nonexistent-404.js", 2*time.Second); err == nil {
		t.Fatal("RunHealthProbe expected error on 404 endpoint")
	}

	// 2. Root `/` serves RAM-injected HTML while disk file stays untouched
	recRoot := httptest.NewRecorder()
	rt.Handler.ServeHTTP(recRoot, httptest.NewRequest(http.MethodGet, "/", nil))
	body := recRoot.Body.String()
	if !strings.Contains(body, "window.__ENV__=Object.freeze(") || !strings.Contains(body, "https://api.prod.example.com") {
		t.Fatalf("missing injected env in HTML: %s", body)
	}
	if strings.Contains(body, "DATABASE_SECRET_URL") || strings.Contains(body, "</script><script>alert(1)") {
		t.Fatal("secret or unescaped XSS tag leaked into HTML!")
	}
	diskBytes, _ := os.ReadFile(filepath.Join(root, "index.html"))
	if string(diskBytes) != origHTML {
		t.Fatal("runtime env injection mutated disk file!")
	}

	// 3. CSP-safe `/__env.js` endpoint serves freeze script with Cache-Control: no-store
	recJS := httptest.NewRecorder()
	rt.Handler.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, "/__env.js", nil))
	if recJS.Code != http.StatusOK || recJS.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("/__env.js code=%d cc=%q", recJS.Code, recJS.Header().Get("Cache-Control"))
	}
}
