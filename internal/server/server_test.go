package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ricardoalcantara/notmuch-mcp/internal/config"
	"github.com/ricardoalcantara/notmuch-mcp/internal/smtpclient"
	"github.com/ricardoalcantara/notmuch-mcp/internal/smtptest"
)

const token = "sentinel-token-0123456789abcdef-0123456789"

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type fixture struct {
	smtp *smtptest.Server
	http *httptest.Server
	logs *syncBuffer
	now  *time.Time
	mu   sync.Mutex
}

func (f *fixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*f.now = f.now.Add(d)
}

func start(t *testing.T, opts smtptest.Options, change func(*config.Config)) *fixture {
	t.Helper()
	opts.Cert = smtptest.Issued(t, nil)
	f := &fixture{smtp: smtptest.Start(t, opts), logs: &syncBuffer{}}
	now := time.Now()
	f.now = &now
	cfg := &config.Config{
		Send:            true,
		Senders:         []config.Sender{account("personal", "sender@example.com", f.smtp, opts)},
		Token:           token,
		MaxMessageBytes: 1 << 20, MaxRecipients: 3, MaxSendsPerHour: 3, MaxPendingDrafts: 5,
	}
	if change != nil {
		change(cfg)
	}
	srv := New(cfg, "test", slog.New(slog.NewJSONHandler(f.logs, nil)))
	srv.now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return *f.now
	}
	f.http = httptest.NewServer(srv.Handler())
	t.Cleanup(f.http.Close)
	return f
}

// account returns one that sends through s, which was started with opts.
func account(name, address string, s *smtptest.Server, opts smtptest.Options) config.Sender {
	return config.Sender{Name: name, From: mail.Address{Address: address}, SMTP: smtpclient.Client{
		Host: "127.0.0.1", Port: s.Port, ImplicitTLS: opts.ImplicitTLS, RootCAs: opts.Cert.Pool(),
		Username: cmp.Or(opts.Username, "user"), Password: cmp.Or(opts.Password, "password"), Timeout: 5 * time.Second,
	}}
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (f *fixture) connect(t *testing.T) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: f.http.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return r.Content[0].(*mcp.TextContent).Text, r.IsError
}

func email() map[string]any {
	return map[string]any{"to": []string{"to@example.com"}, "subject": "Hello", "text": "Hi there"}
}

func prepare(t *testing.T, cs *mcp.ClientSession, args any) prepareOutput {
	t.Helper()
	text, isErr := call(t, cs, "prepare_email", args)
	if isErr {
		t.Fatal(text)
	}
	var out prepareOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// send sends from the first account.
func send(t *testing.T, cs *mcp.ClientSession, id string) (sendOutput, string, bool) {
	t.Helper()
	return sendFrom(t, cs, id, "sender@example.com")
}

func sendFrom(t *testing.T, cs *mcp.ClientSession, id, from string) (sendOutput, string, bool) {
	t.Helper()
	text, isErr := call(t, cs, "send_email", map[string]any{"id": id, "from": from})
	var out sendOutput
	json.Unmarshal([]byte(text), &out)
	return out, text, isErr
}

func TestPrepareThenSend(t *testing.T) {
	f := start(t, smtptest.Options{}, nil)
	cs := f.connect(t)
	args := email()
	args["bcc"] = []string{"hidden@example.com"}
	args["html"] = "<b>Hi there</b>"
	args["attachments"] = []map[string]any{{"filename": "a.txt", "content_type": "text/plain", "content_base64": base64.StdEncoding.EncodeToString([]byte("file"))}}
	p := prepare(t, cs, args)
	if f.smtp.Connections() != 0 {
		t.Fatal("prepare_email contacted the SMTP server")
	}
	if p.Preview.From != "sender@example.com" || p.Preview.Text != "Hi there" || p.Preview.HTML != "<b>Hi there</b>" ||
		p.Preview.Bcc[0] != "hidden@example.com" || p.Preview.Attachments[0].SizeBytes != 4 {
		t.Errorf("preview = %+v", p.Preview)
	}
	if left := time.Until(p.ExpiresAt); left < 29*time.Minute || left > 30*time.Minute {
		t.Errorf("expires in %v", left)
	}
	out, text, isErr := send(t, cs, p.ID)
	if isErr || out.Status != "accepted_by_server" {
		t.Fatal(text)
	}
	got := f.smtp.Messages()
	if len(got) != 1 || len(got[0].Data) != p.Preview.MessageBytes || !slices.Equal(got[0].To, []string{"to@example.com", "hidden@example.com"}) {
		t.Fatalf("received %+v", got)
	}

	if _, text, isErr := send(t, cs, p.ID); !isErr || !strings.Contains(text, "already used") || !strings.Contains(text, "accepted_by_server") {
		t.Errorf("second use: %s", text)
	}
	if n := f.smtp.Connections(); n != 1 {
		t.Errorf("%d connections", n)
	}
}

func TestSendTwiceAtOnce(t *testing.T) {
	f := start(t, smtptest.Options{}, nil)
	cs := f.connect(t)
	id := prepare(t, cs, email()).ID
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "send_email", Arguments: map[string]any{"id": id, "from": "sender@example.com"}})
		})
	}
	wg.Wait()
	if n := len(f.smtp.Messages()); n != 1 {
		t.Fatalf("%d messages", n)
	}
}

func TestExpiredAndUnknownIDs(t *testing.T) {
	f := start(t, smtptest.Options{}, nil)
	cs := f.connect(t)
	id := prepare(t, cs, email()).ID
	f.advance(30 * time.Minute)
	if _, text, isErr := send(t, cs, id); !isErr || !strings.Contains(text, "expired") {
		t.Errorf("expired: %s", text)
	}
	if _, text, isErr := send(t, cs, "made-up"); !isErr || !strings.Contains(text, "no prepared email") {
		t.Errorf("unknown: %s", text)
	}
	if f.smtp.Connections() != 0 {
		t.Error("contacted the SMTP server")
	}
}

func TestLimits(t *testing.T) {
	f := start(t, smtptest.Options{}, nil)
	cs := f.connect(t)

	many := email()
	many["cc"] = []string{"1@example.com", "2@example.com", "3@example.com"}
	if text, isErr := call(t, cs, "prepare_email", many); !isErr || !strings.Contains(text, "at most 3") {
		t.Errorf("recipients: %s", text)
	}
	big := email()
	big["text"] = strings.Repeat("a", 1<<20)
	if text, isErr := call(t, cs, "prepare_email", big); !isErr || !strings.Contains(text, "limit") {
		t.Errorf("size: %s", text)
	}
	for range 3 {
		if _, text, isErr := send(t, cs, prepare(t, cs, email()).ID); isErr {
			t.Fatal(text)
		}
	}
	id := prepare(t, cs, email()).ID
	if _, text, isErr := send(t, cs, id); !isErr || !strings.Contains(text, "hourly") {
		t.Errorf("rate: %s", text)
	}
	for range 4 {
		prepare(t, cs, email())
	}
	if text, isErr := call(t, cs, "prepare_email", email()); !isErr || !strings.Contains(text, "too many") {
		t.Errorf("pending: %s", text)
	}
	if n := len(f.smtp.Messages()); n != 3 {
		t.Errorf("%d messages", n)
	}
}

// The SDK caps requests at 4 MiB by default, which would make a larger
// configured message size useless.
func TestLargestMessageFitsInARequest(t *testing.T) {
	f := start(t, smtptest.Options{}, func(c *config.Config) { c.MaxMessageBytes = 10 << 20 })
	cs := f.connect(t)
	args := email()
	args["attachments"] = []map[string]any{{"filename": "a", "content_base64": base64.StdEncoding.EncodeToString(make([]byte, 7<<20))}}
	p := prepare(t, cs, args)
	if _, text, isErr := send(t, cs, p.ID); isErr {
		t.Fatal(text)
	}
	if got := f.smtp.Messages(); len(got) != 1 || len(got[0].Data) != p.Preview.MessageBytes {
		t.Fatal("the message did not arrive whole")
	}
}

func TestRequestTooLarge(t *testing.T) {
	f := start(t, smtptest.Options{}, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"x":"` + strings.Repeat("a", 4<<20) + `"}}`
	req, _ := http.NewRequest("POST", f.http.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d", resp.StatusCode)
	}
}

func TestFailedSends(t *testing.T) {
	for name, tc := range map[string]struct {
		opts   smtptest.Options
		status string
	}{
		"dropped in the middle": {smtptest.Options{Drop: smtptest.DuringContent}, "unknown_result"},
		"dropped at the end":    {smtptest.Options{Drop: smtptest.AfterContent}, "unknown_result"},
		"recipient refused":     {smtptest.Options{RejectRcpt: "to@example.com"}, "not_sent"},
	} {
		t.Run(name, func(t *testing.T) {
			f := start(t, tc.opts, nil)
			cs := f.connect(t)
			id := prepare(t, cs, email()).ID
			if out, text, isErr := send(t, cs, id); !isErr || out.Status != tc.status {
				t.Errorf("%s", text)
			}
			if _, text, isErr := send(t, cs, id); !isErr || !strings.Contains(text, tc.status) {
				t.Errorf("second use: %s", text)
			}
			if n := f.smtp.Connections(); n != 1 {
				t.Errorf("%d connections", n)
			}
		})
	}
}

// A client that gives up must not turn a send into an unknown result.
func TestClientDisconnectsWhileSending(t *testing.T) {
	hold := make(chan struct{})
	f := start(t, smtptest.Options{Hold: hold}, nil)
	cs := f.connect(t)
	id := prepare(t, cs, email()).ID
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cs.CallTool(ctx, &mcp.CallToolParams{Name: "send_email", Arguments: map[string]any{"id": id, "from": "sender@example.com"}})
	}()
	waitFor(t, func() bool { return slices.Contains(f.smtp.Commands(), "DATA") })
	cancel()
	<-done
	time.Sleep(50 * time.Millisecond)
	close(hold)
	waitFor(t, func() bool { return strings.Contains(f.logs.String(), `"status":"accepted_by_server"`) })
}

// The SDK does not pass a disconnection on today; this holds even if it does.
func TestCancelledCallStillSends(t *testing.T) {
	cert := smtptest.Issued(t, nil)
	opts := smtptest.Options{Cert: cert}
	srv := New(&config.Config{Send: true, Senders: []config.Sender{account("personal", "sender@example.com", smtptest.Start(t, opts), opts)},
		MaxMessageBytes: 1 << 20, MaxRecipients: 1, MaxSendsPerHour: 1, MaxPendingDrafts: 1,
	}, "test", slog.New(slog.DiscardHandler))
	_, p, err := srv.prepare(context.Background(), nil, prepareInput{To: []string{"to@example.com"}, Subject: "s", Text: "t"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r, out, err := srv.send(ctx, nil, sendInput{ID: p.ID, From: "sender@example.com"}); err != nil || r != nil || out.Status != "accepted_by_server" {
		t.Fatalf("%+v %+v %v", r, out, err)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func TestToolDescriptions(t *testing.T) {
	cs := start(t, smtptest.Options{}, nil).connect(t)
	r, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Tools) != 2 {
		t.Fatalf("%d tools", len(r.Tools))
	}
	for _, tool := range r.Tools {
		schema, _ := json.Marshal(tool.InputSchema)
		var s struct {
			Properties map[string]any
			Required   []string
		}
		json.Unmarshal(schema, &s)
		switch tool.Name {
		case "send_email":
			if !strings.Contains(tool.Description, "explicitly approved") || !strings.Contains(tool.Description, "never changes the account") {
				t.Errorf("%s: %s", tool.Name, tool.Description)
			}
			// Some clients let the user edit a call that has a recipient, a subject
			// and a text before they approve it, so there must be nothing else.
			slices.Sort(s.Required)
			if len(s.Properties) != 2 || !slices.Equal(s.Required, []string{"from", "id"}) {
				t.Errorf("%s: %s", tool.Name, schema)
			}
			if tool.Annotations.ReadOnlyHint || tool.Annotations.IdempotentHint || !*tool.Annotations.DestructiveHint {
				t.Errorf("annotations = %+v", tool.Annotations)
			}
		case "prepare_email":
			if s.Properties["from"] != nil || s.Properties["sender"] != nil {
				t.Error("the agent can choose the sender")
			}
			slices.Sort(s.Required)
			if !slices.Equal(s.Required, []string{"subject", "text"}) {
				t.Errorf("required = %q", s.Required)
			}
		}
	}
}

func TestToken(t *testing.T) {
	f := start(t, smtptest.Options{}, nil)
	for name, header := range map[string]string{
		"missing":      "",
		"wrong":        "Bearer " + strings.Repeat("x", len(token)),
		"prefix":       "Bearer " + token[:len(token)-1],
		"longer":       "Bearer " + token + "x",
		"empty":        "Bearer ",
		"other scheme": "Basic " + token,
		"bare token":   token,
	} {
		for _, path := range []string{"/mcp", "/", "/other", "/health/x"} {
			req, _ := http.NewRequest("POST", f.http.URL+path, strings.NewReader("{}"))
			if header != "" {
				req.Header.Set("Authorization", header)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != "Bearer" || string(body) != "unauthorized\n" {
				t.Errorf("%s %s: %d %q", name, path, resp.StatusCode, body)
			}
		}
	}
}

func TestHealth(t *testing.T) {
	f := start(t, smtptest.Options{}, nil)
	resp, err := http.Get(f.http.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "ok\n" {
		t.Errorf("%d %q", resp.StatusCode, body)
	}
	if f.smtp.Connections() != 0 {
		t.Error("the health check contacted the SMTP server")
	}
}

func TestHostAndOrigin(t *testing.T) {
	status := func(f *fixture, host, origin string) int {
		req, _ := http.NewRequest("POST", f.http.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	closed := start(t, smtptest.Options{}, nil)
	open := start(t, smtptest.Options{}, func(c *config.Config) { c.AllowedHosts = []string{"mail.example.com"} })
	for _, tc := range []struct {
		name         string
		f            *fixture
		host, origin string
		forbidden    bool
	}{
		{"default, localhost", closed, "localhost:1", "", false},
		{"default, other host", closed, "mail.example.com", "", true},
		{"allowed host", open, "mail.example.com", "", false},
		{"allowed host with port", open, "Mail.Example.com:8443", "", false},
		{"allowed list, localhost", open, "127.0.0.1:1", "", false},
		{"allowed list, other host", open, "evil.example.com", "", true},
		{"another site", open, "mail.example.com", "https://evil.example.com", true},
	} {
		if got := status(tc.f, tc.host, tc.origin); (got == http.StatusForbidden) != tc.forbidden || got == http.StatusUnauthorized {
			t.Errorf("%s: %d", tc.name, got)
		}
	}
}

func TestLogsNeverHaveSecretsOrContent(t *testing.T) {
	f := start(t, smtptest.Options{Username: "sentinel-user", Password: "sentinel-password", RejectRcpt: "sentinel-refused@example.com"},
		func(c *config.Config) { c.Senders[0].Name = "sentinel-account" })
	cs := f.connect(t)
	args := map[string]any{
		"to": []string{"sentinel-to@example.com"}, "bcc": []string{"sentinel-bcc@example.com"},
		"subject": "sentinel-subject", "text": "sentinel-text", "html": "<p>sentinel-html</p>",
		"attachments": []map[string]any{{"filename": "sentinel-file.txt", "content_base64": base64.StdEncoding.EncodeToString([]byte("sentinel-attachment"))}},
	}
	p := prepare(t, cs, args)
	if _, text, isErr := send(t, cs, p.ID); isErr {
		t.Fatal(text)
	}
	args["to"] = []string{"sentinel-refused@example.com"}
	send(t, cs, prepare(t, cs, args).ID)
	args["subject"] = "sentinel-subject\r\nBcc: x@example.com"
	call(t, cs, "prepare_email", args)
	call(t, cs, "prepare_email", map[string]any{"subject": 1, "text": "sentinel-text", "sentinel-field": 1})
	args["account"] = "sentinel-other"
	call(t, cs, "prepare_email", args)
	call(t, cs, "send_email", map[string]any{"id": "sentinel-id", "from": "sentinel-from@example.com"})
	args["to"], args["subject"] = []string{"sentinel-to@example.com"}, "sentinel-subject"
	delete(args, "account")
	sendFrom(t, cs, prepare(t, cs, args).ID, "sentinel-from@example.com")
	req, _ := http.NewRequest("GET", f.http.URL+"/sentinel-path", nil)
	req.Header.Set("Authorization", "Bearer sentinel-wrong-token")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}

	logs := f.logs.String()
	for _, want := range []string{"email prepared", "email rejected", "send finished", "send refused", "another sender", "unauthorized request", `"smtp_code":550`} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log has no %q:\n%s", want, logs)
		}
	}
	for _, secret := range []string{"sentinel", token, p.ID, base64.StdEncoding.EncodeToString([]byte("sentinel-attachment"))} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log contains %q:\n%s", secret, logs)
		}
	}
}
