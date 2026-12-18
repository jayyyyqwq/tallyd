# syntax=docker/dockerfile:1

# ---- build stage ----
FROM golang:1.27-alpine AS build
WORKDIR /src

# Module files first so the download layer is cached.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOMAXPROCS=2 go build -p 2 -trimpath -ldflags="-s -w" -o /out/tallyd ./cmd/tallyd

# ---- runtime stage ----
FROM alpine:3.25
RUN adduser -D -u 10001 app

COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/tallyd /usr/local/bin/tallyd

USER app
EXPOSE 8080
ENTRYPOINT ["tallyd"]
CMD ["serve"]
