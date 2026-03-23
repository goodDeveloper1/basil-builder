# =============================================================================
# Basil Builder — Example Application Dockerfile
#
# This file demonstrates the two-stage build pattern used by the Builder service.
#
#   Stage 1 — "deps"   : Install dependencies only.
#                        The Builder will checkpoint the image at this stage so
#                        that subsequent builds can resume from a warm layer
#                        cache without re-installing dependencies.
#
#   Stage 2 — "final"  : Copy application source and build the final artifact.
#                        This is the stage that ends up running in a Worker.
#
# When submitting a build, pass:
#   stage=deps     → tells the Builder to create a checkpoint at the deps stage
# =============================================================================

# ── Stage 1: dependency installation (checkpoint stage) ──────────────────────
FROM node:22-alpine AS deps

WORKDIR /app

# Copy only the dependency manifests first so Docker (and the Builder) can
# cache this layer aggressively.
COPY package.json package-lock.json ./
RUN npm ci --omit=dev

# ── Stage 2: final runnable image ─────────────────────────────────────────────
FROM deps AS final

# Copy application source on top of the dependency layer
COPY . .

EXPOSE 3000
CMD ["node", "server.js"]
