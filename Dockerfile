# =============================================================================
# Builder service — production image
# =============================================================================
FROM golang:1.25.1-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /builder ./main.go

# ── final minimal image ───────────────────────────────────────────────────────
FROM alpine:3.20

RUN apk add --no-cache ca-certificates

COPY --from=build /builder /usr/local/bin/builder

EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/builder"]
