FROM golang:1.27-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /notmuch-mcp ./cmd/notmuch-mcp

FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends notmuch ca-certificates \
 && rm -rf /var/lib/apt/lists/* /var/cache/debconf/* /var/log/*
COPY notmuch-config /etc/notmuch-config
COPY LICENSE /LICENSE
COPY --from=build /notmuch-mcp /usr/local/bin/notmuch-mcp
# Any other uid and gid work too: docker run --user, or user: in compose.
USER 10001:10001
# Inside a container, loopback is not reachable from outside. NOTMUCH_CONFIG is
# not set here, because setting it turns reading on.
ENV LISTEN_ADDR=0.0.0.0 HOME=/tmp
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["notmuch-mcp", "health"]
ENTRYPOINT ["notmuch-mcp"]
