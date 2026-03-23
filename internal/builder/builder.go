package builder

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	dockerimage "github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/google/uuid"
)

// stages holds the two stage names parsed from a Basil Dockerfile.
type stages struct {
	// Template is the first FROM stage — installs deps and preloads frameworks.
	// It is built once and stored in the registry as a reusable checkpoint image.
	Template string
	// App is the second FROM stage — copies user code on top of Template.
	// This is the image that runs inside a Worker container.
	App string
}

// BuildRequest describes a single build job.
type BuildRequest struct {
	// AppName is the logical name of the application (e.g. "my-api").
	AppName string

	// Version is the semver tag for this build (e.g. "1.0.3").
	// Auto-generated from a UTC timestamp if empty.
	Version string

	// ContextDir is the path on disk to the already-extracted build context.
	ContextDir string

	// DockerfilePath is the absolute path to the Dockerfile inside ContextDir.
	DockerfilePath string

	// RegistryHost is the target registry (e.g. "registry.basil.internal:5000").
	RegistryHost string

	// LogWriter is where build logs will be streamed (optional).
	// If nil, logs are written to stdout.
	LogWriter io.Writer
}

// BuildResult is returned after a successful build.
type BuildResult struct {
	BuildID          string
	AppName          string
	Version          string
	TemplateImageRef string // registry/<app>:<version>-template  — the reusable checkpoint
	AppImageRef      string // registry/<app>:<version> — the runnable image
	Duration         time.Duration
}

// Service wraps the Docker client and exposes Build.
type Service struct {
	docker *client.Client
}

// New creates a builder Service connected to the Docker daemon.
func New(dockerHost string) (*Service, error) {
	opts := []client.Opt{client.WithAPIVersionNegotiation()}
	if dockerHost != "" {
		opts = append(opts, client.WithHost(dockerHost))
	}
	cli, err := client.NewClientWithOpts(opts...)
	if err != nil {
		return nil, fmt.Errorf("docker client init: %w", err)
	}
	return &Service{docker: cli}, nil
}

// Build runs the two-stage Basil build pipeline:
//
//	Step 1 — Parse the Dockerfile to discover the "template" and "app" stage names.
//	Step 2 — Build --target <template>  → push as  registry/<app>:<version>-template
//	Step 3 — Build --target <app>       → push as  registry/<app>:<version>
//
// The Dockerfile must follow the two-stage convention shown in
// Examples/Builder/example.dockerfile:
//
//	FROM <base> AS template   ← deps + framework preload (checkpointed)
//	FROM template AS app      ← user code layer (versioned final image)
func (s *Service) Build(ctx context.Context, req BuildRequest) (*BuildResult, error) {
	start := time.Now()
	buildID := uuid.NewString()

	if req.Version == "" {
		req.Version = time.Now().UTC().Format("20060102-150405")
	}

	// ── Step 1: discover stage names from the Dockerfile ──────────────────────
	st, err := parseStages(req.DockerfilePath)
	if err != nil {
		return nil, fmt.Errorf("parse Dockerfile stages: %w", err)
	}
	logf(req.LogWriter, buildID, "stages detected — template=%q  app=%q", st.Template, st.App)

	templateRef := fmt.Sprintf("%s/%s:%s-template", req.RegistryHost, req.AppName, req.Version)
	appRef := fmt.Sprintf("%s/%s:%s", req.RegistryHost, req.AppName, req.Version)

	result := &BuildResult{
		BuildID:          buildID,
		AppName:          req.AppName,
		Version:          req.Version,
		TemplateImageRef: templateRef,
		AppImageRef:      appRef,
	}

	// ── Step 2: build the template stage and push it as the checkpoint ─────────
	logf(req.LogWriter, buildID, "── [1/2] building template stage  ref=%s", templateRef)

	if err := s.buildAndPush(ctx, buildAndPushOpts{
		buildID:        buildID,
		contextDir:     req.ContextDir,
		dockerfilePath: req.DockerfilePath,
		targetStage:    st.Template,
		imageRef:       templateRef,
		logWriter:      req.LogWriter,
	}); err != nil {
		return nil, fmt.Errorf("template build failed: %w", err)
	}

	logf(req.LogWriter, buildID, "template checkpoint pushed → %s", templateRef)

	// ── Step 3: build the app stage (user code) on top of the template ─────────
	logf(req.LogWriter, buildID, "── [2/2] building app stage  ref=%s", appRef)

	if err := s.buildAndPush(ctx, buildAndPushOpts{
		buildID:        buildID,
		contextDir:     req.ContextDir,
		dockerfilePath: req.DockerfilePath,
		targetStage:    st.App,
		imageRef:       appRef,
		logWriter:      req.LogWriter,
	}); err != nil {
		return nil, fmt.Errorf("app build failed: %w", err)
	}

	logf(req.LogWriter, buildID, "app image pushed → %s", appRef)

	result.Duration = time.Since(start)
	logf(req.LogWriter, buildID, "build complete  duration=%s", result.Duration)

	return result, nil
}

// ─── parseStages ─────────────────────────────────────────────────────────────

// parseStages reads a Dockerfile and returns the names of the first two
// named FROM stages in order:
//
//	stages.Template = first  FROM … AS <name>   (template / deps layer)
//	stages.App      = second FROM … AS <name>   (user-code layer)
//
// Lines beginning with '#' and blank lines are ignored.
func parseStages(dockerfilePath string) (stages, error) {
	f, err := os.Open(dockerfilePath)
	if err != nil {
		return stages{}, err
	}
	defer f.Close()

	var names []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Match:  FROM <image> AS <name>   (case-insensitive)
		if strings.HasPrefix(strings.ToUpper(line), "FROM ") && strings.Contains(strings.ToUpper(line), " AS ") {
			parts := strings.Fields(line)
			for i, p := range parts {
				if strings.EqualFold(p, "AS") && i+1 < len(parts) {
					names = append(names, parts[i+1])
					break
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return stages{}, err
	}

	if len(names) < 2 {
		return stages{}, fmt.Errorf(
			"expected at least 2 named FROM … AS stages (template + app), found %d — "+
				"see Examples/Builder/example.dockerfile for the required Dockerfile format",
			len(names),
		)
	}

	return stages{
		Template: names[0], // e.g. "template"
		App:      names[1], // e.g. "app"
	}, nil
}

// ─── buildAndPush ─────────────────────────────────────────────────────────────

type buildAndPushOpts struct {
	buildID        string
	contextDir     string
	dockerfilePath string
	targetStage    string    // Dockerfile stage to build up to
	imageRef       string    // full registry reference to tag and push
	logWriter      io.Writer // where to stream logs
}

func (s *Service) buildAndPush(ctx context.Context, opts buildAndPushOpts) error {
	tarball, err := tarContext(opts.contextDir)
	if err != nil {
		return fmt.Errorf("tar context: %w", err)
	}

	// Dockerfile path must be relative to the build context
	relDockerfile := "Dockerfile"
	if opts.dockerfilePath != "" {
		if rel, err := filepath.Rel(opts.contextDir, opts.dockerfilePath); err == nil {
			relDockerfile = filepath.ToSlash(rel)
		}
	}

	resp, err := s.docker.ImageBuild(ctx, tarball, types.ImageBuildOptions{
		Tags:       []string{opts.imageRef},
		Dockerfile: relDockerfile,
		Target:     opts.targetStage,
		Remove:     true,
		Labels: map[string]string{
			"basil.build-id": opts.buildID,
			"basil.stage":    opts.targetStage,
			"basil.ref":      opts.imageRef,
		},
	})
	if err != nil {
		return fmt.Errorf("ImageBuild: %w", err)
	}
	defer resp.Body.Close()

	if err := streamJSON(resp.Body, opts.logWriter, opts.buildID, "build"); err != nil {
		return err
	}

	pushResp, err := s.docker.ImagePush(ctx, opts.imageRef, dockerimage.PushOptions{})
	if err != nil {
		return fmt.Errorf("ImagePush: %w", err)
	}
	defer pushResp.Close()

	return streamJSON(pushResp, opts.logWriter, opts.buildID, "push")
}

// ─── tarContext ───────────────────────────────────────────────────────────────

// tarContext creates an in-memory tar archive of the entire directory tree
// rooted at dir, ready to be sent as a Docker build context.
func tarContext(dir string) (io.Reader, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	err := filepath.Walk(dir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel) // Docker always expects forward slashes

		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = rel

		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

// ─── streaming helpers ────────────────────────────────────────────────────────

// streamJSON reads a Docker JSON event stream (build or push) and logs each
// line. Returns an error if Docker reports an error inside the stream.
func streamJSON(r io.Reader, w io.Writer, buildID, phase string) error {
	dec := json.NewDecoder(r)
	for {
		var msg struct {
			Stream string `json:"stream"`
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("decode %s stream: %w", phase, err)
		}
		if msg.Error != "" {
			return fmt.Errorf("docker %s error: %s", phase, msg.Error)
		}
		if line := strings.TrimRight(msg.Stream+msg.Status, "\n"); line != "" {
			logf(w, buildID, "[%s] %s", phase, line)
		}
	}
}

func logf(w io.Writer, buildID, format string, args ...any) {
	if w != nil {
		fmt.Fprintf(w, "["+buildID+"] "+format+"\n", args...)
	} else {
		fmt.Printf("["+buildID+"] "+format+"\n", args...)
	}
}
