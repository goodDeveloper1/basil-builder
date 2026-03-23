package api

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/basil/serverless/builder/internal/builder"
	"github.com/basil/serverless/builder/internal/config"
	"github.com/gorilla/mux"
)

// Handler holds dependencies for the HTTP API.
type Handler struct {
	cfg     *config.Config
	builder *builder.Service
}

// New creates a configured HTTP handler.
func New(cfg *config.Config, svc *builder.Service) *Handler {
	return &Handler{cfg: cfg, builder: svc}
}

// Register mounts all routes onto the given router.
func (h *Handler) Register(r *mux.Router) {
	r.HandleFunc("/build", h.handleBuild).Methods(http.MethodPost)
	r.HandleFunc("/health", h.handleHealth).Methods(http.MethodGet)
}

// ─── POST /build ─────────────────────────────────────────────────────────────
//
// Multipart form fields:
//   source      – zip archive of the application source code  (required)
//   dockerfile  – Dockerfile following the Basil two-stage convention (required
//                 unless a Dockerfile is already present inside the zip)
//   app         – application name                            (required)
//   version     – semver string                               (optional)
//
// Query parameters:
//   stream      – if "true", streams build logs via Server-Sent Events (optional)
//
// The Dockerfile must declare exactly two named stages:
//   FROM <base>     AS template   ← deps + framework preload  (checkpointed)
//   FROM template   AS app        ← user code                 (versioned image)
//
// The Builder auto-discovers the stage names by parsing the Dockerfile —
// no extra fields are needed.

type buildResponse struct {
	BuildID          string `json:"build_id"`
	AppName          string `json:"app_name"`
	Version          string `json:"version"`
	TemplateImageRef string `json:"template_image_ref"`
	AppImageRef      string `json:"app_image_ref"`
	DurationMs       int64  `json:"duration_ms"`
}

func (h *Handler) handleBuild(w http.ResponseWriter, r *http.Request) {
	// Limit body size
	r.Body = http.MaxBytesReader(w, r.Body, h.cfg.MaxUploadBytes)

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		jsonError(w, "failed to parse multipart form: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Check if streaming is requested
	streamLogs := r.URL.Query().Get("stream") == "true"

	appName := strings.TrimSpace(r.FormValue("app"))
	if appName == "" {
		jsonError(w, "field 'app' is required", http.StatusBadRequest)
		return
	}

	version := strings.TrimSpace(r.FormValue("version"))

	// ── Extract source zip into a temp workspace dir ──────────────────────────
	workDir, err := os.MkdirTemp(h.cfg.WorkspaceDir, "build-*")
	if err != nil {
		jsonError(w, "could not create workspace: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(workDir)

	sourceFile, _, err := r.FormFile("source")
	if err != nil {
		jsonError(w, "field 'source' (zip) is required: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer sourceFile.Close()

	if err := extractZip(sourceFile, workDir); err != nil {
		jsonError(w, "failed to extract source zip: "+err.Error(), http.StatusBadRequest)
		return
	}

	// ── Resolve Dockerfile path ───────────────────────────────────────────────
	dockerfilePath := filepath.Join(workDir, "Dockerfile")

	// If caller provides an explicit Dockerfile upload, it overwrites any
	// Dockerfile that may already be inside the source zip.
	if dfFile, _, err := r.FormFile("dockerfile"); err == nil {
		defer dfFile.Close()
		dst, err := os.Create(dockerfilePath)
		if err != nil {
			jsonError(w, "could not write Dockerfile: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := io.Copy(dst, dfFile); err != nil {
			dst.Close()
			jsonError(w, "could not write Dockerfile: "+err.Error(), http.StatusInternalServerError)
			return
		}
		dst.Close()
	}

	if _, err := os.Stat(dockerfilePath); err != nil {
		jsonError(w, "Dockerfile not found — include one in the source zip or upload it as the 'dockerfile' field", http.StatusBadRequest)
		return
	}

	// ── Run the build ─────────────────────────────────────────────────────────
	var logWriter io.Writer
	if streamLogs {
		// Set up Server-Sent Events for streaming logs
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Cache-Control")

		// Create a flusher to ensure logs are sent immediately
		flusher, ok := w.(http.Flusher)
		if !ok {
			jsonError(w, "streaming not supported", http.StatusInternalServerError)
			return
		}

		logWriter = &sseWriter{flusher: flusher, writer: w}
	}

	result, err := h.builder.Build(r.Context(), builder.BuildRequest{
		AppName:        appName,
		Version:        version,
		ContextDir:     workDir,
		DockerfilePath: dockerfilePath,
		RegistryHost:   h.cfg.RegistryHost,
		LogWriter:      logWriter,
	})
	if err != nil {
		if streamLogs {
			// Send error as SSE event
			fmt.Fprintf(w, "event: error\ndata: %s\n\n", err.Error())
			return
		}
		jsonError(w, "build failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if streamLogs {
		// Send completion event with build result
		resultJSON, _ := json.Marshal(result)
		fmt.Fprintf(w, "event: complete\ndata: %s\n\n", resultJSON)
		return
	}

	jsonOK(w, buildResponse{
		BuildID:          result.BuildID,
		AppName:          result.AppName,
		Version:          result.Version,
		TemplateImageRef: result.TemplateImageRef,
		AppImageRef:      result.AppImageRef,
		DurationMs:       result.Duration.Milliseconds(),
	})
}

// ─── GET /health ─────────────────────────────────────────────────────────────

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, map[string]string{"status": "ok"})
}

// ─── helpers ──────────────────────────────────────────────────────────────────

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// extractZip decompresses a zip archive (provided as an io.ReaderAt) into dst.
func extractZip(r io.ReaderAt, dst string) error {
	// Read all bytes first so we know the size for zip.NewReader
	buf := &sizeReader{r: r}
	size, err := buf.size()
	if err != nil {
		return err
	}

	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}

	for _, f := range zr.File {
		// Reject any entry whose name contains a path traversal sequence.
		// We check the raw name before any OS-specific path manipulation so
		// this works identically on Linux and Windows.
		cleanName := filepath.ToSlash(f.Name)
		if strings.Contains(cleanName, "..") {
			return fmt.Errorf("illegal file path in zip (path traversal): %s", f.Name)
		}

		target := filepath.Join(dst, filepath.FromSlash(cleanName))

		// Double-check the resolved path still sits under dst.
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator),
			filepath.Clean(dst)+string(os.PathSeparator)) {
			return fmt.Errorf("illegal file path in zip: %s", f.Name)
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}

		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(target)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		out.Close()
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// sizeReader wraps an io.ReaderAt and determines its size by seeking to the end.
type sizeReader struct {
	r     io.ReaderAt
	_size int64
	known bool
}

func (s *sizeReader) size() (int64, error) {
	if s.known {
		return s._size, nil
	}
	// Use ReadAt to probe the size: read 0 bytes past a huge offset returns the actual size
	seeker, ok := s.r.(io.Seeker)
	if ok {
		n, err := seeker.Seek(0, io.SeekEnd)
		if err != nil {
			return 0, err
		}
		s._size = n
		s.known = true
		return n, nil
	}
	// Fallback: ReadAt with io.ReadAll via a pipe
	pr, pw := io.Pipe()
	go func() {
		buf := make([]byte, 32*1024)
		var offset int64
		for {
			n, err := s.r.ReadAt(buf, offset)
			offset += int64(n)
			if n > 0 {
				pw.Write(buf[:n])
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
	}()
	data, err := io.ReadAll(pr)
	if err != nil && err != io.EOF {
		return 0, err
	}
	s._size = int64(len(data))
	s.known = true
	return s._size, nil
}

// sseWriter wraps an http.ResponseWriter to send logs as Server-Sent Events.
type sseWriter struct {
	flusher http.Flusher
	writer  io.Writer
}

func (s *sseWriter) Write(p []byte) (n int, err error) {
	// Convert log line to SSE format
	line := strings.TrimRight(string(p), "\n")
	fmt.Fprintf(s.writer, "event: log\ndata: %s\n\n", line)
	s.flusher.Flush()
	return len(p), nil
}
