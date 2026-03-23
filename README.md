# Builder

The **Builder** is a Go HTTP microservice within the Basil Serverless platform. Its sole responsibility is to take user-submitted application source code, build it into Docker images following the Basil two-stage Dockerfile convention, and push the resulting images to the Basil Registry — producing both a reusable **template checkpoint** and a versioned **app image** ready for Workers to run.

---

## Table of Contents

- [Overview](#overview)
- [How It Fits Into Basil](#how-it-fits-into-basil)
- [The Two-Stage Build Convention](#the-two-stage-build-convention)
  - [Stage 1 — template](#stage-1--template)
  - [Stage 2 — app](#stage-2--app)
  - [Why Two Stages?](#why-two-stages)
  - [Naming Rules](#naming-rules)
- [Build Pipeline (Step by Step)](#build-pipeline-step-by-step)
- [HTTP API](#http-api)
  - [POST /build](#post-build)
  - [GET /health](#get-health)
  - [Error Responses](#error-responses)
- [Configuration](#configuration)
- [Project Structure](#project-structure)
- [Internal Packages](#internal-packages)
  - [internal/builder](#internalbuilder)
  - [internal/api](#internalapi)
  - [internal/config](#internalconfig)
  - [internal/registry](#internalregistry)
- [Running Locally](#running-locally)
  - [Prerequisites](#prerequisites)
  - [Direct (go run)](#direct-go-run)
  - [Docker Container](#docker-container)
- [Running Tests](#running-tests)
  - [Test Coverage by Package](#test-coverage-by-package)
- [Security](#security)
  - [Zip-Slip Prevention](#zip-slip-prevention)
  - [Upload Size Limit](#upload-size-limit)
  - [Workspace Isolation](#workspace-isolation)
- [Image Reference Scheme](#image-reference-scheme)
- [Dockerfile Reference](#dockerfile-reference)
  - [Full Annotated Example](#full-annotated-example)
  - [Go Example](#go-example)
  - [Python Example](#python-example)
- [Extending the Builder](#extending-the-builder)
- [Troubleshooting](#troubleshooting)

---

## Overview

When a developer deploys an application to Basil, they submit their source code and a Dockerfile. The Builder handles everything from that point:

1. Unpacks the source zip into an isolated temporary workspace.
2. Parses the Dockerfile to auto-discover the two required stage names.
3. Builds the **template** stage (dependencies + framework preload) and pushes it to the registry as `<app>:<version>-template`. This image is cached and reused across future deployments — it only needs to be rebuilt when dependencies change.
4. Builds the **app** stage (user code layered on top of the template) and pushes it as `<app>:<version>`. This is the image Workers pull and run.
5. Cleans up the temporary workspace.
6. Returns a JSON response with both image references and the total build duration.

---

## How It Fits Into Basil

```
  Developer / CI
       │
       │  POST /build  (source.zip + Dockerfile)
       ▼
  ┌──────────┐        docker build + push        ┌──────────────┐
  │ Builder  │ ───────────────────────────────►  │   Registry   │
  └──────────┘                                   └──────┬───────┘
                                                        │ pull on cold-start
                                                        ▼
                                                  ┌──────────┐
                                                  │  Worker  │
                                                  └──────────┘
```

The Builder is only involved at **deploy time**. It has no role in request routing or runtime scaling — those are handled by the Internal Proxy, Master, Node, and Worker services.

---

## The Two-Stage Build Convention

Every Dockerfile submitted to the Builder **must** follow the Basil two-stage convention. The Builder enforces this by parsing the Dockerfile and locating exactly the first two `FROM … AS <name>` instructions.

### Stage 1 — `template`

The first stage installs all runtime dependencies and preloads shared framework code. Its purpose is to produce a fat, stable layer that rarely changes.

```dockerfile
FROM node:20-slim AS template

WORKDIR /app

# Install production dependencies
COPY package.json package-lock.json ./
RUN npm install --production

# Preload framework modules into memory / module cache
COPY preload.js /tmp/preload.js
RUN node /tmp/preload.js

# Create a non-root user
RUN useradd -m admin && chown -R admin /app
USER admin
```

This stage is pushed to the registry as:

```
registry.<host>/<app>:<version>-template
```

It is **versioned** — it is tagged `<version>-template`. When Workers start a cold container from this image, they already have all dependencies installed and frameworks initialised. Subsequent deployments that don't change dependencies will reuse this cached image without rebuilding it.

### Stage 2 — `app`

The second stage layers the actual user application on top of the template image. It is kept minimal — typically just a `COPY` and a `CMD`.

```dockerfile
FROM template AS app

# Copy user application code on top of the template layer
COPY app/ ./app/

CMD ["node", "app/main.js"]
```

This stage is pushed to the registry as:

```
registry.<host>/<app>:<version>
```

Where `<version>` is the semver string provided by the caller, or an auto-generated UTC timestamp (`YYYYMMDD-HHMMSS`) if none is given.

### Why Two Stages?

| Concern | Without two stages | With two stages |
|---|---|---|
| Dependency install on every deploy | ✅ Always happens | ✅ Only when deps change |
| Cold-start time | Full npm/pip install | Framework already loaded |
| Image layer reuse | None | Template layer shared across all versions |
| Worker warm-start via checkpoint | Not possible | Template image can be checkpointed once |

### Naming Rules

- Stage names are **case-sensitive** in the Dockerfile but are parsed **case-insensitively** by the Builder.
- The stage names themselves can be anything (`template`/`app`, `deps`/`server`, `base`/`final`) — the Builder always uses the **first** named stage as the template and the **second** as the app, regardless of their names.
- Dockerfiles with fewer than two named stages are rejected with a clear error message.

---

## Build Pipeline (Step by Step)

```
  POST /build
      │
      ▼
  ┌─────────────────────────────────────────┐
  │ 1. Parse & validate multipart form      │
  │    • app name (required)                │
  │    • source zip (required)              │
  │    • dockerfile upload (optional)       │
  │    • version string (optional)          │
  └───────────────────┬─────────────────────┘
                      │
                      ▼
  ┌─────────────────────────────────────────┐
  │ 2. Extract source zip                   │
  │    • Created in isolated temp dir       │
  │    • Zip-slip attack prevention         │
  │    • Uploaded dockerfile overwrites     │
  │      any Dockerfile inside the zip      │
  └───────────────────┬─────────────────────┘
                      │
                      ▼
  ┌─────────────────────────────────────────┐
  │ 3. Parse Dockerfile stages              │
  │    • Scan FROM … AS lines               │
  │    • names[0] → template stage          │
  │    • names[1] → app stage               │
  │    • Error if < 2 named stages          │
  └───────────────────┬─────────────────────┘
                      │
                      ▼
  ┌─────────────────────────────────────────┐
  │ 4. Build template stage                 │
  │    docker build --target <template>     │
  │    • Tag: registry/<app>:<version>-template       │
  │    • Tar entire context dir → daemon    │
  │    • Stream build output to stdout      │
  └───────────────────┬─────────────────────┘
                      │
                      ▼
  ┌─────────────────────────────────────────┐
  │ 5. Push template image                  │
  │    docker push registry/<app>:<version>-template  │
  └───────────────────┬─────────────────────┘
                      │
                      ▼
  ┌─────────────────────────────────────────┐
  │ 6. Build app stage                      │
  │    docker build --target <app>          │
  │    • Tag: registry/<app>:<version>      │
  │    • Reuses template layer from cache   │
  └───────────────────┬─────────────────────┘
                      │
                      ▼
  ┌─────────────────────────────────────────┐
  │ 7. Push app image                       │
  │    docker push registry/<app>:<version> │
  └───────────────────┬─────────────────────┘
                      │
                      ▼
  ┌─────────────────────────────────────────┐
  │ 8. Clean up temp workspace              │
  │    os.RemoveAll(workDir)                │
  └───────────────────┬─────────────────────┘
                      │
                      ▼
               JSON response
```

---

## HTTP API

### POST /build

Accepts a `multipart/form-data` request.

**Query Parameters**

| Parameter | Type | Default | Description |
|---|---|---|---|
| `stream` | boolean | `false` | If `true`, streams build logs in real-time using Server-Sent Events instead of returning JSON on completion. |

**Fields**

| Field | Type | Required | Description |
|---|---|---|---|
| `app` | string | ✅ | Application name, e.g. `my-api`. Used as the image name in the registry. |
| `source` | file (zip) | ✅ | Zip archive containing the full application source code. |
| `dockerfile` | file | ❌ | A Dockerfile following the Basil two-stage convention. If provided it overwrites any `Dockerfile` already present inside the source zip. |
| `version` | string | ❌ | Semver string for this build, e.g. `2.1.0`. Defaults to a UTC timestamp (`YYYYMMDD-HHMMSS`) if omitted. |

**Example Request (JSON Response)**

```bash
curl -X POST http://localhost:8080/build \
  -F "app=my-api" \
  -F "version=1.0.0" \
  -F "source=@./my-api.zip" \
  -F "dockerfile=@./Dockerfile"
```

**Example Request (Streaming Logs)**

```bash
curl -X POST "http://localhost:8080/build?stream=true" \
  -F "app=my-api" \
  -F "version=1.0.0" \
  -F "source=@./my-api.zip" \
  -F "dockerfile=@./Dockerfile"
```

**Success Response — 200 OK (JSON)**

```json
{
  "build_id":           "3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789",
  "app_name":           "my-api",
  "version":            "1.0.0",
  "template_image_ref": "registry.basil.internal:5000/my-api:1.0.0-template",
  "app_image_ref":      "registry.basil.internal:5000/my-api:1.0.0",
  "duration_ms":        38420
}
```

**Streaming Response (Server-Sent Events)**

When `?stream=true` is used, the response is a stream of Server-Sent Events containing real-time build logs:

```
event: log
data: [3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789] stages detected — template=template  app=app

event: log
data: [3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789] ── [1/2] building template stage  ref=registry.basil.internal:5000/my-api:1.0.0-template

event: log
data: [3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789] [build] Step 1/5 : FROM node:20-slim AS template

event: log
data: [3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789] [build] Step 2/5 : RUN npm install

event: log
data: [3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789] template checkpoint pushed → registry.basil.internal:5000/my-api:1.0.0-template

event: log
data: [3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789] ── [2/2] building app stage  ref=registry.basil.internal:5000/my-api:1.0.0

event: log
data: [3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789] [push] The push refers to repository [registry.basil.internal:5000/my-api]

event: complete
data: {"build_id":"3f8a1c2d-84e5-4b9a-a7f1-c2d3e4f56789","app_name":"my-api","version":"1.0.0","template_image_ref":"registry.basil.internal:5000/my-api:1.0.0-template","app_image_ref":"registry.basil.internal:5000/my-api:1.0.0","duration_ms":38420}
```

| Field | Description |
|---|---|
| `build_id` | Unique UUID for this build job. Appears in all server logs for this build. |
| `app_name` | Echo of the submitted `app` field. |
| `version` | The version tag used, whether supplied or auto-generated. |
| `template_image_ref` | Full registry reference for the template (checkpoint) image. |
| `app_image_ref` | Full registry reference for the runnable versioned image. |
| `duration_ms` | Total wall-clock time for both build + push steps in milliseconds. |

---

### GET /health

Returns `200 OK` with `{"status":"ok"}`. Used by load balancers and orchestrators to verify the service is alive.

```bash
curl http://localhost:8080/health
# {"status":"ok"}
```

---

### Error Responses

All errors return JSON with a single `"error"` key.

```json
{ "error": "field 'app' is required" }
```

| HTTP Status | When |
|---|---|
| `400 Bad Request` | Missing required field, invalid zip, no Dockerfile found, Dockerfile has fewer than 2 named stages |
| `500 Internal Server Error` | Docker build or push failure, workspace creation failure |

---

## Configuration

All configuration is via environment variables. Copy `.env.example` to `.env` before running.

| Variable | Default | Required | Description |
|---|---|---|---|
| `BUILDER_PORT` | `8080` | No | TCP port the HTTP server listens on. |
| `DOCKER_HOST` | `unix:///var/run/docker.sock` | No | Docker daemon endpoint. Use `tcp://host:2376` for remote daemons. |
| `REGISTRY_HOST` | *(none)* | **Yes** | Hostname and port of the Basil Registry, e.g. `registry.basil.internal:5000`. |
| `REGISTRY_USER` | *(empty)* | No | Username for authenticated registries. Leave blank for unauthenticated local registries. |
| `REGISTRY_PASSWORD` | *(empty)* | No | Password for authenticated registries. |
| `BUILDER_WORKSPACE_DIR` | `/tmp/basil-builder` | No | Parent directory under which per-build temp workspaces are created. Must be writable. |
| `BUILDER_MAX_UPLOAD_MB` | `512` | No | Maximum allowed size of the `source` zip upload, in megabytes. |

---

## Project Structure

```
Builder/
├── internal/
│   ├── api/
│   │   ├── handler.go          # HTTP route handlers
│   │   └── handler_test.go     # API + extractZip + helper tests
│   ├── builder/
│   │   ├── builder.go          # Core pipeline: parseStages, buildAndPush, tarContext
│   │   └── builder_test.go     # Unit tests for all pure functions
│   ├── config/
│   │   ├── config.go           # Env-var config loader
│   │   └── config_test.go      # Config tests (defaults, overrides, validation)
│   └── registry/
│       └── refs.go             # Image reference format helpers
├── examples/
│   └── example.dockerfile      # Annotated reference Dockerfile for Node.js apps
├── main.go                     # Entry point: wires config → builder → HTTP server
├── Dockerfile                  # Multi-stage image for the Builder service itself
├── .env.example                # Documented environment variable template
├── go.mod
├── go.sum
└── README.md
```

---

## Internal Packages

### internal/builder

The core of the service. Contains all logic that interacts with the Docker daemon.

| Symbol | Description |
|---|---|
| `Service` | Struct wrapping `*client.Client`. Created once at startup via `New(dockerHost)`. |
| `BuildRequest` | Input to `Service.Build` — app name, version, context dir, Dockerfile path, registry host. |
| `BuildResult` | Output of `Service.Build` — build ID, image refs, duration. |
| `Build(ctx, req)` | Orchestrates the full two-stage pipeline. Calls `parseStages` then two `buildAndPush` calls. |
| `parseStages(path)` | Reads a Dockerfile and returns the first two `FROM … AS` stage names. Pure function, no Docker dependency. |
| `buildAndPush(ctx, opts)` | Tars the context dir, calls `docker build --target <stage>`, then `docker push`. |
| `tarContext(dir)` | Walks a directory tree and produces an in-memory tar `io.Reader` suitable for the Docker API. |
| `streamJSON(r, id, phase)` | Decodes the Docker JSON event stream, logs each line, and surfaces build/push errors. |

### internal/api

HTTP layer. No business logic — only request parsing, validation, and response serialisation.

| Symbol | Description |
|---|---|
| `Handler` | Struct holding `*config.Config` and `*builder.Service`. |
| `New(cfg, svc)` | Constructor. |
| `Register(router)` | Mounts `POST /build` and `GET /health` onto a `gorilla/mux` router. |
| `handleBuild` | Parses the multipart form, extracts the zip, resolves the Dockerfile, calls `builder.Build`. |
| `extractZip(r, dst)` | Decompresses a zip `io.ReaderAt` into a destination directory with zip-slip protection. |

### internal/config

Thin wrapper around `os.Getenv` / `os.LookupEnv`.

| Symbol | Description |
|---|---|
| `Config` | Holds all parsed configuration values. |
| `Load()` | Reads env vars, applies defaults, converts units (MB → bytes). Returns an error for invalid numeric values. |

### internal/registry

Stateless reference-format helpers.

| Symbol | Description |
|---|---|
| `Ref(host, app, version)` | Returns `host/app:version` |
| `CheckpointRef(host, app, version)` | Returns `host/app:<version>-template` |

---

## Running Locally

### Prerequisites

- **Go 1.22+**
- **Docker Engine** running and accessible (the Builder talks to the Docker daemon directly)
- A reachable **Registry** instance (the Basil Registry service, or a plain `registry:2` container)

### Direct (go run)

```bash
# 1. Copy and edit the config
cp .env.example .env
# Edit .env — at minimum set REGISTRY_HOST

# 2. Source the env file (PowerShell)
Get-Content .env | ForEach-Object {
  if ($_ -match '^([^#][^=]*)=(.*)$') { [System.Environment]::SetEnvironmentVariable($matches[1], $matches[2]) }
}

# 3. Ensure the workspace dir exists
mkdir -p /tmp/basil-builder

# 4. Run
go run ./main.go
```

### Docker Container

```bash
# Build the Builder image
docker build -t basil-builder .

# Run it — must mount the Docker socket so the Builder can call docker build
docker run --rm \
  -p 8080:8080 \
  --env-file .env \
  -v /var/run/docker.sock:/var/run/docker.sock \
  basil-builder
```

> **Important:** The Builder container needs access to `/var/run/docker.sock` (Linux) or the equivalent Windows named pipe. Without it, all build requests will fail with a Docker connection error.

---

## Running Tests

```bash
# Run all tests
go test ./...

# Run with verbose output
go test ./... -v

# Run a specific package
go test ./internal/builder/... -v
go test ./internal/api/... -v
go test ./internal/config/... -v

# Run a single test by name
go test ./internal/builder/... -run TestParseStages_ValidTwoStage -v

# Run with race detector
go test ./... -race
```

Tests do **not** require a live Docker daemon. All Docker-dependent code paths (`buildAndPush`, `Build`) are tested at the integration level only and require a running daemon. The unit tests cover all pure functions fully without any external dependencies.

### Test Coverage by Package

#### `internal/builder` — 18 tests

| Test | What it covers |
|---|---|
| `TestParseStages_ValidTwoStage` | Happy path: standard `template`/`app` names |
| `TestParseStages_CustomStageNames` | Any arbitrary stage names are accepted |
| `TestParseStages_CaseInsensitiveFrom` | `FROM`, `from`, `From` all work |
| `TestParseStages_CommentsAndBlankLinesIgnored` | `#` comments and blank lines skipped |
| `TestParseStages_MoreThanTwoStages_UsesFirstTwo` | 3+ stages: only first two are used |
| `TestParseStages_OnlyOneStage_ReturnsError` | Single stage → error mentioning count |
| `TestParseStages_NoNamedStages_ReturnsError` | No `AS` → error |
| `TestParseStages_EmptyFile_ReturnsError` | Empty Dockerfile → error |
| `TestParseStages_FileNotFound_ReturnsError` | Missing path → OS error |
| `TestTarContext_ContainsAllFiles` | All files in dir appear in the tar |
| `TestTarContext_UsesForwardSlashes` | Paths use `/` not `\` |
| `TestTarContext_EmptyDir_ProducesValidTar` | Empty dir produces valid (empty) tar |
| `TestTarContext_FileContentsPreserved` | File bytes round-trip correctly |
| `TestStreamJSON_LogsStreamLines` | Docker `stream` messages are logged |
| `TestStreamJSON_ReturnsErrorOnDockerError` | Docker `error` field surfaces as Go error |
| `TestStreamJSON_HandlesStatusField` | Push `status` messages are logged |
| `TestStreamJSON_EmptyStream_NoError` | Empty reader returns nil |
| `TestBuildResult_ImageRefs` | Image ref format strings are correct |

#### `internal/api` — 13 tests

| Test | What it covers |
|---|---|
| `TestExtractZip_ExtractsFiles` | All files are created on disk after extraction |
| `TestExtractZip_PreservesFileContent` | File contents match what was zipped |
| `TestExtractZip_ZipSlipPrevented` | `../` paths in zip are rejected |
| `TestExtractZip_InvalidZip_ReturnsError` | Non-zip bytes return an error |
| `TestHealthEndpoint_Returns200` | `/health` returns 200 with `{"status":"ok"}` |
| `TestHealthEndpoint_ContentTypeIsJSON` | `/health` sets `Content-Type: application/json` |
| `TestHandleBuild_MissingAppField_Returns400` | Missing `app` field → 400 |
| `TestHandleBuild_MissingSourceField_Returns400` | Missing `source` field → 400 |
| `TestHandleBuild_InvalidZip_Returns400` | Non-zip source bytes → 400 |
| `TestHandleBuild_NoDockerfileInZipAndNoneUploaded_Returns400` | No Dockerfile anywhere → 400 |
| `TestHandleBuild_DockerfileUploadedSeparately_OverridesZipDockerfile` | Uploaded dockerfile wins over zip contents |
| `TestJsonError_SetsCorrectStatusAndBody` | Error helper sets status + body correctly |
| `TestJsonOK_SetsCorrectStatusAndBody` | OK helper sets 200 + body correctly |

#### `internal/config` — 11 tests

| Test | What it covers |
|---|---|
| `TestLoad_Defaults` | All defaults applied when no env vars set |
| `TestLoad_CustomPort` | `BUILDER_PORT` is parsed |
| `TestLoad_CustomRegistryHost` | `REGISTRY_HOST` is read |
| `TestLoad_CustomMaxUploadMB` | `BUILDER_MAX_UPLOAD_MB` is parsed and converted to bytes |
| `TestLoad_CustomWorkspaceDir` | `BUILDER_WORKSPACE_DIR` is read |
| `TestLoad_RegistryCredentials` | `REGISTRY_USER` and `REGISTRY_PASSWORD` are read |
| `TestLoad_DockerHostOverride` | `DOCKER_HOST` is read |
| `TestLoad_InvalidPort_ReturnsError` | Non-numeric `BUILDER_PORT` → error |
| `TestLoad_InvalidMaxUploadMB_ReturnsError` | Non-numeric `BUILDER_MAX_UPLOAD_MB` → error |
| `TestLoad_ZeroPort_UsesZero` | Port `0` is valid |
| `TestLoad_MaxUploadMBConvertedToBytes` | 1 MB → 1,048,576 bytes |

---

## Security

### Zip-Slip Prevention

The `extractZip` function guards against zip-slip attacks — a class of vulnerability where a maliciously crafted zip contains entries with paths like `../../../etc/passwd` that would escape the target directory.

Two layers of protection are applied:

1. **Raw name check:** Any zip entry whose name contains `..` is rejected immediately, before any filesystem path manipulation.
2. **Resolved path check:** After building the `filepath.Join` target, the code verifies the resolved path still starts with the workspace directory prefix. This catches edge cases on different OS path implementations.

### Upload Size Limit

`http.MaxBytesReader` is applied to every incoming request body, hard-limiting uploads to `BUILDER_MAX_UPLOAD_MB` (default 512 MB). Requests exceeding this are rejected with a `400` before the zip is opened.

### Workspace Isolation

Each build request gets its own temporary directory created with `os.MkdirTemp`. The directory is always cleaned up with a deferred `os.RemoveAll` — even if the build fails. No two builds share filesystem state.

---

## Image Reference Scheme

| Image | Tag | Purpose |
|---|---|---|
| `registry/<app>:<version>-template` | Versioned with `-template` suffix | Reusable dependency + framework layer. Rebuilt only when deps change. |
| `registry/<app>:<version>` | Semver or timestamp | Versioned runnable image. Workers pull this on cold-start. |

The `<version>-template` tag is versioned to ensure each app version gets its own template checkpoint. The versioned app image is immutable once pushed.

---

## Dockerfile Reference

### Full Annotated Example

See [`examples/example.dockerfile`](examples/example.dockerfile) for the canonical Node.js reference.

```dockerfile
# ── Stage 1: template (checkpointed) ─────────────────────────────────────────
#
# This stage is built once and cached. It installs all production dependencies
# and preloads framework modules so that Workers start fast.
#
FROM node:20-slim AS template

WORKDIR /app

# Copy only the dependency manifest first.
# Docker (and the Builder) will cache this layer and only re-run npm install
# when package.json or package-lock.json change.
COPY package.json package-lock.json ./
RUN npm install --production

# Preload framework modules to warm up the Node.js module cache.
COPY preload.js /tmp/preload.js
RUN node /tmp/preload.js

# Run as a non-root user inside the container.
RUN useradd -m admin && chown -R admin /app
USER admin

# ── Stage 2: app (versioned) ──────────────────────────────────────────────────
#
# This stage layers the actual user code on top of the template.
# It is rebuilt on every deployment and tagged with the version number.
#
FROM template AS app

COPY app/ ./app/

CMD ["node", "app/main.js"]
```

### Go Example

```dockerfile
FROM golang:1.22-alpine AS deps

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

FROM deps AS server

COPY . .
RUN CGO_ENABLED=0 go build -o /server ./cmd/server

EXPOSE 8080
CMD ["/server"]
```

### Python Example

```dockerfile
FROM python:3.12-slim AS deps

WORKDIR /app
COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt

FROM deps AS app

COPY . .
EXPOSE 8000
CMD ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "8000"]
```

---

## Extending the Builder

### Adding Registry Authentication

The `buildAndPush` function currently calls `docker push` without credentials. To support authenticated registries, pass an `encodedAuth` string in `dockerimage.PushOptions`:

```go
import "encoding/base64"
import "encoding/json"

authConfig := map[string]string{
    "username": cfg.RegistryUser,
    "password": cfg.RegistryPassword,
}
authJSON, _ := json.Marshal(authConfig)
encodedAuth := base64.URLEncoding.EncodeToString(authJSON)

pushResp, err := s.docker.ImagePush(ctx, opts.imageRef, dockerimage.PushOptions{
    RegistryAuth: encodedAuth,
})
```

### Supporting More Than Two Stages

The `parseStages` function returns only the first two stage names. If you need to support a three-stage build (e.g. `base` → `deps` → `app`), extend `stages` and update the `Build` method to call `buildAndPush` for each stage in order.

### Streaming Build Logs Over HTTP

Currently the Builder streams Docker output to `stdout`. To expose real-time build logs to callers, replace `streamJSON` with a chunked HTTP response using `http.Flusher`, writing each Docker event line directly to the `http.ResponseWriter`.

---

## Troubleshooting

| Symptom | Likely Cause | Fix |
|---|---|---|
| `docker client init: cannot connect to Docker` | Docker daemon not running or socket not accessible | Start Docker, or mount the socket into the container with `-v /var/run/docker.sock:/var/run/docker.sock` |
| `parse Dockerfile stages: expected at least 2 named FROM … AS stages` | Dockerfile missing stage names or has only one | Add `AS <name>` to both `FROM` lines — see [Dockerfile Reference](#dockerfile-reference) |
| `failed to extract source zip` | Uploaded file is not a valid zip | Ensure you're zipping the source directory, not a tarball or bare directory |
| `Dockerfile not found` | Neither the zip nor the `dockerfile` field contained a Dockerfile | Include a `Dockerfile` at the root of the zip, or upload one via the `dockerfile` form field |
| `docker build error: …` | Application code has a build error | Fix the build error in your application and re-submit |
| Build succeeds but image is not in the registry | `REGISTRY_HOST` points to the wrong address, or the registry is down | Check `REGISTRY_HOST` value and verify the Registry service is running |
