FROM golang:1.27-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /notmuch-mcp ./cmd/notmuch-mcp

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /notmuch-mcp /notmuch-mcp
COPY LICENSE /LICENSE
# Any other uid and gid work too: docker run --user, or user: in compose.
USER 10001:10001
# Inside a container, loopback is not reachable from outside.
ENV LISTEN_ADDR=0.0.0.0
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["/notmuch-mcp", "health"]
ENTRYPOINT ["/notmuch-mcp"]
