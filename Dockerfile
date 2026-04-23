# syntax=docker/dockerfile:1.7
#
# SuperCool Finances ledger — production image.
#
# Platform is pinned to linux/arm64 explicitly: production runs on ECS Fargate
# on Graviton (see DESIGN.md §9). A silent amd64 build on an ARM task fails at
# task start, which is the kind of deployment footgun worth pre-empting.

# ---- build stage -----------------------------------------------------------
FROM --platform=linux/arm64 golang:1.26-alpine AS build

WORKDIR /src

# Cache go.mod/go.sum separately so dependency downloads are cached across
# source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Static binary: CGO disabled, symbols/debug info stripped (-s -w), build
# paths trimmed out of the binary for reproducibility (-trimpath).
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
    go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api

# ---- runtime stage ---------------------------------------------------------
# distroless: no shell, no package manager, tiny attack surface. The :nonroot
# tag runs as uid/gid 65532 by default.
FROM --platform=linux/arm64 gcr.io/distroless/static-debian12:nonroot

WORKDIR /app

COPY --from=build /out/api /app/api

USER nonroot:nonroot

EXPOSE 8080

# No CMD — all runtime configuration comes from env (see cmd/api/main.go
# loadConfig). Defaults: PORT=8080, LOG_LEVEL=info, LOG_FORMAT=json.
ENTRYPOINT ["/app/api"]
