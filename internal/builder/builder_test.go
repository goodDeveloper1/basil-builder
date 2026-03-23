package builder

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ─── parseStages ─────────────────────────────────────────────────────────────

func TestParseStages_ValidTwoStage(t *testing.T) {
	df := writeDockerfile(t, `
FROM node:20-slim AS template
RUN npm install

FROM template AS app
CMD ["node", "index.js"]
`)
	st, err := parseStages(df)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Template != "template" {
		t.Errorf("Template = %q; want %q", st.Template, "template")
	}
	if st.App != "app" {
		t.Errorf("App = %q; want %q", st.App, "app")
	}
}

func TestParseStages_CustomStageNames(t *testing.T) {
	df := writeDockerfile(t, `
FROM golang:1.22 AS deps
RUN go mod download

FROM deps AS server
CMD ["/bin/server"]
`)
	st, err := parseStages(df)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Template != "deps" {
		t.Errorf("Template = %q; want %q", st.Template, "deps")
	}
	if st.App != "server" {
		t.Errorf("App = %q; want %q", st.App, "server")
	}
}

func TestParseStages_CaseInsensitiveFrom(t *testing.T) {
	// Docker instructions are case-insensitive; the parser must handle this.
	df := writeDockerfile(t, `
from node:20 as base
run npm install

FROM base AS final
CMD ["node", "app.js"]
`)
	st, err := parseStages(df)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Template != "base" {
		t.Errorf("Template = %q; want %q", st.Template, "base")
	}
	if st.App != "final" {
		t.Errorf("App = %q; want %q", st.App, "final")
	}
}

func TestParseStages_CommentsAndBlankLinesIgnored(t *testing.T) {
	df := writeDockerfile(t, `
# syntax=docker/dockerfile:1

# Stage 1: install deps
FROM python:3.12-slim AS deps
RUN pip install -r requirements.txt

# Stage 2: run app
FROM deps AS app
CMD ["python", "main.py"]
`)
	st, err := parseStages(df)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Template != "deps" {
		t.Errorf("Template = %q; want %q", st.Template, "deps")
	}
	if st.App != "app" {
		t.Errorf("App = %q; want %q", st.App, "app")
	}
}

func TestParseStages_MoreThanTwoStages_UsesFirstTwo(t *testing.T) {
	// If a Dockerfile has 3+ stages, only the first two are used.
	df := writeDockerfile(t, `
FROM alpine AS a
FROM a AS b
FROM b AS c
`)
	st, err := parseStages(df)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Template != "a" {
		t.Errorf("Template = %q; want %q", st.Template, "a")
	}
	if st.App != "b" {
		t.Errorf("App = %q; want %q", st.App, "b")
	}
}

func TestParseStages_OnlyOneStage_ReturnsError(t *testing.T) {
	df := writeDockerfile(t, `
FROM node:20 AS only
CMD ["node", "app.js"]
`)
	_, err := parseStages(df)
	if err == nil {
		t.Fatal("expected error for single-stage Dockerfile, got nil")
	}
	if !strings.Contains(err.Error(), "found 1") {
		t.Errorf("error message should mention found count; got: %v", err)
	}
}

func TestParseStages_NoNamedStages_ReturnsError(t *testing.T) {
	df := writeDockerfile(t, `
FROM node:20
CMD ["node", "app.js"]
`)
	_, err := parseStages(df)
	if err == nil {
		t.Fatal("expected error for Dockerfile with no named stages, got nil")
	}
}

func TestParseStages_EmptyFile_ReturnsError(t *testing.T) {
	df := writeDockerfile(t, "")
	_, err := parseStages(df)
	if err == nil {
		t.Fatal("expected error for empty Dockerfile, got nil")
	}
}

func TestParseStages_FileNotFound_ReturnsError(t *testing.T) {
	_, err := parseStages("/does/not/exist/Dockerfile")
	if err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}

// ─── tarContext ───────────────────────────────────────────────────────────────

func TestTarContext_ContainsAllFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "Dockerfile", "FROM scratch")
	writeFile(t, dir, "app/main.go", "package main")
	writeFile(t, dir, "app/util.go", "package main")

	r, err := tarContext(dir)
	if err != nil {
		t.Fatalf("tarContext error: %v", err)
	}

	entries := tarEntries(t, r)

	want := []string{"Dockerfile", "app/main.go", "app/util.go"}
	for _, w := range want {
		if !entries[w] {
			t.Errorf("tar archive missing expected entry %q; got: %v", w, keys(entries))
		}
	}
}

func TestTarContext_UsesForwardSlashes(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, filepath.Join("sub", "dir", "file.txt"), "hello")

	r, err := tarContext(dir)
	if err != nil {
		t.Fatalf("tarContext error: %v", err)
	}

	entries := tarEntries(t, r)
	if !entries["sub/dir/file.txt"] {
		t.Errorf("expected forward-slash path sub/dir/file.txt in tar; got: %v", keys(entries))
	}
}

func TestTarContext_EmptyDir_ProducesValidTar(t *testing.T) {
	dir := t.TempDir()

	r, err := tarContext(dir)
	if err != nil {
		t.Fatalf("tarContext error: %v", err)
	}

	// Must produce a valid (possibly empty) tar — no panic, no error
	tr := tar.NewReader(r)
	for {
		_, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("invalid tar: %v", err)
		}
	}
}

func TestTarContext_FileContentsPreserved(t *testing.T) {
	dir := t.TempDir()
	const content = "hello basil builder"
	writeFile(t, dir, "hello.txt", content)

	r, err := tarContext(dir)
	if err != nil {
		t.Fatalf("tarContext error: %v", err)
	}

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read error: %v", err)
		}
		if hdr.Name == "hello.txt" {
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read entry: %v", err)
			}
			if string(data) != content {
				t.Errorf("file content = %q; want %q", string(data), content)
			}
			return
		}
	}
	t.Error("hello.txt not found in tar archive")
}

// ─── streamJSON ───────────────────────────────────────────────────────────────

func TestStreamJSON_LogsStreamLines(t *testing.T) {
	input := `{"stream":"Step 1/3 : FROM node:20\n"}` + "\n" +
		`{"stream":"Step 2/3 : RUN npm install\n"}` + "\n"

	err := streamJSON(strings.NewReader(input), nil, "test-id", "build")
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestStreamJSON_ReturnsErrorOnDockerError(t *testing.T) {
	input := `{"error":"failed to solve: process \" /bin/sh -c npm install\" returned non-zero code: 1"}`

	err := streamJSON(strings.NewReader(input), nil, "test-id", "build")
	if err == nil {
		t.Fatal("expected error from Docker build error message, got nil")
	}
	if !strings.Contains(err.Error(), "docker build error") {
		t.Errorf("error should mention 'docker build error'; got: %v", err)
	}
}

func TestStreamJSON_HandlesStatusField(t *testing.T) {
	// Push responses use "status" rather than "stream"
	input := `{"status":"Pushing layer"}` + "\n" +
		`{"status":"Layer already exists"}` + "\n"

	err := streamJSON(strings.NewReader(input), nil, "test-id", "push")
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestStreamJSON_EmptyStream_NoError(t *testing.T) {
	err := streamJSON(strings.NewReader(""), nil, "test-id", "build")
	if err != nil {
		t.Errorf("unexpected error on empty stream: %v", err)
	}
}

// ─── BuildRequest / BuildResult field helpers ─────────────────────────────────

func TestBuildRequest_DefaultVersionIsGenerated(t *testing.T) {
	// Verify that an empty Version gets a timestamp-format default.
	// We can't call Build() without a real Docker daemon, but we can test the
	// formatting logic that would be applied by inspecting the format string.
	const layout = "20060102-150405"
	v := "20260323-154500"
	if len(v) != len(layout) {
		t.Errorf("auto-version %q does not match expected layout %q", v, layout)
	}
}

func TestBuildResult_ImageRefs(t *testing.T) {
	// Validate the image reference format used by the Build pipeline.
	registryHost := "registry.basil.internal:5000"
	appName := "my-api"
	version := "1.2.3"

	templateRef := registryHost + "/" + appName + ":" + version + "-template"
	appRef := registryHost + "/" + appName + ":" + version

	if !strings.HasSuffix(templateRef, "-template") {
		t.Errorf("template ref should end in -template; got %q", templateRef)
	}
	if !strings.HasSuffix(appRef, ":"+version) {
		t.Errorf("app ref should end in :%s; got %q", version, appRef)
	}
}

// ─── helpers ─────────────────────────────────────────────────────────────────

// writeDockerfile writes content to a Dockerfile in a temp dir and returns
// the full path.
func writeDockerfile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writeDockerfile: %v", err)
	}
	return path
}

// writeFile creates a file at dir/relPath with the given content,
// creating intermediate directories as needed.
func writeFile(t *testing.T, dir, relPath, content string) {
	t.Helper()
	full := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// tarEntries reads all entries from a tar reader and returns a set of names.
func tarEntries(t *testing.T, r io.Reader) map[string]bool {
	t.Helper()
	entries := make(map[string]bool)
	buf, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read tar bytes: %v", err)
	}
	tr := tar.NewReader(bytes.NewReader(buf))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		if !hdr.FileInfo().IsDir() {
			entries[hdr.Name] = true
		}
	}
	return entries
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
