package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Handler serves /mcp, which needs the token, and /health, which does not.
func (s *Server) Handler() http.Handler {
	ms := s.mcpServer()
	endpoint := http.Handler(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return ms }, &mcp.StreamableHTTPOptions{
		// Every request stands alone. Drafts belong to the process, so they
		// survive a client that reconnects between preparing and sending.
		Stateless:    true,
		JSONResponse: true,
		// An email to send is base64 inside JSON: about the size of the
		// encoded message, plus the escaping of the text. MaxMessageBytes is
		// zero when the server only reads.
		MaxRequestBodyBytes: 2*int64(s.cfg.MaxMessageBytes) + 1<<20,
		// The default check only accepts localhost on a loopback connection,
		// so a list of allowed hosts replaces it.
		DisableLocalhostProtection: len(s.cfg.AllowedHosts) > 0,
	}))
	if len(s.cfg.AllowedHosts) > 0 {
		endpoint = s.allowHosts(endpoint)
	}
	endpoint = keepConnection(http.NewCrossOriginProtection().Handler(endpoint))

	private := http.NewServeMux()
	private.Handle("/mcp", endpoint)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	mux.Handle("/", s.requireToken(private))
	return mux
}

type connectionKey struct{}

// keepConnection lets a tool notice that its client left. The context that the
// SDK gives to a tool has the values of the request, but does not end with it.
func keepConnection(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), connectionKey{}, r.Context())))
	})
}

// whileConnected returns a copy of the context of a tool that also ends when
// the client leaves. It is only for tools that can be interrupted.
func whileConnected(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if connection, ok := ctx.Value(connectionKey{}).(context.Context); ok {
		context.AfterFunc(connection, cancel)
	}
	return ctx, cancel
}

func (s *Server) requireToken(next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(s.cfg.Token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(token))
		// Hashing first makes the comparison independent of the length too.
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 || !strings.EqualFold(scheme, "Bearer") {
			s.log.Warn("unauthorized request")
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) allowHosts(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.ToLower(strings.Trim(host, "[]"))
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) && !slices.Contains(s.cfg.AllowedHosts, host) {
			http.Error(w, "forbidden host; see ALLOWED_HOSTS", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
