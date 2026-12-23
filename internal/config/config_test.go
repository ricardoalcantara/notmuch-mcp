package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const goodToken = "0123456789abcdef0123456789abcdef"

func write(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func baseEnv(t *testing.T) map[string]string {
	return map[string]string{
		"SMTP_HOST":          "smtp.example.com",
		"SMTP_PORT":          "587",
		"SMTP_TLS":           "starttls",
		"SMTP_USERNAME_FILE": write(t, "user", "sender\n"),
		"SMTP_PASSWORD_FILE": write(t, "pass", "hunter2-secret\n"),
		"AUTH_TOKEN_FILE":    write(t, "token", goodToken+"\n"),
		"MAIL_FROM":          "sender@example.com",
	}
}

func load(env map[string]string) (*Config, error) {
	return Load(func(k string) string { return env[k] })
}

func TestDefaults(t *testing.T) {
	c, err := load(baseEnv(t))
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != goodToken || c.Username != "sender" || c.Password != "hunter2-secret" {
		t.Error("secrets were not read from files, or the trailing newline was kept")
	}
	if c.ListenAddress() != "127.0.0.1:8080" {
		t.Errorf("listen = %s", c.ListenAddress())
	}
	if c.MaxMessageBytes != 10<<20 || c.MaxRecipients != 20 || c.MaxSendsPerHour != 20 || c.MaxPendingDrafts != 50 {
		t.Errorf("limits = %+v", c)
	}
	if c.SMTPTimeout != 60*time.Second {
		t.Errorf("timeout = %v", c.SMTPTimeout)
	}
}

func TestRejectsBadConfiguration(t *testing.T) {
	cases := map[string]struct {
		change func(t *testing.T, env map[string]string)
		want   string
	}{
		"no token configured":     {func(t *testing.T, e map[string]string) { delete(e, "AUTH_TOKEN_FILE") }, "AUTH_TOKEN_FILE"},
		"token file missing":      {func(t *testing.T, e map[string]string) { e["AUTH_TOKEN_FILE"] = filepath.Join(t.TempDir(), "nope") }, "AUTH_TOKEN_FILE"},
		"empty token":             {func(t *testing.T, e map[string]string) { e["AUTH_TOKEN_FILE"] = write(t, "t", "\n") }, "AUTH_TOKEN_FILE"},
		"short token":             {func(t *testing.T, e map[string]string) { e["AUTH_TOKEN_FILE"] = write(t, "t", "short") }, "32"},
		"token with a space":      {func(t *testing.T, e map[string]string) { e["AUTH_TOKEN_FILE"] = write(t, "t", goodToken+" x") }, "AUTH_TOKEN_FILE"},
		"no host":                 {func(t *testing.T, e map[string]string) { delete(e, "SMTP_HOST") }, "SMTP_HOST"},
		"no port":                 {func(t *testing.T, e map[string]string) { delete(e, "SMTP_PORT") }, "SMTP_PORT"},
		"port out of range":       {func(t *testing.T, e map[string]string) { e["SMTP_PORT"] = "70000" }, "SMTP_PORT"},
		"no tls mode":             {func(t *testing.T, e map[string]string) { delete(e, "SMTP_TLS") }, "SMTP_TLS"},
		"plaintext mode":          {func(t *testing.T, e map[string]string) { e["SMTP_TLS"] = "none" }, "SMTP_TLS"},
		"no sender":               {func(t *testing.T, e map[string]string) { delete(e, "MAIL_FROM") }, "MAIL_FROM"},
		"sender injection":        {func(t *testing.T, e map[string]string) { e["MAIL_FROM"] = "a@example.com\r\nBcc: b@example.com" }, "MAIL_FROM"},
		"sender name injection":   {func(t *testing.T, e map[string]string) { e["MAIL_FROM_NAME"] = "A\r\nBcc: b@example.com" }, "MAIL_FROM_NAME"},
		"username only":           {func(t *testing.T, e map[string]string) { delete(e, "SMTP_PASSWORD_FILE") }, "together"},
		"password only":           {func(t *testing.T, e map[string]string) { delete(e, "SMTP_USERNAME_FILE") }, "together"},
		"skip name without CA":    {func(t *testing.T, e map[string]string) { e["SMTP_TLS_SKIP_HOSTNAME_CHECK"] = "true" }, "SMTP_CA_FILE"},
		"skip name not a boolean": {func(t *testing.T, e map[string]string) { e["SMTP_TLS_SKIP_HOSTNAME_CHECK"] = "maybe" }, "SMTP_TLS_SKIP_HOSTNAME_CHECK"},
		"CA file is not PEM":      {func(t *testing.T, e map[string]string) { e["SMTP_CA_FILE"] = write(t, "ca", "garbage") }, "SMTP_CA_FILE"},
		"zero limit":              {func(t *testing.T, e map[string]string) { e["MAX_RECIPIENTS"] = "0" }, "MAX_RECIPIENTS"},
		"limit not a number":      {func(t *testing.T, e map[string]string) { e["MAX_SENDS_PER_HOUR"] = "many" }, "MAX_SENDS_PER_HOUR"},
		"bad listen port":         {func(t *testing.T, e map[string]string) { e["LISTEN_PORT"] = "http" }, "LISTEN_PORT"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := baseEnv(t)
			tc.change(t, env)
			_, err := load(env)
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), goodToken) {
				t.Errorf("error reveals a secret: %q", err)
			}
		})
	}
}

func TestAnonymousSMTPAndAllowedHosts(t *testing.T) {
	env := baseEnv(t)
	delete(env, "SMTP_USERNAME_FILE")
	delete(env, "SMTP_PASSWORD_FILE")
	env["ALLOWED_HOSTS"] = "mail-mcp.example.com, Other.example.com"
	env["LISTEN_ADDR"] = "::"
	c, err := load(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.AllowedHosts) != 2 || c.AllowedHosts[1] != "other.example.com" {
		t.Errorf("hosts = %q", c.AllowedHosts)
	}
	if c.ListenAddress() != "[::]:8080" || c.HealthURL() != "http://[::1]:8080/health" {
		t.Errorf("%s %s", c.ListenAddress(), c.HealthURL())
	}
}
