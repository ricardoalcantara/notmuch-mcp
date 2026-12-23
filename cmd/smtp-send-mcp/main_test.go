package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ricardoalcantara/smtp-send-mcp/internal/smtptest"
)

const token = "0123456789abcdef0123456789abcdef"

type bearer struct{}

func (bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultTransport.RoundTrip(r)
}

// program returns the command that runs the server with the settings and the
// files in dir. It builds the program, or uses the image named by E2E_IMAGE.
func program(t *testing.T, dir string, env map[string]string) func(args ...string) *exec.Cmd {
	t.Helper()
	image := os.Getenv("E2E_IMAGE")
	if image == "" {
		bin := filepath.Join(t.TempDir(), "smtp-send-mcp")
		if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return func(args ...string) *exec.Cmd {
			cmd := exec.Command(bin, args...)
			for k, v := range env {
				cmd.Env = append(cmd.Env, k+"="+strings.ReplaceAll(v, "DIR", dir))
			}
			return cmd
		}
	}
	return func(args ...string) *exec.Cmd {
		run := []string{"run", "--rm", "--network", "host", "--read-only", "--cap-drop", "ALL",
			"--security-opt", "no-new-privileges", "--user", "12345:23456", "-v", dir + ":/files:ro"}
		for k, v := range env {
			run = append(run, "-e", k+"="+strings.ReplaceAll(v, "DIR", "/files"))
		}
		return exec.Command("docker", append(append(run, image), args...)...)
	}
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
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	return smtp, dir, map[string]string{
		"SMTP_HOST": "127.0.0.1", "SMTP_PORT": strconv.Itoa(smtp.Port), "SMTP_TLS": "starttls", "SMTP_CA_FILE": "DIR/ca.pem",
		"SMTP_USERNAME_FILE": "DIR/username", "SMTP_PASSWORD_FILE": "DIR/password", "AUTH_TOKEN_FILE": "DIR/token",
		"MAIL_FROM": "sender@example.com", "LISTEN_ADDR": "127.0.0.1", "LISTEN_PORT": port,
	}, "http://127.0.0.1:" + port
}

func TestEndToEnd(t *testing.T) {
	smtp, dir, env, url := setup(t)
	command := program(t, dir, env)
	cmd := command()
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	healthy := false
	for range 200 {
		if resp, err := http.Get(url + "/health"); err == nil {
			resp.Body.Close()
			healthy = resp.StatusCode == http.StatusOK
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !healthy {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the server did not start:\n%s", logs.String())
	}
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

	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearer{}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "prepare_email", Arguments: map[string]any{
		"to": []string{"to@example.com"}, "subject": "Olá", "text": "Test",
	}})
	if err != nil || r.IsError {
		t.Fatalf("%v %+v", err, r)
	}
	var prepared struct{ ID string }
	if err := json.Unmarshal([]byte(r.Content[0].(*mcp.TextContent).Text), &prepared); err != nil {
		t.Fatal(err)
	}
	r, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "send_email", Arguments: map[string]any{"id": prepared.ID}})
	if err != nil || r.IsError {
		t.Fatalf("%v %+v", err, r)
	}
	if n := len(smtp.Messages()); n != 1 {
		t.Errorf("%d messages", n)
	}

	if runtime.GOOS != "windows" {
		cmd.Process.Signal(syscall.SIGTERM)
		if err := cmd.Wait(); err != nil {
			t.Errorf("did not stop cleanly: %v", err)
		}
		if !strings.Contains(logs.String(), "shutting down") {
			t.Errorf("log:\n%s", logs.String())
		}
	}
}

func TestDoesNotStartWithoutToken(t *testing.T) {
	_, dir, env, _ := setup(t)
	delete(env, "AUTH_TOKEN_FILE")
	done := make(chan struct{})
	cmd := program(t, dir, env)()
	time.AfterFunc(20*time.Second, func() {
		select {
		case <-done:
		default:
			cmd.Process.Kill()
		}
	})
	out, err := cmd.CombinedOutput()
	close(done)
	if err == nil || !strings.Contains(string(out), "AUTH_TOKEN_FILE") {
		t.Errorf("%v\n%s", err, out)
	}
}
