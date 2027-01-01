package config

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/smtptest"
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
	if len(c.Senders) != 1 {
		t.Fatalf("%d senders", len(c.Senders))
	}
	a := c.Senders[0]
	if c.Token != goodToken || a.SMTP.Username != "sender" || a.SMTP.Password != "hunter2-secret" {
		t.Error("secrets were not read from files, or the trailing newline was kept")
	}
	// The only account is named after its address.
	if a.Name != "sender@example.com" || a.From.Address != "sender@example.com" || a.SMTP.Host != "smtp.example.com" ||
		a.SMTP.Port != 587 || a.SMTP.ImplicitTLS || a.SMTP.RootCAs != nil {
		t.Error("wrong account")
	}
	if c.ListenAddress() != "127.0.0.1:8080" {
		t.Errorf("listen = %s", c.ListenAddress())
	}
	if c.MaxMessageBytes != 10<<20 || c.MaxRecipients != 20 || c.MaxSendsPerHour != 20 || c.MaxPendingDrafts != 50 {
		t.Errorf("limits = %+v", c)
	}
	if a.SMTP.Timeout != 60*time.Second {
		t.Errorf("timeout = %v", a.SMTP.Timeout)
	}
	if c.Read || !c.Send {
		t.Errorf("read = %v, send = %v", c.Read, c.Send)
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
		"sender name hides text":  {func(t *testing.T, e map[string]string) { e["MAIL_FROM_NAME"] = "A\U000E0070" }, "MAIL_FROM_NAME"},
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

// fakeNotmuch makes PATH a directory that has only a program named notmuch.
func fakeNotmuch(t *testing.T) string {
	t.Helper()
	name := "notmuch"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := write(t, name, "")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(bin))
	return bin
}

func TestReadOnlyConfiguration(t *testing.T) {
	bin := fakeNotmuch(t)
	config := write(t, "notmuch-config", "[database]\n")
	env := map[string]string{"AUTH_TOKEN_FILE": write(t, "token", goodToken), "NOTMUCH_CONFIG": config,
		"SMTP_HOST": "", "MAIL_FROM": ""} // compose passes unset variables as empty ones
	c, err := load(env)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Read || c.Send || c.NotmuchBin != bin || c.NotmuchConfig != config {
		t.Errorf("%+v", c)
	}
	if c.NotmuchTimeout != 20*time.Second || c.NotmuchMaxProcesses != 4 || c.MaxTextChars != 40000 {
		t.Errorf("limits = %+v", c)
	}

	both := baseEnv(t)
	both["NOTMUCH_CONFIG"] = config
	if c, err := load(both); err != nil || !c.Read || !c.Send {
		t.Errorf("both: %+v, %v", c, err)
	}
}

func TestHalfConfigurationIsAnError(t *testing.T) {
	fakeNotmuch(t)
	token, config := write(t, "token", goodToken), write(t, "notmuch-config", "")
	if _, err := load(map[string]string{"AUTH_TOKEN_FILE": token}); err == nil || !strings.Contains(err.Error(), "nothing to do") {
		t.Errorf("neither: %v", err)
	}
	// Any variable of a group asks for the whole group, also next to a
	// complete configuration of the other one.
	values := map[string]string{"SMTP_ACCOUNTS_FILE": write(t, "accounts.json", "{}"), "SMTP_CA_FILE": write(t, "ca", "x"), "SMTP_USERNAME_FILE": token, "SMTP_PASSWORD_FILE": token,
		"SMTP_TLS": "tls", "SMTP_TLS_SKIP_HOSTNAME_CHECK": "false", "MAIL_FROM": "a@example.com", "MAIL_FROM_NAME": "A"}
	for _, name := range sendVariables {
		env := map[string]string{"AUTH_TOKEN_FILE": token, "NOTMUCH_CONFIG": config, name: cmp.Or(values[name], "2000")}
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "SMTP_") {
			t.Errorf("only %s to send: %v", name, err)
		}
	}
	for _, name := range readVariables[1:] {
		env := baseEnv(t)
		env[name] = "2"
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "NOTMUCH_CONFIG is required, because "+name) {
			t.Errorf("only %s to read: %v", name, err)
		}
	}
}

func TestSyncFolder(t *testing.T) {
	fakeNotmuch(t)
	env := baseEnv(t)
	env["NOTMUCH_CONFIG"], env["SYNC_DIR"] = write(t, "notmuch-config", ""), ""
	if c, err := load(env); err != nil || c.SyncDir != "" {
		t.Errorf("without it: %+v, %v", c, err)
	}
	dir := t.TempDir()
	env["SYNC_DIR"] = dir
	if c, err := load(env); err != nil || c.SyncDir != dir {
		t.Errorf("%+v, %v", c, err)
	}
	if list, err := os.ReadDir(dir); err != nil || len(list) != 0 {
		t.Errorf("files left in the folder: %v %v", list, err)
	}
	t.Chdir(filepath.Dir(dir))
	env["SYNC_DIR"] = filepath.Base(dir)
	if c, err := load(env); err != nil || c.SyncDir != dir {
		t.Errorf("relative: %+v, %v", c, err)
	}

	closed := t.TempDir()
	os.Chmod(closed, 0o500)
	for name, path := range map[string]string{"missing": filepath.Join(dir, "missing"), "a file": write(t, "file", ""), "read-only": closed} {
		if name == "read-only" && os.Getuid() == 0 {
			continue
		}
		env["SYNC_DIR"] = path
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "SYNC_DIR must be a folder") {
			t.Errorf("%s: %v", name, err)
		}
	}
	env["SYNC_DIR"] = dir
	delete(env, "NOTMUCH_CONFIG")
	if _, err := load(env); err == nil || !strings.Contains(err.Error(), "NOTMUCH_CONFIG is required, because SYNC_DIR") {
		t.Errorf("without reading: %v", err)
	}
}

func TestRejectsBadReading(t *testing.T) {
	fakeNotmuch(t)
	for name, tc := range map[string]struct{ variable, value, want string }{
		"config missing":     {"NOTMUCH_CONFIG", filepath.Join(t.TempDir(), "nope"), "NOTMUCH_CONFIG"},
		"config is a folder": {"NOTMUCH_CONFIG", t.TempDir(), "must be a file"},
		"zero processes":     {"NOTMUCH_MAX_PROCESSES", "0", "NOTMUCH_MAX_PROCESSES"},
		"zero timeout":       {"NOTMUCH_TIMEOUT_SECONDS", "0", "NOTMUCH_TIMEOUT_SECONDS"},
		"tiny text":          {"MAX_TEXT_CHARS", "10", "MAX_TEXT_CHARS"},
	} {
		env := baseEnv(t)
		env["NOTMUCH_CONFIG"] = write(t, "notmuch-config", "")
		env[tc.variable] = tc.value
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	env := baseEnv(t)
	env["NOTMUCH_CONFIG"] = write(t, "notmuch-config", "")
	if _, err := load(env); err == nil || !strings.Contains(err.Error(), "needs the notmuch program") {
		t.Errorf("no notmuch: %v", err)
	}
}

// trashEnv has everything that moving email to the trash needs. The change
// function edits the second of its two accounts.
func trashEnv(t *testing.T, change func(account map[string]any)) map[string]string {
	t.Helper()
	fakeNotmuch(t)
	mail := t.TempDir()
	var accounts []any
	for i, name := range []string{"one", "two"} {
		dir := filepath.Join(mail, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		a := map[string]any{"name": name, "maildir": dir, "host": "imap.example.com", "port": 993, "tls": "tls",
			"username_file": write(t, "username", name+"@example.com\n"), "password_file": write(t, "password", "hunter2\n")}
		if i == 1 {
			a["trash"] = "Bin"
			if change != nil {
				change(a)
			}
		}
		accounts = append(accounts, a)
	}
	data, err := json.Marshal(map[string]any{"accounts": accounts})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"AUTH_TOKEN_FILE": write(t, "token", goodToken), "NOTMUCH_CONFIG": write(t, "notmuch-config", ""),
		"IMAP_ACCOUNTS_FILE": write(t, "accounts.json", string(data))}
}

// sendersEnv has two accounts to send from. The change function edits the
// second one.
func sendersEnv(t *testing.T, change func(account map[string]any)) map[string]string {
	t.Helper()
	first := map[string]any{"name": "personal", "host": "smtp.example.com", "port": 465, "tls": "tls", "from": "me@example.com",
		"username_file": write(t, "username", "first\n"), "password_file": write(t, "password", "hunter2-first\n")}
	second := map[string]any{"name": "bridge", "host": "127.0.0.1", "port": 1025, "tls": "starttls", "from": "me@example.org", "from_name": "Me",
		"ca_file": write(t, "ca.pem", string(smtptest.SelfSigned(t).CAPEM)), "tls_skip_hostname_check": true,
		"username_file": write(t, "username", "second\n"), "password_file": write(t, "password", "hunter2-second\n")}
	if change != nil {
		change(second)
	}
	data, err := json.Marshal(map[string]any{"accounts": []any{first, second}})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"AUTH_TOKEN_FILE": write(t, "token", goodToken), "SMTP_ACCOUNTS_FILE": write(t, "accounts.json", string(data))}
}

func TestSeveralSenders(t *testing.T) {
	env := sendersEnv(t, nil)
	// Compose passes unset variables as empty ones, and the limits are shared.
	env["SMTP_HOST"], env["MAIL_FROM_NAME"], env["SMTP_TIMEOUT_SECONDS"], env["MAX_SENDS_PER_HOUR"] = "", "", "5", "7"
	c, err := load(env)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Send || c.Read || len(c.Senders) != 2 || c.MaxSendsPerHour != 7 || c.MaxRecipients != 20 {
		t.Fatalf("send = %v, read = %v, %d senders", c.Send, c.Read, len(c.Senders))
	}
	a, b := c.Senders[0], c.Senders[1]
	if a.Name != "personal" || a.From.String() != "<me@example.com>" || a.SMTP.Host != "smtp.example.com" || a.SMTP.Port != 465 || !a.SMTP.ImplicitTLS ||
		a.SMTP.Username != "first" || a.SMTP.Password != "hunter2-first" || a.SMTP.Timeout != 5*time.Second {
		t.Error("wrong first account")
	}
	if b.Name != "bridge" || b.From.String() != `"Me" <me@example.org>` || b.SMTP.Host != "127.0.0.1" || b.SMTP.Port != 1025 || b.SMTP.ImplicitTLS ||
		b.SMTP.Username != "second" || b.SMTP.Password != "hunter2-second" || b.SMTP.Timeout != 5*time.Second {
		t.Error("wrong second account")
	}
	if a.SMTP.RootCAs != nil || a.SMTP.SkipHostnameCheck || b.SMTP.RootCAs == nil || !b.SMTP.SkipHostnameCheck {
		t.Error("the certificate settings of an account reached the other one")
	}

	env = sendersEnv(t, func(a map[string]any) { delete(a, "username_file"); delete(a, "password_file") })
	if c, err := load(env); err != nil || c.Senders[1].SMTP.Username != "" || c.Senders[1].SMTP.Password != "" {
		t.Errorf("without authentication: %v", err)
	}
}

func TestSendersCannotBeMixed(t *testing.T) {
	values := baseEnv(t)
	values["SMTP_CA_FILE"], values["SMTP_TLS_SKIP_HOSTNAME_CHECK"], values["MAIL_FROM_NAME"] = values["SMTP_USERNAME_FILE"], "false", "Me"
	delete(values, "AUTH_TOKEN_FILE")
	if len(values) != len(senderVariables) {
		t.Errorf("%d variables tested of %d", len(values), len(senderVariables))
	}
	for name, value := range values {
		env := sendersEnv(t, nil)
		env[name] = value
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "SMTP_ACCOUNTS_FILE cannot be combined with "+name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRejectsBadSender(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(a map[string]any)
		want   string
	}{
		"misspelled setting":    {func(a map[string]any) { a["mail_from"] = "x@example.com" }, "mail_from"},
		"password in the file":  {func(a map[string]any) { a["password"] = "hunter2" }, "password"},
		"no name":               {func(a map[string]any) { a["name"] = "" }, "name"},
		"name with a line":      {func(a map[string]any) { a["name"] = "a\nb" }, "name"},
		"same name":             {func(a map[string]any) { a["name"] = "personal" }, "another account"},
		"same name, other case": {func(a map[string]any) { a["name"] = "Personal" }, "another account"},
		"no host":               {func(a map[string]any) { delete(a, "host") }, "host"},
		"no port":               {func(a map[string]any) { delete(a, "port") }, "port"},
		"plaintext":             {func(a map[string]any) { a["tls"] = "none" }, "unencrypted"},
		"skip name without CA":  {func(a map[string]any) { delete(a, "ca_file") }, "requires ca_file"},
		"CA is not PEM":         {func(a map[string]any) { a["ca_file"] = a["password_file"] }, "PEM"},
		"no password":           {func(a map[string]any) { delete(a, "password_file") }, "together"},
		"no user name":          {func(a map[string]any) { delete(a, "username_file") }, "together"},
		"missing password":      {func(a map[string]any) { a["password_file"] = "/nope" }, "password_file"},
		"no sender":             {func(a map[string]any) { delete(a, "from") }, ".from"},
		"sender injection":      {func(a map[string]any) { a["from"] = "a@example.com\r\nBcc: b@example.com" }, ".from"},
		"sender name injection": {func(a map[string]any) { a["from_name"] = "A\r\nBcc: b@example.com" }, "from_name"},
		"long sender name":      {func(a map[string]any) { a["from_name"] = strings.Repeat("a", 101) }, "from_name"},
	} {
		_, err := load(sendersEnv(t, tc.change))
		inFile := name == "misspelled setting" || name == "password in the file"
		if err == nil || !strings.Contains(err.Error(), tc.want) || !inFile && !strings.Contains(err.Error(), "SMTP_ACCOUNTS_FILE: accounts[1]") {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error has the password", name)
		}
	}
	env := sendersEnv(t, nil)
	for _, content := range []string{"", "{}", `{"accounts":[]}`, "[]", `{"accounts":[]} x`} {
		env["SMTP_ACCOUNTS_FILE"] = write(t, "accounts.json", content)
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "SMTP_ACCOUNTS_FILE") {
			t.Errorf("file %q: %v", content, err)
		}
	}
}

func TestTrashConfiguration(t *testing.T) {
	c, err := load(trashEnv(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Trash || !c.Read || c.Send || len(c.Accounts) != 2 || c.IMAPTimeout != time.Minute || c.MaxTrashPerRequest != 1000 || c.MaxTrashPerHour != 5000 {
		t.Errorf("%+v", c)
	}
	if a := c.Accounts[1]; a.Name != "two" || a.Host != "imap.example.com" || a.Port != 993 || !a.ImplicitTLS || a.RootCAs != nil ||
		a.Username != "two@example.com" || a.Password != "hunter2" || a.Trash != "Bin" || filepath.Base(a.Dir) != "two" {
		t.Error("wrong account")
	}

	// Any variable of the group asks for the whole group, and for reading.
	for _, name := range trashVariables[1:] {
		env := trashEnv(t, nil)
		delete(env, "IMAP_ACCOUNTS_FILE")
		env[name] = "20"
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "IMAP_ACCOUNTS_FILE is required, because "+name) {
			t.Errorf("only %s: %v", name, err)
		}
	}
	env := trashEnv(t, nil)
	delete(env, "NOTMUCH_CONFIG")
	if _, err := load(env); err == nil || !strings.Contains(err.Error(), "NOTMUCH_CONFIG is required, because IMAP_ACCOUNTS_FILE") {
		t.Errorf("without reading: %v", err)
	}
	env = trashEnv(t, nil)
	env["MAX_TRASH_PER_HOUR"] = "10"
	if _, err := load(env); err == nil || !strings.Contains(err.Error(), "MAX_TRASH_PER_REQUEST must not be larger") {
		t.Errorf("limits: %v", err)
	}
	for _, content := range []string{"", "{}", `{"accounts":[]}`, "[]", `{"accounts":[]} x`} {
		env["IMAP_ACCOUNTS_FILE"] = write(t, "accounts.json", content)
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "IMAP_ACCOUNTS_FILE") {
			t.Errorf("file %q: %v", content, err)
		}
	}
}

func TestDeleteConfiguration(t *testing.T) {
	env := trashEnv(t, nil)
	for _, v := range []string{"", "false"} {
		env["ALLOW_PERMANENT_DELETE"] = v
		if c, err := load(env); err != nil || c.Delete {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, name := range []string{"MAX_DELETE_PER_REQUEST", "MAX_DELETE_PER_HOUR"} {
		env[name] = "5"
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "ALLOW_PERMANENT_DELETE must be true, because "+name) {
			t.Errorf("only %s: %v", name, err)
		}
		delete(env, name)
	}
	env["ALLOW_PERMANENT_DELETE"] = "true"
	if c, err := load(env); err != nil || !c.Delete || c.MaxDeletePerRequest != 10 || c.MaxDeletePerHour != 20 {
		t.Errorf("%+v, %v", c, err)
	}
	env["MAX_DELETE_PER_HOUR"] = "5"
	if _, err := load(env); err == nil || !strings.Contains(err.Error(), "MAX_DELETE_PER_REQUEST must not be larger") {
		t.Errorf("limits: %v", err)
	}
	delete(env, "MAX_DELETE_PER_HOUR")
	env["ALLOW_PERMANENT_DELETE"] = "yes please"
	if _, err := load(env); err == nil || !strings.Contains(err.Error(), "ALLOW_PERMANENT_DELETE") {
		t.Errorf("not a boolean: %v", err)
	}
	env["ALLOW_PERMANENT_DELETE"] = "true"
	delete(env, "IMAP_ACCOUNTS_FILE")
	if _, err := load(env); err == nil || !strings.Contains(err.Error(), "IMAP_ACCOUNTS_FILE is required, because ALLOW_PERMANENT_DELETE") {
		t.Errorf("without accounts: %v", err)
	}
}

func TestRejectsBadAccount(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(a map[string]any)
		want   string
	}{
		"misspelled setting":   {func(a map[string]any) { a["tls_skip_hostname"] = true }, "tls_skip_hostname"},
		"no name":              {func(a map[string]any) { a["name"] = "" }, "name"},
		"name with a line":     {func(a map[string]any) { a["name"] = "a\nb" }, "name"},
		"same name":            {func(a map[string]any) { a["name"] = "one" }, "another account"},
		"relative folder":      {func(a map[string]any) { a["maildir"] = "two" }, "absolute"},
		"missing folder":       {func(a map[string]any) { a["maildir"] = a["maildir"].(string) + "x" }, "maildir"},
		"folder is a file":     {func(a map[string]any) { a["maildir"] = a["password_file"] }, "must be a folder"},
		"folder has the other": {func(a map[string]any) { a["maildir"] = filepath.Dir(a["maildir"].(string)) }, "overlaps"},
		"folder in the other": {func(a map[string]any) {
			a["maildir"] = filepath.Join(filepath.Dir(a["maildir"].(string)), "one", "INBOX")
			os.Mkdir(a["maildir"].(string), 0o755)
		}, "overlaps"},
		"no host":              {func(a map[string]any) { delete(a, "host") }, "host"},
		"no port":              {func(a map[string]any) { delete(a, "port") }, "port"},
		"plaintext":            {func(a map[string]any) { a["tls"] = "none" }, "unencrypted"},
		"skip name without CA": {func(a map[string]any) { a["tls_skip_hostname_check"] = true }, "requires ca_file"},
		"CA is not PEM":        {func(a map[string]any) { a["ca_file"] = a["password_file"] }, "PEM"},
		"no password":          {func(a map[string]any) { delete(a, "password_file") }, "password_file"},
		"no user name":         {func(a map[string]any) { delete(a, "username_file") }, "username_file"},
		"missing password":     {func(a map[string]any) { a["password_file"] = "/nope" }, "password_file"},
	} {
		_, err := load(trashEnv(t, tc.change))
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "accounts[1]") && name != "misspelled setting" {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error has the password", name)
		}
	}
}
