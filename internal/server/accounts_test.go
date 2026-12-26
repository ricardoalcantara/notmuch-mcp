package server

import (
	"context"
	"encoding/json"
	"net/mail"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ricardoalcantara/notmuch-mcp/internal/config"
	"github.com/ricardoalcantara/notmuch-mcp/internal/smtptest"
)

// startTwo offers the accounts "personal" and "bridge". Each one has a server,
// credentials and a certificate authority that the other one cannot use.
func startTwo(t *testing.T, personal, bridge smtptest.Options, change func(*config.Config)) (*fixture, *smtptest.Server) {
	t.Helper()
	bridge.Cert = smtptest.SelfSigned(t)
	bridge.Username, bridge.Password = "bridge-user", "bridge-password"
	second := smtptest.Start(t, bridge)
	personal.ImplicitTLS = true
	f := start(t, personal, func(c *config.Config) {
		b := account("bridge", "me@example.org", second, bridge)
		b.From.Name = "Me"
		c.Senders = append(c.Senders, b)
		if change != nil {
			change(c)
		}
	})
	return f, second
}

func from(account string) map[string]any {
	args := email()
	args["account"] = account
	return args
}

func TestEachAccountUsesItsOwnServer(t *testing.T) {
	f, second := startTwo(t, smtptest.Options{}, smtptest.Options{}, nil)
	cs := f.connect(t)
	// Both are prepared before any is sent, and sent in the opposite order.
	personal, bridge := prepare(t, cs, from("personal")), prepare(t, cs, from("bridge"))
	if f.smtp.Connections()+second.Connections() != 0 {
		t.Error("prepare_email contacted an SMTP server")
	}
	if p := personal.Preview; p.Account != "personal" || p.From != "sender@example.com" {
		t.Errorf("preview = %+v", p)
	}
	if p := bridge.Preview; p.Account != "bridge" || p.From != "Me <me@example.org>" {
		t.Errorf("preview = %+v", p)
	}
	if _, text, isErr := sendFrom(t, cs, bridge.ID, "me@example.org"); isErr {
		t.Fatal(text)
	}
	if _, text, isErr := send(t, cs, personal.ID); isErr {
		t.Fatal(text)
	}
	for name, tc := range map[string]struct {
		server         *smtptest.Server
		address, field string
	}{
		"personal": {f.smtp, "sender@example.com", "<sender@example.com>"},
		"bridge":   {second, "me@example.org", `"Me" <me@example.org>`},
	} {
		got := tc.server.Messages()
		if len(got) != 1 || tc.server.Connections() != 1 {
			t.Fatalf("%s: %d messages, %d connections", name, len(got), tc.server.Connections())
		}
		m, err := mail.ReadMessage(strings.NewReader(string(got[0].Data)))
		if err != nil {
			t.Fatal(err)
		}
		if got[0].From != tc.address || m.Header.Get("From") != tc.field {
			t.Errorf("%s: envelope %q, header %q", name, got[0].From, m.Header.Get("From"))
		}
	}
}

func TestAccountMustBeChosen(t *testing.T) {
	f, second := startTwo(t, smtptest.Options{}, smtptest.Options{}, nil)
	cs := f.connect(t)
	missing := email()
	for name, args := range map[string]map[string]any{"missing": missing, "empty": from(""), "unknown": from("sentinel"),
		"other case": from("Bridge"), "address": from("me@example.org"), "any address": from("someone@example.net")} {
		text, isErr := call(t, cs, "prepare_email", args)
		if !isErr || !strings.Contains(text, `"personal", "bridge"`) || !strings.Contains(text, "Ask the user") || strings.Contains(text, "sentinel") {
			t.Errorf("%s: %s", name, text)
		}
	}
	if f.smtp.Connections()+second.Connections() != 0 {
		t.Error("contacted an SMTP server")
	}
}

func TestOnlyAccountIsOptional(t *testing.T) {
	f := start(t, smtptest.Options{}, nil)
	cs := f.connect(t)
	for name, args := range map[string]map[string]any{"missing": email(), "empty": from(""), "named": from("personal")} {
		if p := prepare(t, cs, args).Preview; p.Account != "personal" || p.From != "sender@example.com" {
			t.Errorf("%s: %+v", name, p)
		}
	}
	// A wrong name is a mistake even when there is nothing to choose.
	if text, isErr := call(t, cs, "prepare_email", from("bridge")); !isErr || !strings.Contains(text, `"personal"`) || !strings.Contains(text, "Ask the user") {
		t.Error(text)
	}
}

func TestFailureDoesNotUseAnotherAccount(t *testing.T) {
	for name, tc := range map[string]struct {
		opts   smtptest.Options
		change func(*config.Config)
		status string
	}{
		"no connection":     {smtptest.Options{Drop: smtptest.OnConnect}, nil, "not_sent"},
		"recipient refused": {smtptest.Options{RejectRcpt: "to@example.com"}, nil, "not_sent"},
		"dropped midway":    {smtptest.Options{Drop: smtptest.AfterContent}, nil, "unknown_result"},
		// The other account has the password that works.
		"password of the other": {smtptest.Options{}, func(c *config.Config) { c.Senders[1].SMTP.Password = c.Senders[0].SMTP.Password }, "not_sent"},
		// The authority that vouches for this server is trusted only by the
		// other account, or by none.
		"authority of the other": {smtptest.Options{}, func(c *config.Config) { c.Senders[1].SMTP.RootCAs = c.Senders[0].SMTP.RootCAs }, "not_sent"},
		"system authorities":     {smtptest.Options{}, func(c *config.Config) { c.Senders[1].SMTP.RootCAs = nil }, "not_sent"},
	} {
		t.Run(name, func(t *testing.T) {
			f, second := startTwo(t, smtptest.Options{}, tc.opts, tc.change)
			cs := f.connect(t)
			id := prepare(t, cs, from("bridge")).ID
			if out, text, isErr := sendFrom(t, cs, id, "me@example.org"); !isErr || out.Status != tc.status {
				t.Error(text)
			}
			if _, text, isErr := sendFrom(t, cs, id, "me@example.org"); !isErr || !strings.Contains(text, "already used") {
				t.Errorf("second use: %s", text)
			}
			if second.Connections() != 1 || len(second.Messages()) != 0 || f.smtp.Connections() != 0 {
				t.Errorf("%d connections and %d messages, and %d connections to the other server", second.Connections(), len(second.Messages()), f.smtp.Connections())
			}
			// The other account still works.
			if _, text, isErr := send(t, cs, prepare(t, cs, from("personal")).ID); isErr {
				t.Error(text)
			}
		})
	}
}

// The sender in the call is what the person who confirms it sees.
func TestSenderMustBeTheOneInThePreview(t *testing.T) {
	f, second := startTwo(t, smtptest.Options{}, smtptest.Options{}, func(c *config.Config) { c.MaxSendsPerHour, c.MaxPendingDrafts = 100, 100 })
	cs := f.connect(t)
	for name, wrong := range map[string]string{"other account": "sender@example.com", "empty": "", "unknown": "someone@example.net",
		"account name": "bridge", "other name": "Someone <me@example.org>", "space": " me@example.org", "both": "me@example.org, sender@example.com"} {
		id := prepare(t, cs, from("bridge")).ID
		out, text, isErr := sendFrom(t, cs, id, wrong)
		if !isErr || out.Status != "not_sent" || !strings.Contains(out.Detail, "Tell the user") || strings.Contains(text, "me@example.org") {
			t.Errorf("%s: %s", name, text)
		}
		// The confirmation was for something else, so the id is spent.
		if _, text, isErr := sendFrom(t, cs, id, "me@example.org"); !isErr || !strings.Contains(text, "already used") || !strings.Contains(text, "not_sent") {
			t.Errorf("%s, second use: %s", name, text)
		}
	}
	id := prepare(t, cs, from("bridge")).ID
	if r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "send_email", Arguments: map[string]any{"id": id}}); err == nil && !r.IsError {
		t.Error("sent without a sender")
	}
	if f.smtp.Connections()+second.Connections() != 0 {
		t.Fatal("contacted an SMTP server")
	}

	// The address, or the whole sender as the preview shows it.
	for _, right := range []string{"me@example.org", "Me <me@example.org>"} {
		if _, text, isErr := sendFrom(t, cs, prepare(t, cs, from("bridge")).ID, right); isErr {
			t.Errorf("%s: %s", right, text)
		}
	}
	if len(second.Messages()) != 2 || f.smtp.Connections() != 0 {
		t.Error("wrong server")
	}
}

func TestHourlyLimitIsShared(t *testing.T) {
	f, second := startTwo(t, smtptest.Options{}, smtptest.Options{}, nil)
	cs := f.connect(t)
	for _, account := range []string{"personal", "bridge", "personal"} {
		p := prepare(t, cs, from(account))
		if _, text, isErr := sendFrom(t, cs, p.ID, p.Preview.From); isErr {
			t.Fatal(text)
		}
	}
	for _, account := range []string{"personal", "bridge"} {
		p := prepare(t, cs, from(account))
		if _, text, isErr := sendFrom(t, cs, p.ID, p.Preview.From); !isErr || !strings.Contains(text, "hourly") {
			t.Errorf("%s: %s", account, text)
		}
	}
	if len(f.smtp.Messages()) != 2 || len(second.Messages()) != 1 {
		t.Error("wrong number of messages")
	}
}

func TestDescriptionHasTheAccounts(t *testing.T) {
	two, _ := startTwo(t, smtptest.Options{}, smtptest.Options{}, nil)
	one := start(t, smtptest.Options{}, nil)
	for name, tc := range map[string]struct {
		f         *fixture
		want, not []string
	}{
		"two": {two, []string{`"personal" (sender@example.com)`, `"bridge" (me@example.org)`, "required", "The user chooses", "Never infer it", "ask them before"}, nil},
		"one": {one, []string{`"personal" (sender@example.com)`}, []string{"required", "bridge", "ask them before"}},
	} {
		r, err := tc.f.connect(t).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(r.Tools, func(tool *mcp.Tool) bool { return tool.Name == "prepare_email" })
		for _, want := range tc.want {
			if !strings.Contains(r.Tools[i].Description, want) {
				t.Errorf("%s: no %q in %s", name, want, r.Tools[i].Description)
			}
		}
		for _, not := range tc.not {
			if strings.Contains(r.Tools[i].Description, not) {
				t.Errorf("%s: %q in %s", name, not, r.Tools[i].Description)
			}
		}
		schema, err := json.Marshal(r.Tools[i].InputSchema)
		if err != nil || !strings.Contains(string(schema), "that the user chose") {
			t.Errorf("%s: %s, %v", name, schema, err)
		}
	}
}
