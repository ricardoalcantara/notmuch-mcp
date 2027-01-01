package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ricardoalcantara/notmuch-mcp/internal/hosttest"
	"github.com/ricardoalcantara/notmuch-mcp/internal/imaptest"
	"github.com/ricardoalcantara/notmuch-mcp/internal/nmtest"
	"github.com/ricardoalcantara/notmuch-mcp/internal/smtptest"
)

const token = "0123456789abcdef0123456789abcdef"

type bearer struct{}

func (bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultTransport.RoundTrip(r)
}

// program returns the command that runs the server with the settings, the files
// in dir and the mail in store. It builds the program, or uses the image named
// by E2E_IMAGE, with its default notmuch configuration.
func program(t *testing.T, dir string, store *nmtest.Store, env map[string]string) func(args ...string) *exec.Cmd {
	t.Helper()
	image := os.Getenv("E2E_IMAGE")
	if image == "" {
		return func(args ...string) *exec.Cmd {
			cmd := exec.Command(binary(t), args...)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
			for k, v := range env {
				cmd.Env = append(cmd.Env, k+"="+strings.NewReplacer("DIR", dir, "/etc/notmuch-config", store.Config).Replace(v))
			}
			return cmd
		}
	}
	return func(args ...string) *exec.Cmd {
		run := []string{"run", "--rm", "--network", "host", "--read-only", "--tmpfs", "/tmp", "--cap-drop", "ALL", "--ulimit", "core=0",
			"--security-opt", "no-new-privileges", "--user", "12345:23456", "-v", dir + ":/files:ro"}
		for k, v := range env {
			run = append(run, "-e", k+"="+strings.ReplaceAll(v, "DIR", "/files"))
			switch k {
			case "NOTMUCH_CONFIG":
				run = append(run, "-v", store.Dir+":/mail:ro")
			case "SYNC_DIR":
				run = append(run, "-v", strings.ReplaceAll(v, "DIR", dir)+":"+strings.ReplaceAll(v, "DIR", "/files"))
			}
		}
		return exec.Command("docker", append(append(run, image), args...)...)
	}
}

var build sync.Once
var built string

func binary(t *testing.T) string {
	t.Helper()
	build.Do(func() {
		built = filepath.Join(buildDir, "notmuch-mcp")
		if out, err := exec.Command("go", "build", "-o", built, ".").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	})
	return built
}

var buildDir string

func TestMain(m *testing.M) {
	var err error
	if buildDir, err = os.MkdirTemp("", "notmuch-mcp"); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(buildDir)
	os.Exit(code)
}

const billMail = "From: shop@example.com\nSubject: bill\nMessage-ID: <bill@example.com>\nDate: Mon, 02 Mar 2026 10:00:00 +0000\n\nPay.\n"

// mailStore returns an indexed store with one message, and another one in the
// folder of an account. The image indexes it
// with its own notmuch.
func mailStore(t *testing.T) *nmtest.Store {
	t.Helper()
	mail := nmtest.Mail{ID: "a@example.com", Subject: "=?utf-8?q?Reuni=C3=A3o?=", Date: nmtest.Epoch,
		Headers: "Content-Type: text/html; charset=utf-8\n", Body: "<p>Amanhã às <b>dez</b></p>\n"}
	image := os.Getenv("E2E_IMAGE")
	if image == "" {
		s := nmtest.New(t)
		s.Write(mail)
		s.AddTo("account/Bills", billMail)
		s.Index()
		return s
	}
	s := nmtest.NewMaildir(t)
	s.Write(mail)
	s.AddTo("account/Bills", billMail)
	out, err := exec.Command("docker", "run", "--rm", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "-v", s.Dir+":/mail",
		"-e", "NOTMUCH_CONFIG=/etc/notmuch-config", "--entrypoint", "notmuch", image, "new", "--quiet").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return s
}

// freePort returns one that nothing else takes before the server starts: it is
// below the range that systems use for connections and for port 0.
func freePort(t *testing.T) string {
	t.Helper()
	for range 100 {
		port := strconv.Itoa(20000 + rand.IntN(10000))
		if l, err := net.Listen("tcp", "127.0.0.1:"+port); err == nil {
			l.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return ""
}

func setup(t *testing.T) (*smtptest.Server, string, map[string]string, string) {
	t.Helper()
	cert := smtptest.SelfSigned(t)
	smtp := smtptest.Start(t, smtptest.Options{Cert: cert})
	dir := t.TempDir()
	for name, content := range map[string]string{
		"ca.pem": string(cert.CAPEM), "username": "user\n", "password": "password\n", "token": token + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	port := freePort(t)
	return smtp, dir, map[string]string{
		"SMTP_HOST": "127.0.0.1", "SMTP_PORT": strconv.Itoa(smtp.Port), "SMTP_TLS": "starttls", "SMTP_CA_FILE": "DIR/ca.pem",
		"SMTP_USERNAME_FILE": "DIR/username", "SMTP_PASSWORD_FILE": "DIR/password", "AUTH_TOKEN_FILE": "DIR/token",
		"MAIL_FROM": "sender@example.com", "LISTEN_ADDR": "127.0.0.1", "LISTEN_PORT": port,
		"NOTMUCH_CONFIG": "/etc/notmuch-config",
	}, "http://127.0.0.1:" + port
}

// run starts the server, waits until it is healthy and connects to it. The
// function it returns stops the server and gives its log.
func run(t *testing.T, command func(args ...string) *exec.Cmd, url string) (*mcp.ClientSession, func() string) {
	t.Helper()
	cmd := command()
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() string {
		once.Do(func() {
			if runtime.GOOS == "windows" {
				cmd.Process.Kill()
				cmd.Wait()
				return
			}
			cmd.Process.Signal(syscall.SIGTERM)
			timer := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
			defer timer.Stop()
			if err := cmd.Wait(); err != nil {
				t.Errorf("did not stop cleanly: %v", err)
			}
		})
		return logs.String()
	}
	t.Cleanup(func() { stop() })

	for range 200 {
		if resp, err := http.Get(url + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil).Connect(context.Background(),
					&mcp.StreamableClientTransport{Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearer{}}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cs.Close() })
				return cs, stop
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the server did not start:\n%s", stop())
	return nil, nil
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, out any) {
	t.Helper()
	r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil || r.IsError {
		t.Fatalf("%s: %v %+v", tool, err, r)
	}
	if err := json.Unmarshal([]byte(r.Content[0].(*mcp.TextContent).Text), out); err != nil {
		t.Fatal(err)
	}
}

// Search, read, prepare and send.
func TestEndToEnd(t *testing.T) {
	smtp, dir, env, url := setup(t)
	command := program(t, dir, mailStore(t), env)
	cs, stop := run(t, command, url)
	if out, err := command("health").CombinedOutput(); err != nil {
		t.Errorf("health command: %v\n%s", err, out)
	}
	resp, err := http.Post(url+"/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without a token: %d", resp.StatusCode)
	}

	var found struct {
		Threads []struct {
			ThreadID string `json:"thread_id"`
			Subject  string
		}
	}
	call(t, cs, "search_email", map[string]any{"query": "subject:reunião and date:2026-03-01..2026-03-01"}, &found)
	if len(found.Threads) != 1 || found.Threads[0].Subject != "Reunião" {
		t.Fatalf("%+v", found)
	}
	type message struct {
		MessageID string `json:"message_id"`
		Text      string
	}
	var thread struct{ Messages []message }
	call(t, cs, "read_thread", map[string]any{"thread_id": found.Threads[0].ThreadID}, &thread)
	if len(thread.Messages) != 1 || thread.Messages[0].Text != "Amanhã às dez" {
		t.Fatalf("%+v", thread)
	}
	var single message
	call(t, cs, "read_email", map[string]any{"message_id": thread.Messages[0].MessageID}, &single)
	if single != thread.Messages[0] {
		t.Errorf("%+v", single)
	}

	var prepared struct{ ID string }
	call(t, cs, "prepare_email", map[string]any{"to": []string{"to@example.com"}, "subject": "Olá", "text": single.Text}, &prepared)
	if n := len(smtp.Messages()); n != 0 {
		t.Errorf("%d messages before send_email", n)
	}
	var sent struct{ Status string }
	call(t, cs, "send_email", map[string]any{"id": prepared.ID, "from": "sender@example.com"}, &sent)
	if n := len(smtp.Messages()); n != 1 || sent.Status != "accepted_by_server" {
		t.Errorf("%d messages, %+v", n, sent)
	}
	if logs := stop(); runtime.GOOS != "windows" && !strings.Contains(logs, "shutting down") {
		t.Errorf("log:\n%s", logs)
	}
}

// withSenders replaces the only account to send from by two, each with its own
// server and credentials. The first one trusts the system's authorities, which
// here are only the one of its server, and the second one trusts its own file.
func withSenders(t *testing.T, dir string, env map[string]string) (personal, bridge *smtptest.Server, both map[string]string) {
	t.Helper()
	system, own := smtptest.Issued(t, nil), smtptest.SelfSigned(t)
	personal = smtptest.Start(t, smtptest.Options{Cert: system, ImplicitTLS: true, Username: "first", Password: "first-password"})
	bridge = smtptest.Start(t, smtptest.Options{Cert: own, Username: "second", Password: "second-password"})
	secrets := dir
	if os.Getenv("E2E_IMAGE") != "" {
		secrets = "/files"
	}
	accounts, err := json.Marshal(map[string]any{"accounts": []any{
		map[string]any{"name": "personal", "host": "127.0.0.1", "port": personal.Port, "tls": "tls", "from": "me@example.com",
			"username_file": secrets + "/first_username", "password_file": secrets + "/first_password"},
		map[string]any{"name": "bridge", "host": "127.0.0.1", "port": bridge.Port, "tls": "starttls", "from": "me@example.org", "ca_file": secrets + "/own.pem",
			"username_file": secrets + "/second_username", "password_file": secrets + "/second_password"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"system.pem": string(system.CAPEM), "own.pem": string(own.CAPEM), "smtp-accounts.json": string(accounts),
		"first_username": "first\n", "first_password": "first-password\n", "second_username": "second\n", "second_password": "second-password\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env = with(without(env, "SMTP_", "MAIL_"), "SMTP_ACCOUNTS_FILE", "DIR/smtp-accounts.json")
	return personal, bridge, with(env, "SSL_CERT_FILE", "DIR/system.pem")
}

// Prepare and send from two accounts of the same process.
func TestTwoSendersEndToEnd(t *testing.T) {
	_, dir, env, url := setup(t)
	personal, bridge, env := withSenders(t, dir, without(env, "NOTMUCH_"))
	cs, _ := run(t, program(t, dir, nmtest.NewMaildir(t), env), url)
	for account, tc := range map[string]struct {
		server *smtptest.Server
		from   string
	}{"personal": {personal, "me@example.com"}, "bridge": {bridge, "me@example.org"}} {
		var prepared struct {
			ID      string
			Preview struct{ Account, From string }
		}
		call(t, cs, "prepare_email", map[string]any{"account": account, "to": []string{"to@example.com"}, "subject": "Hi", "text": "Hi"}, &prepared)
		if prepared.Preview.Account != account || prepared.Preview.From != tc.from || len(tc.server.Messages()) != 0 {
			t.Errorf("%s: %+v", account, prepared)
		}
		var sent struct{ Status string }
		call(t, cs, "send_email", map[string]any{"id": prepared.ID, "from": tc.from}, &sent)
		if got := tc.server.Messages(); sent.Status != "accepted_by_server" || len(got) != 1 || got[0].From != tc.from {
			t.Errorf("%s: %+v, received %+v", account, sent, got)
		}
	}
	r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "prepare_email",
		Arguments: map[string]any{"to": []string{"to@example.com"}, "subject": "Hi", "text": "Hi"}})
	if err != nil || !r.IsError || !strings.Contains(r.Content[0].(*mcp.TextContent).Text, `"personal", "bridge"`) {
		t.Errorf("without an account: %+v, %v", r, err)
	}
}

// withTrash adds an account with its own server to the settings.
func withTrash(t *testing.T, dir string, store *nmtest.Store, env map[string]string) (*imaptest.Server, map[string]string) {
	t.Helper()
	cert := smtptest.SelfSigned(t)
	imap := imaptest.Start(t, imaptest.Options{Cert: cert, Caps: "MOVE UIDPLUS", Strict: true})
	imap.Folder("Trash", `\Trash`)
	imap.Add("Bills", billMail)
	secrets, mail := dir, store.Dir
	if os.Getenv("E2E_IMAGE") != "" {
		secrets, mail = "/files", "/mail"
	}
	accounts, err := json.Marshal(map[string]any{"accounts": []any{map[string]any{"name": "account", "maildir": mail + "/account",
		"host": "127.0.0.1", "port": imap.Port, "tls": "tls", "ca_file": secrets + "/imap_ca.pem",
		"username_file": secrets + "/imap_username", "password_file": secrets + "/imap_password"}}})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"imap_ca.pem": string(cert.CAPEM), "imap_username": imaptest.Username + "\n",
		"imap_password": imaptest.Password + "\n", "accounts.json": string(accounts)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return imap, with(env, "IMAP_ACCOUNTS_FILE", "DIR/accounts.json")
}

// Search, prepare and move to the trash.
func TestTrashEndToEnd(t *testing.T) {
	_, dir, env, url := setup(t)
	store := mailStore(t)
	imap, env := withTrash(t, dir, store, without(env, "SMTP_", "MAIL_"))
	cs, _ := run(t, program(t, dir, store, env), url)
	var prepared struct {
		ID     string
		Places []struct{ Account, Folder string }
		Emails []struct{ Subject string }
	}
	call(t, cs, "prepare_trash", map[string]any{"query": `subject:"/^bill$/"`, "folder": "Bills"}, &prepared)
	if len(prepared.Places) != 1 || prepared.Places[0] != (struct{ Account, Folder string }{"account", "Bills"}) || len(prepared.Emails) != 1 || prepared.Emails[0].Subject != "bill" {
		t.Fatalf("%+v", prepared)
	}
	if got := imap.Subjects("Bills"); got != "bill" {
		t.Errorf("before the approval: %q", got)
	}
	var result struct{ Moved int }
	call(t, cs, "trash_email", map[string]any{"id": prepared.ID}, &result)
	if result.Moved != 1 || imap.Subjects("Bills") != "" || imap.Subjects("Trash") != "bill" {
		t.Errorf("%+v, %q left, %q in the trash", result, imap.Subjects("Bills"), imap.Subjects("Trash"))
	}
}

// Search, prepare and delete for good.
func TestDeleteEndToEnd(t *testing.T) {
	_, dir, env, url := setup(t)
	store := mailStore(t)
	imap, env := withTrash(t, dir, store, without(env, "SMTP_", "MAIL_"))
	cs, _ := run(t, program(t, dir, store, with(env, "ALLOW_PERMANENT_DELETE", "true")), url)
	imap.Add("Trash", strings.ReplaceAll(billMail, "bill", "older"))
	var prepared struct{ ID string }
	call(t, cs, "prepare_delete", map[string]any{"message_ids": []string{"bill@example.com"}}, &prepared)
	if imap.Subjects("Bills") != "bill" {
		t.Error("deleted before the approval")
	}
	var result struct{ Deleted int }
	call(t, cs, "delete_email", map[string]any{"id": prepared.ID}, &result)
	if result.Deleted != 1 || imap.Subjects("Bills") != "" || imap.Subjects("Trash") != "older" {
		t.Errorf("%+v, %q left, %q in the trash", result, imap.Subjects("Bills"), imap.Subjects("Trash"))
	}
}

// withSync adds a folder shared with the host. Anyone can write in it, because
// the image runs as another user.
func withSync(t *testing.T, dir string, env map[string]string) (string, map[string]string) {
	t.Helper()
	shared := filepath.Join(dir, "sync")
	if err := errors.Join(os.Mkdir(shared, 0o700), os.Chmod(shared, 0o777)); err != nil {
		t.Fatal(err)
	}
	return shared, with(env, "SYNC_DIR", "DIR/sync")
}

func TestSyncEndToEnd(t *testing.T) {
	_, dir, env, url := setup(t)
	shared, env := withSync(t, dir, without(env, "SMTP_", "MAIL_"))
	cs, stop := run(t, program(t, dir, mailStore(t), env), url)
	host := &hosttest.Host{T: t, Dir: shared, Takes: time.Second, Result: "success"}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); host.Serve(quit) }()
	var result struct{ Status string }
	call(t, cs, "sync_mail", nil, &result)
	if result.Status != "synced" {
		t.Errorf("%+v", result)
	}
	call(t, cs, "sync_mail", nil, &result)
	if result.Status != "already_synced" || host.Syncs.Load() != 1 {
		t.Errorf("%+v after %d syncs", result, host.Syncs.Load())
	}
	close(quit)
	<-done

	// A call that waits does not keep the server from stopping.
	if err := os.Remove(filepath.Join(shared, "status")); err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	go func() {
		defer close(waiting)
		if r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "sync_mail"}); err == nil && !r.IsError {
			t.Errorf("%+v", r)
		}
	}()
	for range 200 {
		if _, err := os.Lstat(filepath.Join(shared, "request")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	stop()
	<-waiting
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("stopped after %v", took)
	}
	if _, err := os.Lstat(filepath.Join(shared, "request")); err != nil {
		t.Errorf("the request: %v", err)
	}
}

func without(env map[string]string, prefixes ...string) map[string]string {
	env = maps.Clone(env)
	maps.DeleteFunc(env, func(name, _ string) bool {
		return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) })
	})
	return env
}

func TestReadingAndSendingAreIndependent(t *testing.T) {
	_, dir, env, url := setup(t)
	store := mailStore(t)
	_, all := withTrash(t, dir, store, env)
	_, withSync := withSync(t, dir, without(env, "SMTP_", "MAIL_"))
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"only read":      {without(env, "SMTP_", "MAIL_"), "read_email read_thread search_email"},
		"only send":      {without(env, "NOTMUCH_"), "prepare_email send_email"},
		"read and trash": {without(all, "SMTP_", "MAIL_"), "prepare_trash read_email read_thread search_email trash_email"},
		"read and sync":  {withSync, "read_email read_thread search_email sync_mail"},
		"with delete":    {with(without(all, "SMTP_", "MAIL_"), "ALLOW_PERMANENT_DELETE", "true"), "delete_email prepare_delete prepare_trash read_email read_thread search_email trash_email"},
		"everything":     {all, "prepare_email prepare_trash read_email read_thread search_email send_email trash_email"},
	} {
		cs, stop := run(t, program(t, dir, store, tc.env), url)
		r, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var tools []string
		for _, tool := range r.Tools {
			tools = append(tools, tool.Name)
		}
		slices.Sort(tools)
		if got := strings.Join(tools, " "); got != tc.want {
			t.Errorf("%s: %s", name, got)
		}
		cs.Close()
		stop()
	}
}

func TestDoesNotStart(t *testing.T) {
	_, dir, env, _ := setup(t)
	empty := nmtest.NewMaildir(t)
	half := without(env, "SMTP_HOST")
	_, _, two := withSenders(t, dir, env)
	_, sync := withSync(t, dir, without(env, "SMTP_", "MAIL_"))
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"without a token":          {without(env, "AUTH_"), "AUTH_TOKEN_FILE"},
		"with nothing to do":       {without(env, "SMTP_", "MAIL_", "NOTMUCH_"), "nothing to do"},
		"with half of sending":     {half, "SMTP_HOST"},
		"with mixed senders":       {with(two, "SMTP_HOST", "127.0.0.1"), "SMTP_ACCOUNTS_FILE cannot be combined with SMTP_HOST"},
		"with delete and no trash": {with(env, "ALLOW_PERMANENT_DELETE", "true"), "IMAP_ACCOUNTS_FILE is required"},
		"with trash and no mail":   {with(without(env, "NOTMUCH_"), "IMAP_ACCOUNTS_FILE", "DIR/token"), "NOTMUCH_CONFIG is required"},
		"with sync and no mail":    {without(sync, "NOTMUCH_"), "NOTMUCH_CONFIG is required, because SYNC_DIR"},
		"with a bad sync folder":   {with(env, "SYNC_DIR", "DIR/token"), "SYNC_DIR must be a folder"},
		"without a mail index":     {env, "cannot open the notmuch index"},
		"with a missing config":    {with(env, "NOTMUCH_CONFIG", "DIR/nope"), "NOTMUCH_CONFIG"},
	} {
		if name == "without a mail index" {
			if os.Getenv("E2E_IMAGE") == "" {
				nmtest.Notmuch(t)
			}
		}
		cmd := program(t, dir, empty, tc.env)()
		timer := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
		out, err := cmd.CombinedOutput()
		timer.Stop()
		if err == nil || !strings.Contains(string(out), tc.want) {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

func with(env map[string]string, name, value string) map[string]string {
	env = maps.Clone(env)
	env[name] = value
	return env
}
