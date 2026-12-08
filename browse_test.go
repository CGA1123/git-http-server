package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setupBrowseRepo creates org/repo.git with a small tree on main and a
// slash-containing branch, and returns a running test server.
func setupBrowseRepo(t *testing.T) *httptest.Server {
	t.Helper()
	root := t.TempDir()
	repoPath := filepath.Join(root, "org/repo.git")
	if err := os.MkdirAll(repoPath, 0755); err != nil {
		t.Fatalf("failed to create repo dir: %v", err)
	}
	runGit(t, repoPath, "init", "--bare")
	runGit(t, repoPath, "symbolic-ref", "HEAD", "refs/heads/main")

	src := t.TempDir()
	runGit(t, src, "init")
	runGit(t, src, "config", "user.email", "test@test.com")
	runGit(t, src, "config", "user.name", "Test")
	files := map[string]string{
		"README.md":          "# Hello readme\n",
		"main.go":            "package main\n\nfunc main() {}\n",
		"src/lib/util.go":    "package lib\n// <script>alert(1)</script>\n",
		"has space/a#b?.txt": "weird name\n",
		"bin.dat":            "\x00\x01\x02binary",
		"page.html":          "<html><script>alert(1)</script></html>",
	}
	for name, content := range files {
		p := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, src, "add", ".")
	runGit(t, src, "commit", "-m", "initial")
	runGit(t, src, "push", repoPath, "HEAD:refs/heads/main")

	if err := os.WriteFile(filepath.Join(src, "feature.txt"), []byte("on feature\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "add", ".")
	runGit(t, src, "commit", "-m", "feature")
	runGit(t, src, "push", repoPath, "HEAD:refs/heads/feature/x")

	server := httptest.NewServer(setupTestHandlerWithRoot(t, root))
	t.Cleanup(server.Close)
	return server
}

func noRedirectClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func get(t *testing.T, client *http.Client, url string) (*http.Response, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func TestBrowseTree(t *testing.T) {
	server := setupBrowseRepo(t)

	resp, body := get(t, http.DefaultClient, server.URL+"/org/repo/tree/main")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	for _, want := range []string{
		`href="/org/repo/tree/main/src"`,
		`href="/org/repo/blob/main/main.go"`,
		`href="/org/repo/tree/main/has%20space"`,
		"Hello readme",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("root tree missing %q", want)
		}
	}
	// Directories are listed before files.
	if strings.Index(body, "/tree/main/src") > strings.Index(body, "/blob/main/README.md") {
		t.Errorf("expected directories before files")
	}

	resp, body = get(t, http.DefaultClient, server.URL+"/org/repo/tree/main/src/lib")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !strings.Contains(body, `href="/org/repo/blob/main/src/lib/util.go"`) {
		t.Errorf("nested tree missing util.go link")
	}
	if !strings.Contains(body, `href="/org/repo/tree/main/src"`) {
		t.Errorf("nested tree missing parent/breadcrumb link")
	}

	resp, body = get(t, http.DefaultClient, server.URL+"/org/repo/tree/main/has%20space")
	if !strings.Contains(body, `href="/org/repo/blob/main/has%20space/a%23b%3F.txt"`) {
		t.Errorf("expected escaped link for awkward filename, got status %d", resp.StatusCode)
	}
}

func TestBrowseBlob(t *testing.T) {
	server := setupBrowseRepo(t)

	resp, body := get(t, http.DefaultClient, server.URL+"/org/repo/blob/main/src/lib/util.go")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !strings.Contains(body, "package lib") || !strings.Contains(body, `id="L2"`) {
		t.Errorf("blob view missing content or line numbers")
	}
	if strings.Contains(body, "<script>alert(1)") {
		t.Errorf("file content was not escaped")
	}

	_, body = get(t, http.DefaultClient, server.URL+"/org/repo/blob/main/has%20space/a%23b%3F.txt")
	if !strings.Contains(body, "weird name") {
		t.Errorf("failed to view file with awkward name")
	}

	_, body = get(t, http.DefaultClient, server.URL+"/org/repo/blob/main/bin.dat")
	if !strings.Contains(body, "Binary file not shown") {
		t.Errorf("expected binary notice")
	}
}

func TestBrowseRefWithSlash(t *testing.T) {
	server := setupBrowseRepo(t)

	resp, body := get(t, http.DefaultClient, server.URL+"/org/repo/blob/feature/x/feature.txt")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "on feature") {
		t.Errorf("status %d, expected feature.txt from feature/x", resp.StatusCode)
	}

	resp, _ = get(t, http.DefaultClient, server.URL+"/org/repo/blob/main/feature.txt")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("feature.txt should not exist on main, got %d", resp.StatusCode)
	}
}

func TestBrowseRaw(t *testing.T) {
	server := setupBrowseRepo(t)

	resp, body := get(t, http.DefaultClient, server.URL+"/org/repo/raw/main/main.go")
	if resp.StatusCode != http.StatusOK || body != "package main\n\nfunc main() {}\n" {
		t.Errorf("unexpected raw response: %d %q", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("unexpected content type %q", ct)
	}

	resp, _ = get(t, http.DefaultClient, server.URL+"/org/repo/raw/main/page.html")
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "html") {
		t.Errorf("HTML must not be served as HTML, got %q", ct)
	}

	resp, _ = get(t, http.DefaultClient, server.URL+"/org/repo/raw/main/src")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("raw of a directory should 404, got %d", resp.StatusCode)
	}
}

func TestBrowseRedirects(t *testing.T) {
	server := setupBrowseRepo(t)
	client := noRedirectClient()

	tests := []struct {
		path, location string
	}{
		{"/org/repo/tree/", "/org/repo/tree/main"},
		{"/org/repo/tree/main/main.go", "/org/repo/blob/main/main.go"},
		{"/org/repo/blob/main/src", "/org/repo/tree/main/src"},
		{"/org/repo.git/tree/main/src", "/org/repo/tree/main/src"},
	}
	for _, tt := range tests {
		resp, _ := get(t, client, server.URL+tt.path)
		if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != tt.location {
			t.Errorf("%s: got %d -> %q, want redirect to %q", tt.path, resp.StatusCode, resp.Header.Get("Location"), tt.location)
		}
	}
}

func TestBrowseNotFound(t *testing.T) {
	server := setupBrowseRepo(t)

	for _, path := range []string{
		"/org/repo/tree/nope",
		"/org/repo/tree/main/nope",
		"/org/missing/tree/main",
		"/org/repo/tree/main/src/%2e%2e/%2e%2e",
		"/org/repo/tree/--output=x",
		"/%2e%2e/repo/tree/main",
	} {
		resp, _ := get(t, noRedirectClient(), server.URL+path)
		if resp.StatusCode == http.StatusOK {
			t.Errorf("%s: expected error status, got 200", path)
		}
	}
}

func TestRepoPageShowsFileBrowser(t *testing.T) {
	server := setupBrowseRepo(t)
	resp, body := get(t, noRedirectClient(), server.URL+"/org/repo")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	for _, want := range []string{
		`href="/org/repo/blob/main/README.md"`,
		`href="/org/repo/tree/main/src"`,
		"Hello readme",
		"git clone http://",
		"/org/repo.git",
		`href="/org/repo/commits"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("repo page missing %q", want)
		}
	}
}

func TestEmptyRepoPageShowsCloneInstructions(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "--bare", "org/empty.git")
	server := httptest.NewServer(setupTestHandlerWithRoot(t, root))
	defer server.Close()

	resp, body := get(t, noRedirectClient(), server.URL+"/org/empty")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if !strings.Contains(body, "/org/empty.git") || !strings.Contains(body, "No commits yet") {
		t.Errorf("empty repo page should show clone URL and no commits")
	}
}

func TestCommitsPage(t *testing.T) {
	server := setupBrowseRepo(t)
	resp, body := get(t, noRedirectClient(), server.URL+"/org/repo/commits")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if !strings.Contains(body, "initial") || !strings.Contains(body, `href="/org/repo/commit/`) {
		t.Errorf("commits page should list commits with links")
	}
	// Only the default branch's history is listed.
	if strings.Contains(body, ">feature<") {
		t.Errorf("commits page should not include commits from other branches")
	}

	resp, _ = get(t, noRedirectClient(), server.URL+"/org/repo.git/commits")
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/org/repo/commits" {
		t.Errorf("expected .git redirect, got %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	resp, _ = get(t, noRedirectClient(), server.URL+"/org/missing/commits")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 for missing repo, got %d", resp.StatusCode)
	}
}
