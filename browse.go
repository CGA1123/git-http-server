package main

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// maxRenderSize is the largest blob rendered inline in the blob view.
// Larger files can still be fetched via the raw endpoint.
const maxRenderSize = 1 << 20

var errNotFound = errors.New("not found")

// treeEntry is a single entry in a directory listing.
type treeEntry struct {
	Name   string
	Type   string // "tree", "blob" or "commit" (submodule)
	Size   string
	Href   string
	IsDir  bool
	IsLink bool
}

// crumb is one segment of the breadcrumb trail for a path.
type crumb struct {
	Name string
	Href string
}

type browseInfo struct {
	FullPath string
	RepoHref string
	RootHref string
	Ref      string
	Commit   string
	Path     string
	Crumbs   []crumb
}

type treePageData struct {
	browseInfo
	ParentHref string
	Entries    []treeEntry
	Readme     *blobView
	// Repo is set when the tree is rendered as the repository's home page,
	// adding the clone URL and a link to the commit history.
	Repo *repoInfo
}

type blobView struct {
	Name     string
	Size     int64
	RawHref  string
	Lines    []string
	Binary   bool
	Image    bool
	TooLarge bool
}

type blobPageData struct {
	browseInfo
	Blob blobView
}

// browseTarget is a parsed /{namespace}/{repo}/{tree,blob,raw}/{ref}/{path...} request.
type browseTarget struct {
	namespace string
	name      string
	repoPath  string
	ref       string // the ref as written in the URL, e.g. "main" or "feature/x"
	commit    string // the full commit hash ref resolved to
	path      string // path within the tree, "" for the root
}

// object returns the git object name for the target, e.g. "<sha>:dir/file".
func (t *browseTarget) object() string {
	return t.commit + ":" + t.path
}

func (h *gitHTTPHandler) handleTree(w http.ResponseWriter, r *http.Request) {
	t, ok := h.parseBrowseRequest(w, r, "tree")
	if !ok {
		return
	}

	objType, err := gitObjectType(t.repoPath, t.object())
	if err != nil {
		http.Error(w, "path not found", http.StatusNotFound)
		return
	}
	if objType == "blob" {
		http.Redirect(w, r, browseHref(t.namespace, t.name, "blob", t.ref, t.path), http.StatusFound)
		return
	}
	if objType != "tree" {
		http.Error(w, "path not found", http.StatusNotFound)
		return
	}

	renderTree(w, t, nil)
}

// renderTree writes the directory listing for t. When repo is non-nil the
// page is the repository home page and also shows the clone URL and a link
// to the commit history.
func renderTree(w http.ResponseWriter, t *browseTarget, repo *repoInfo) {
	entries, err := listTree(t)
	if err != nil {
		log.Printf("ls-tree failed: %v", err)
		http.Error(w, "failed to list tree", http.StatusInternalServerError)
		return
	}

	data := treePageData{browseInfo: newBrowseInfo(t), Entries: entries, Repo: repo}
	if t.path != "" {
		data.ParentHref = browseHref(t.namespace, t.name, "tree", t.ref, parentPath(t.path))
	}
	data.Readme = findReadme(t, entries)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := treeTemplate.Execute(w, data); err != nil {
		log.Printf("template error: %v", err)
	}
}

func (h *gitHTTPHandler) handleBlob(w http.ResponseWriter, r *http.Request) {
	t, ok := h.parseBrowseRequest(w, r, "blob")
	if !ok {
		return
	}

	objType, err := gitObjectType(t.repoPath, t.object())
	if err != nil {
		http.Error(w, "path not found", http.StatusNotFound)
		return
	}
	if objType == "tree" {
		http.Redirect(w, r, browseHref(t.namespace, t.name, "tree", t.ref, t.path), http.StatusFound)
		return
	}
	if objType != "blob" {
		http.Error(w, "path not found", http.StatusNotFound)
		return
	}

	blob, err := loadBlob(t, t.path)
	if err != nil {
		log.Printf("failed to read blob: %v", err)
		http.Error(w, "failed to read file", http.StatusInternalServerError)
		return
	}

	data := blobPageData{browseInfo: newBrowseInfo(t), Blob: *blob}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := blobTemplate.Execute(w, data); err != nil {
		log.Printf("template error: %v", err)
	}
}

func (h *gitHTTPHandler) handleRaw(w http.ResponseWriter, r *http.Request) {
	t, ok := h.parseBrowseRequest(w, r, "raw")
	if !ok {
		return
	}

	if objType, err := gitObjectType(t.repoPath, t.object()); err != nil || objType != "blob" {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	content, err := exec.Command("git", "-C", t.repoPath, "cat-file", "blob", t.object()).Output()
	if err != nil {
		http.Error(w, "failed to read file", http.StatusInternalServerError)
		return
	}

	// Never serve repository content as HTML/JS: it would run with this
	// server's origin. Only text, images and opaque bytes are served.
	contentType := "application/octet-stream"
	switch detected := http.DetectContentType(content); {
	case strings.HasPrefix(detected, "image/"):
		contentType = detected
	case !isBinary(content):
		contentType = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.Write(content)
}

// parseBrowseRequest validates the repository and resolves the ref/path
// portion of the URL. It writes an error response and returns false on failure.
func (h *gitHTTPHandler) parseBrowseRequest(w http.ResponseWriter, r *http.Request, kind string) (*browseTarget, bool) {
	namespace := r.PathValue("namespace")
	name := r.PathValue("repo")
	rest := r.PathValue("rest")

	if strings.HasSuffix(name, ".git") {
		target := "/" + url.PathEscape(namespace) + "/" + url.PathEscape(strings.TrimSuffix(name, ".git")) + "/" + kind + "/" + escapePath(rest)
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return nil, false
	}

	repoPath, err := h.repoDir(namespace, name)
	if err != nil {
		http.Error(w, "repository not found", http.StatusNotFound)
		return nil, false
	}

	rest = strings.Trim(rest, "/")
	if rest == "" {
		ref, err := defaultBranch(repoPath)
		if err != nil {
			http.Error(w, "repository is empty", http.StatusNotFound)
			return nil, false
		}
		http.Redirect(w, r, browseHref(namespace, name, kind, ref, ""), http.StatusFound)
		return nil, false
	}

	ref, commit, path, err := resolveRefAndPath(repoPath, rest)
	if err != nil {
		http.Error(w, "ref or path not found", http.StatusNotFound)
		return nil, false
	}

	return &browseTarget{
		namespace: namespace,
		name:      name,
		repoPath:  repoPath,
		ref:       ref,
		commit:    commit,
		path:      path,
	}, true
}

// repoDir returns the on-disk path of a repository, ensuring it exists and
// lives inside the root directory.
func (h *gitHTTPHandler) repoDir(namespace, name string) (string, error) {
	for _, part := range []string{namespace, name} {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `/\`) {
			return "", errNotFound
		}
	}
	p := filepath.Join(h.rootDir, namespace, name+".git")
	if !strings.HasPrefix(p, h.rootDir+string(filepath.Separator)) {
		return "", errNotFound
	}
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		return "", errNotFound
	}
	return p, nil
}

// resolveRefAndPath splits "<ref>/<path>" into its ref and path. Refs may
// contain slashes (e.g. "feature/foo"), so successively longer prefixes are
// tried until one resolves to a commit.
func resolveRefAndPath(repoPath, rest string) (ref, commit, path string, err error) {
	segments := strings.Split(rest, "/")
	for i := 1; i <= len(segments); i++ {
		candidate := strings.Join(segments[:i], "/")
		if candidate == "" || strings.HasPrefix(candidate, "-") {
			continue
		}
		out, err := exec.Command("git", "-C", repoPath, "rev-parse", "--verify", "--quiet", "--end-of-options", candidate+"^{commit}").Output()
		if err != nil {
			continue
		}
		path, err := cleanTreePath(strings.Join(segments[i:], "/"))
		if err != nil {
			return "", "", "", err
		}
		return candidate, strings.TrimSpace(string(out)), path, nil
	}
	return "", "", "", errNotFound
}

// cleanTreePath normalises a path within a tree, rejecting anything that
// could be interpreted relative to the current directory by git.
func cleanTreePath(p string) (string, error) {
	var parts []string
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "":
			continue
		case ".", "..":
			return "", errNotFound
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, "/"), nil
}

func defaultBranch(repoPath string) (string, error) {
	// Only return HEAD's branch if it actually points at a commit.
	if err := exec.Command("git", "-C", repoPath, "rev-parse", "--verify", "--quiet", "HEAD^{commit}").Run(); err != nil {
		return "", errNotFound
	}
	out, err := exec.Command("git", "-C", repoPath, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil {
		return "HEAD", nil // detached HEAD
	}
	return strings.TrimSpace(string(out)), nil
}

func gitObjectType(repoPath, object string) (string, error) {
	out, err := exec.Command("git", "-C", repoPath, "cat-file", "-t", object).Output()
	if err != nil {
		return "", errNotFound
	}
	return strings.TrimSpace(string(out)), nil
}

func listTree(t *browseTarget) ([]treeEntry, error) {
	out, err := exec.Command("git", "-C", t.repoPath, "ls-tree", "-z", "-l", t.object()).Output()
	if err != nil {
		return nil, err
	}

	var entries []treeEntry
	for _, record := range strings.Split(string(out), "\x00") {
		if record == "" {
			continue
		}
		// Format: <mode> SP <type> SP <object> SP+ <size> TAB <name>
		meta, name, ok := strings.Cut(record, "\t")
		if !ok {
			return nil, fmt.Errorf("unexpected ls-tree output: %q", record)
		}
		fields := strings.Fields(meta)
		if len(fields) != 4 {
			return nil, fmt.Errorf("unexpected ls-tree output: %q", record)
		}
		mode, typ, size := fields[0], fields[1], fields[3]

		entryPath := name
		if t.path != "" {
			entryPath = t.path + "/" + name
		}

		e := treeEntry{Name: name, Type: typ, IsLink: mode == "120000"}
		switch typ {
		case "tree":
			e.IsDir = true
			e.Href = browseHref(t.namespace, t.name, "tree", t.ref, entryPath)
		case "blob":
			e.Href = browseHref(t.namespace, t.name, "blob", t.ref, entryPath)
			if n, err := strconv.ParseInt(size, 10, 64); err == nil {
				e.Size = formatSize(n)
			}
		}
		entries = append(entries, e)
	}

	// Directories first, then files; git already sorts by name.
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].IsDir && !entries[j].IsDir
	})
	return entries, nil
}

func loadBlob(t *browseTarget, path string) (*blobView, error) {
	object := t.commit + ":" + path
	sizeOut, err := exec.Command("git", "-C", t.repoPath, "cat-file", "-s", object).Output()
	if err != nil {
		return nil, err
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(sizeOut)), 10, 64)
	if err != nil {
		return nil, err
	}

	b := &blobView{
		Name:    path[strings.LastIndex(path, "/")+1:],
		Size:    size,
		RawHref: browseHref(t.namespace, t.name, "raw", t.ref, path),
	}
	if size > maxRenderSize {
		b.TooLarge = true
		return b, nil
	}

	content, err := exec.Command("git", "-C", t.repoPath, "cat-file", "blob", object).Output()
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(http.DetectContentType(content), "image/") {
		b.Image = true
		return b, nil
	}
	if isBinary(content) {
		b.Binary = true
		return b, nil
	}

	text := strings.TrimSuffix(string(content), "\n")
	if text != "" {
		b.Lines = strings.Split(text, "\n")
	}
	return b, nil
}

// findReadme loads a README from the listed directory, if there is one.
func findReadme(t *browseTarget, entries []treeEntry) *blobView {
	for _, e := range entries {
		if e.Type != "blob" || e.IsLink {
			continue
		}
		base := strings.ToLower(e.Name)
		if base != "readme" && !strings.HasPrefix(base, "readme.") {
			continue
		}
		p := e.Name
		if t.path != "" {
			p = t.path + "/" + e.Name
		}
		b, err := loadBlob(t, p)
		if err != nil || b.Binary || b.Image || b.TooLarge {
			return nil
		}
		return b
	}
	return nil
}

func newBrowseInfo(t *browseTarget) browseInfo {
	info := browseInfo{
		FullPath: t.namespace + "/" + t.name,
		RepoHref: "/" + url.PathEscape(t.namespace) + "/" + url.PathEscape(t.name),
		RootHref: browseHref(t.namespace, t.name, "tree", t.ref, ""),
		Ref:      t.ref,
		Commit:   t.commit,
		Path:     t.path,
	}
	if t.path != "" {
		segments := strings.Split(t.path, "/")
		for i, seg := range segments {
			info.Crumbs = append(info.Crumbs, crumb{
				Name: seg,
				Href: browseHref(t.namespace, t.name, "tree", t.ref, strings.Join(segments[:i+1], "/")),
			})
		}
	}
	return info
}

// browseHref builds an escaped URL such as /ns/repo/tree/main/dir/file.
func browseHref(namespace, name, kind, ref, path string) string {
	href := "/" + url.PathEscape(namespace) + "/" + url.PathEscape(name) + "/" + kind + "/" + escapePath(ref)
	if path != "" {
		href += "/" + escapePath(path)
	}
	return href
}

func escapePath(p string) string {
	segments := strings.Split(p, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

func parentPath(p string) string {
	if i := strings.LastIndex(p, "/"); i != -1 {
		return p[:i]
	}
	return ""
}

func isBinary(content []byte) bool {
	n := len(content)
	if n > 8000 {
		n = 8000
	}
	return bytes.IndexByte(content[:n], 0) != -1
}

func formatSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

const browseStyles = `
        body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; max-width: 1000px; margin: 50px auto; padding: 0 20px; }
        a { color: #0366d6; text-decoration: none; }
        a:hover { text-decoration: underline; }
        h1 { border-bottom: 1px solid #eee; padding-bottom: 10px; font-size: 1.4em; word-break: break-all; }
        .breadcrumb { margin-bottom: 20px; }
        .ref { font-family: ui-monospace, SFMono-Regular, "SF Mono", Menlo, monospace; background: #f6f8fa; border: 1px solid #e1e4e8; padding: 2px 8px; border-radius: 4px; font-size: 0.85em; }
        .ref-bar { display: flex; align-items: center; gap: 10px; margin-bottom: 15px; color: #555; font-size: 0.9em; }
        .box { border: 1px solid #e1e4e8; border-radius: 6px; overflow: hidden; }
        .box-header { background: #f6f8fa; padding: 10px 15px; border-bottom: 1px solid #e1e4e8; display: flex; justify-content: space-between; align-items: center; font-size: 0.9em; }
        .files { width: 100%; border-collapse: collapse; }
        .files td { padding: 8px 15px; border-top: 1px solid #f0f0f0; }
        .files tr:first-child td { border-top: none; }
        .files tr:hover { background: #f8f9fa; }
        .files .icon { width: 20px; padding-right: 0; color: #6a737d; }
        .files .size { text-align: right; color: #6a737d; font-size: 0.85em; white-space: nowrap; }
        .muted { color: #6a737d; }
        .code { width: 100%; border-collapse: collapse; font-family: ui-monospace, SFMono-Regular, "SF Mono", Menlo, monospace; font-size: 0.85em; }
        .code td { padding: 0 10px; vertical-align: top; }
        .code .ln { width: 1%; min-width: 40px; text-align: right; color: #959da5; user-select: none; white-space: nowrap; }
        .code .ln a { color: inherit; }
        .code .line { white-space: pre; }
        .code tr:target { background: #fffbdd; }
        .code-wrap { overflow-x: auto; padding: 8px 0; }
        .notice { padding: 30px; text-align: center; color: #6a737d; }
        .image { padding: 20px; text-align: center; }
        .image img { max-width: 100%; }
        .clone { font-family: ui-monospace, SFMono-Regular, "SF Mono", Menlo, monospace; background: #f6f8fa; border: 1px solid #e1e4e8; padding: 8px 12px; border-radius: 6px; margin-bottom: 15px; font-size: 0.85em; word-break: break-all; }
        .commits { list-style: none; margin: 0; padding: 0; }
        .commits li { padding: 8px 15px; border-top: 1px solid #f0f0f0; display: flex; align-items: center; font-size: 0.9em; }
        .commits li:first-child { border-top: none; }
        .commits .msg { margin-left: 10px; flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
        .commits .time { color: #6a737d; font-size: 0.85em; margin-left: 10px; flex-shrink: 0; }
`

var treeTemplate = template.Must(template.New("tree").Parse(`<!DOCTYPE html>
<html>
<head>
    <title>{{if .Path}}{{.Path}} - {{end}}{{.FullPath}}</title>
    <style>` + browseStyles + `</style>
</head>
<body>
    <p class="breadcrumb"><a href="/">&larr; Repositories</a> / <a href="{{.RepoHref}}">{{.FullPath}}</a></p>
    <h1><a href="{{.RootHref}}">{{.FullPath}}</a>{{range .Crumbs}} / <a href="{{.Href}}">{{.Name}}</a>{{end}}</h1>
    <div class="ref-bar">
        <span>Ref:</span> <span class="ref">{{.Ref}}</span>
        <span>at</span> <a class="ref" href="{{.RepoHref}}/commit/{{.Commit}}">{{slice .Commit 0 7}}</a>
        {{if .Repo}}<a href="{{.RepoHref}}/commits">Commits</a>{{end}}
    </div>
    {{with .Repo}}{{if .CloneURL}}<div class="clone">git clone {{.CloneURL}}</div>{{end}}{{end}}
    <div class="box">
        <table class="files">
            {{if .ParentHref}}<tr><td class="icon"></td><td><a href="{{.ParentHref}}">..</a></td><td></td></tr>{{end}}
            {{range .Entries}}
            <tr>
                <td class="icon">{{if .IsDir}}&#128193;{{else if eq .Type "commit"}}&#128279;{{else}}&#128196;{{end}}</td>
                <td>{{if .Href}}<a href="{{.Href}}">{{.Name}}{{if .IsDir}}/{{end}}</a>{{else}}{{.Name}} <span class="muted">(submodule)</span>{{end}}{{if .IsLink}} <span class="muted">(symlink)</span>{{end}}</td>
                <td class="size">{{.Size}}</td>
            </tr>
            {{else}}
            <tr><td></td><td class="muted">Empty directory</td><td></td></tr>
            {{end}}
        </table>
    </div>
    {{with .Readme}}
    <div class="box" style="margin-top: 20px;">
        <div class="box-header"><strong>{{.Name}}</strong></div>
        <div class="code-wrap"><table class="code">{{range .Lines}}<tr><td class="line">{{.}}</td></tr>{{end}}</table></div>
    </div>
    {{end}}
</body>
</html>
`))

var blobTemplate = template.Must(template.New("blob").Funcs(template.FuncMap{
	"inc": func(i int) int { return i + 1 },
}).Parse(`<!DOCTYPE html>
<html>
<head>
    <title>{{.Path}} - {{.FullPath}}</title>
    <style>` + browseStyles + `</style>
</head>
<body>
    <p class="breadcrumb"><a href="/">&larr; Repositories</a> / <a href="{{.RepoHref}}">{{.FullPath}}</a></p>
    <h1><a href="{{.RootHref}}">{{.FullPath}}</a>{{range .Crumbs}} / <a href="{{.Href}}">{{.Name}}</a>{{end}}</h1>
    <div class="ref-bar">
        <span>Ref:</span> <span class="ref">{{.Ref}}</span>
        <span>at</span> <a class="ref" href="{{.RepoHref}}/commit/{{.Commit}}">{{slice .Commit 0 7}}</a>
    </div>
    <div class="box">
        <div class="box-header">
            <span>{{if .Blob.Lines}}{{len .Blob.Lines}} lines &middot; {{end}}{{.Blob.Size}} bytes</span>
            <a href="{{.Blob.RawHref}}">Raw</a>
        </div>
        {{if .Blob.TooLarge}}
        <div class="notice">File is too large to display. <a href="{{.Blob.RawHref}}">View raw</a></div>
        {{else if .Blob.Image}}
        <div class="image"><img src="{{.Blob.RawHref}}" alt="{{.Blob.Name}}"></div>
        {{else if .Blob.Binary}}
        <div class="notice">Binary file not shown. <a href="{{.Blob.RawHref}}">Download</a></div>
        {{else if not .Blob.Lines}}
        <div class="notice">Empty file.</div>
        {{else}}
        <div class="code-wrap">
            <table class="code">
                {{range $i, $line := .Blob.Lines}}<tr id="L{{inc $i}}"><td class="ln"><a href="#L{{inc $i}}">{{inc $i}}</a></td><td class="line">{{$line}}</td></tr>
                {{end}}
            </table>
        </div>
        {{end}}
    </div>
</body>
</html>
`))
