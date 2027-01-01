// Package config reads the server's settings from the environment. Secrets
// are read from the files that the environment points to.
package config

import (
	"bytes"
	"cmp"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/mailsync"
	"github.com/ricardoalcantara/notmuch-mcp/internal/message"
	"github.com/ricardoalcantara/notmuch-mcp/internal/smtpclient"
	"github.com/ricardoalcantara/notmuch-mcp/internal/trash"
)

const minTokenLength = 32

// Setting any variable of a group turns it on, and then the group must be
// complete: half a configuration is an error, never a tool that is silently
// missing. Reading and sending are independent. The trash and the
// synchronization need reading.
// Deleting for good needs the trash and its own explicit permission.
var (
	// senderVariables describe a single account, and SMTP_ACCOUNTS_FILE has any
	// number of them. The rest of sendVariables applies to every account.
	senderVariables = []string{"SMTP_HOST", "SMTP_PORT", "SMTP_TLS", "SMTP_CA_FILE", "SMTP_TLS_SKIP_HOSTNAME_CHECK",
		"SMTP_USERNAME_FILE", "SMTP_PASSWORD_FILE", "MAIL_FROM", "MAIL_FROM_NAME"}
	sendVariables = append([]string{"SMTP_ACCOUNTS_FILE", "SMTP_TIMEOUT_SECONDS",
		"MAX_MESSAGE_BYTES", "MAX_RECIPIENTS", "MAX_SENDS_PER_HOUR", "MAX_PENDING_DRAFTS"}, senderVariables...)
	readVariables  = []string{"NOTMUCH_CONFIG", "NOTMUCH_TIMEOUT_SECONDS", "NOTMUCH_MAX_PROCESSES", "MAX_TEXT_CHARS"}
	trashVariables = []string{"IMAP_ACCOUNTS_FILE", "IMAP_TIMEOUT_SECONDS", "MAX_TRASH_PER_REQUEST", "MAX_TRASH_PER_HOUR"}
)

// Config is a validated configuration.
type Config struct {
	Read bool // offer the tools that search and read; the notmuch settings are valid
	Send bool // offer the tools that send; the SMTP settings are valid

	Trash              bool // offer the tools that move email to the trash; implies Read
	Delete             bool // also offer the tools that delete email for good; implies Trash
	Accounts           []trash.Account
	IMAPTimeout        time.Duration
	MaxTrashPerRequest int
	MaxTrashPerHour    int

	MaxDeletePerRequest int
	MaxDeletePerHour    int

	SyncDir string // folder shared with the host, to ask it for a sync; empty for no such tool, and implies Read if set

	NotmuchBin          string // absolute path
	NotmuchConfig       string // absolute path
	NotmuchTimeout      time.Duration
	NotmuchMaxProcesses int
	MaxTextChars        int

	Senders []Sender // at least one if Send

	Token        string
	ListenAddr   string
	ListenPort   int
	AllowedHosts []string

	MaxMessageBytes  int
	MaxRecipients    int
	MaxSendsPerHour  int
	MaxPendingDrafts int
}

// Sender is an account that email can be sent from. Each one has its own server,
// credentials and certificate authorities.
type Sender struct {
	Name string
	From mail.Address
	SMTP smtpclient.Client
}

// ListenAddress is the host:port to listen on.
func (c *Config) ListenAddress() string {
	return net.JoinHostPort(c.ListenAddr, strconv.Itoa(c.ListenPort))
}

// HealthURL is where this machine reaches the health endpoint.
func (c *Config) HealthURL() string { return healthURL(c.ListenAddr, c.ListenPort) }

func healthURL(addr string, port int) string {
	if ip := net.ParseIP(addr); addr == "" || ip != nil && ip.IsUnspecified() {
		if ip != nil && ip.To4() == nil {
			addr = "::1"
		} else {
			addr = "127.0.0.1"
		}
	}
	return "http://" + net.JoinHostPort(addr, strconv.Itoa(port)) + "/health"
}

// HealthURL works out the health endpoint without reading any secret.
func HealthURL(getenv func(string) string) (string, error) {
	l := loader{getenv: getenv}
	addr, port := l.listen()
	return healthURL(addr, port), errors.Join(l.errs...)
}

type loader struct {
	getenv func(string) string
	errs   []error
}

func (l *loader) fail(format string, args ...any) {
	l.errs = append(l.errs, fmt.Errorf(format, args...))
}

func (l *loader) number(name string, fallback, lowest, highest int) int {
	v := l.getenv(name)
	if v == "" && fallback != 0 {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lowest || n > highest {
		l.fail("%s must be a number from %d to %d", name, lowest, highest)
	}
	return n
}

func (l *loader) boolean(name string) bool {
	v := l.getenv(name)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		l.fail("%s must be true or false", name)
	}
	return b
}

// secret reads the file that the variable points to, without its final line
// break. Errors never include the content.
func (l *loader) secret(name string) string { return l.secretFile(name, l.getenv(name)) }

func (l *loader) secretFile(name, path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		l.fail("%s: %w", name, err)
		return ""
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if s == "" {
		l.fail("%s points to an empty file", name)
	} else if message.ValidateHeaderText(s) != nil {
		l.fail("%s must point to a file with a single line of text", name)
	}
	return s
}

func (l *loader) listen() (string, int) {
	addr := l.getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1"
	}
	return addr, l.number("LISTEN_PORT", 8080, 1, 65535)
}

// firstSet returns the first of the variables that has a value.
func (l *loader) firstSet(names []string) string {
	for _, name := range names {
		if l.getenv(name) != "" {
			return name
		}
	}
	return ""
}

// Load reads and validates the configuration. It reports every problem at once.
func Load(getenv func(string) string) (*Config, error) {
	l := &loader{getenv: getenv}
	c := &Config{Token: l.secret("AUTH_TOKEN_FILE")}
	c.ListenAddr, c.ListenPort = l.listen()
	if getenv("AUTH_TOKEN_FILE") == "" {
		l.fail("AUTH_TOKEN_FILE is required; the server does not run without a token")
	} else if c.Token != "" && (len(c.Token) < minTokenLength || strings.ContainsAny(c.Token, " \t")) {
		l.fail("AUTH_TOKEN_FILE must contain a token of at least %d characters without spaces", minTokenLength)
	}
	for h := range strings.SplitSeq(getenv("ALLOWED_HOSTS"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			c.AllowedHosts = append(c.AllowedHosts, h)
		}
	}

	if name := l.firstSet(readVariables); name != "" {
		c.Read = true
		l.read(c, name)
	}
	if name := l.firstSet(sendVariables); name != "" {
		c.Send = true
		l.send(c, name)
	}
	c.Delete = l.boolean("ALLOW_PERMANENT_DELETE")
	name := l.firstSet(trashVariables)
	if c.Delete {
		name = cmp.Or(name, "ALLOW_PERMANENT_DELETE")
		c.MaxDeletePerRequest = l.number("MAX_DELETE_PER_REQUEST", 10, 1, 100)
		c.MaxDeletePerHour = l.number("MAX_DELETE_PER_HOUR", 20, 1, 1000)
		if c.MaxDeletePerRequest > c.MaxDeletePerHour {
			l.fail("MAX_DELETE_PER_REQUEST must not be larger than MAX_DELETE_PER_HOUR")
		}
	} else if limit := l.firstSet([]string{"MAX_DELETE_PER_REQUEST", "MAX_DELETE_PER_HOUR"}); limit != "" {
		l.fail("ALLOW_PERMANENT_DELETE must be true, because %s is set", limit)
	}
	if name != "" {
		c.Trash = true
		if !c.Read {
			l.fail("NOTMUCH_CONFIG is required, because %s is set: emails are found in the index before they are moved to the trash", name)
		}
		l.trash(c, name)
	}
	if dir := getenv("SYNC_DIR"); dir != "" {
		l.sync(c, dir)
	}
	if !c.Read && !c.Send {
		l.fail("there is nothing to do: set NOTMUCH_CONFIG to read email, SMTP_ACCOUNTS_FILE or SMTP_HOST and the other SMTP variables to send it, or both")
	}
	if err := errors.Join(l.errs...); err != nil {
		return nil, err
	}
	return c, nil
}

func (l *loader) read(c *Config, because string) {
	c.NotmuchTimeout = time.Duration(l.number("NOTMUCH_TIMEOUT_SECONDS", 20, 1, 600)) * time.Second
	c.NotmuchMaxProcesses = l.number("NOTMUCH_MAX_PROCESSES", 4, 1, 100)
	c.MaxTextChars = l.number("MAX_TEXT_CHARS", 40000, 1000, 10_000_000)
	var err error
	if path := l.getenv("NOTMUCH_CONFIG"); path == "" {
		l.fail("NOTMUCH_CONFIG is required, because %s is set", because)
	} else if f, err := os.Open(path); err != nil {
		l.fail("NOTMUCH_CONFIG: %w", err)
	} else {
		if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
			l.fail("NOTMUCH_CONFIG must be a file")
		}
		f.Close()
		if c.NotmuchConfig, err = filepath.Abs(path); err != nil {
			l.fail("NOTMUCH_CONFIG: %w", err)
		}
	}
	if c.NotmuchBin, err = exec.LookPath("notmuch"); err != nil {
		l.fail("reading email needs the notmuch program: %w", err)
	}
}

func (l *loader) sync(c *Config, dir string) {
	if !c.Read {
		l.fail("NOTMUCH_CONFIG is required, because SYNC_DIR is set: a synchronization is only useful to read email")
	}
	var err error
	if c.SyncDir, err = filepath.Abs(dir); err != nil {
		l.fail("SYNC_DIR: %w", err)
	} else if err := mailsync.Check(dir); err != nil {
		l.fail("SYNC_DIR must be a folder that this server can write in: %w", err)
	}
}

func (l *loader) authorities(name, path string) *x509.CertPool {
	pool := x509.NewCertPool()
	if data, err := os.ReadFile(path); err != nil {
		l.fail("%s: %w", name, err)
	} else if !pool.AppendCertsFromPEM(data) {
		l.fail("%s has no valid PEM certificate", name)
	}
	return pool
}

// endpoint is what an account of IMAP_ACCOUNTS_FILE and one of SMTP_ACCOUNTS_FILE
// have in common.
type endpoint struct {
	Name         string `json:"name"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	TLS          string `json:"tls"`
	CAFile       string `json:"ca_file"`
	SkipHostname bool   `json:"tls_skip_hostname_check"`
	UsernameFile string `json:"username_file"`
	PasswordFile string `json:"password_file"`
}

// account is an entry of IMAP_ACCOUNTS_FILE.
type account struct {
	endpoint
	Maildir       string `json:"maildir"`
	TrashOverride string `json:"trash"`
}

// sender is an entry of SMTP_ACCOUNTS_FILE.
type sender struct {
	endpoint
	From     string `json:"from"`
	FromName string `json:"from_name"`
}

// accounts reads the JSON file that the variable points to.
func accounts[T any](l *loader, name string) []T {
	data, err := os.ReadFile(l.getenv(name))
	if err != nil {
		l.fail("%s: %w", name, err)
		return nil
	}
	var file struct {
		Accounts []T `json:"accounts"`
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields() // a misspelled setting must not be ignored
	if err := d.Decode(&file); err != nil {
		l.fail("%s is not valid: %w", name, err)
		return nil
	}
	if d.More() {
		l.fail("%s has something after the accounts", name)
	}
	if len(file.Accounts) == 0 {
		l.fail("%s has no accounts", name)
	}
	return file.Accounts
}

// endpoint validates e. It returns whether TLS starts with the first byte, and
// the authorities to trust, which are nil for the system's.
func (l *loader) endpoint(where, protocol string, e endpoint) (implicitTLS bool, roots *x509.CertPool) {
	if e.Name == "" || len(e.Name) > 100 || message.ValidateHeaderText(e.Name) != nil {
		l.fail("%s.name must be a short line of text", where)
	}
	if e.Host == "" {
		l.fail("%s.host is required", where)
	}
	if e.Port < 1 || e.Port > 65535 {
		l.fail("%s.port must be a number from 1 to 65535", where)
	}
	if e.TLS != "tls" && e.TLS != "starttls" {
		l.fail("%s.tls must be tls or starttls; unencrypted %s is not supported", where, protocol)
	}
	if e.CAFile != "" {
		roots = l.authorities(where+".ca_file", e.CAFile)
	} else if e.SkipHostname {
		// Any certificate issued to anyone by a public authority would pass.
		l.fail("%s.tls_skip_hostname_check requires ca_file", where)
	}
	return e.TLS == "tls", roots
}

func (l *loader) trash(c *Config, because string) {
	c.IMAPTimeout = time.Duration(l.number("IMAP_TIMEOUT_SECONDS", 60, 1, 600)) * time.Second
	c.MaxTrashPerRequest = l.number("MAX_TRASH_PER_REQUEST", 1000, 1, 5000)
	c.MaxTrashPerHour = l.number("MAX_TRASH_PER_HOUR", 5000, 1, 50000)
	if c.MaxTrashPerRequest > c.MaxTrashPerHour {
		l.fail("MAX_TRASH_PER_REQUEST must not be larger than MAX_TRASH_PER_HOUR")
	}
	if l.getenv("IMAP_ACCOUNTS_FILE") == "" {
		l.fail("IMAP_ACCOUNTS_FILE is required, because %s is set", because)
		return
	}
	for i, a := range accounts[account](l, "IMAP_ACCOUNTS_FILE") {
		c.Accounts = append(c.Accounts, l.account(fmt.Sprintf("IMAP_ACCOUNTS_FILE: accounts[%d]", i), a, c.Accounts))
	}
}

func (l *loader) account(where string, a account, others []trash.Account) trash.Account {
	out := trash.Account{Name: a.Name, Dir: filepath.Clean(a.Maildir), Host: a.Host, Port: a.Port, SkipHostnameCheck: a.SkipHostname,
		Username: l.secretFile(where+".username_file", a.UsernameFile), Password: l.secretFile(where+".password_file", a.PasswordFile), Trash: a.TrashOverride}
	out.ImplicitTLS, out.RootCAs = l.endpoint(where, "IMAP", a.endpoint)
	if !filepath.IsAbs(a.Maildir) {
		l.fail("%s.maildir must be the absolute path of the account's folder", where)
	} else if info, err := os.Stat(a.Maildir); err != nil {
		l.fail("%s.maildir: %w", where, err)
	} else if !info.IsDir() {
		l.fail("%s.maildir must be a folder", where)
	}
	for _, o := range others {
		if o.Name == a.Name {
			l.fail("%s.name is already the name of another account", where)
		}
		// An email must belong to a single account.
		if strings.HasPrefix(out.Dir+"/", o.Dir+"/") || strings.HasPrefix(o.Dir+"/", out.Dir+"/") {
			l.fail("%s.maildir overlaps the one of another account", where)
		}
	}
	if a.UsernameFile == "" || a.PasswordFile == "" {
		l.fail("%s needs username_file and password_file", where)
	}
	return out
}

func (l *loader) send(c *Config, because string) {
	c.MaxMessageBytes = l.number("MAX_MESSAGE_BYTES", 10<<20, 1024, 100<<20)
	c.MaxRecipients = l.number("MAX_RECIPIENTS", 20, 1, 1000)
	c.MaxSendsPerHour = l.number("MAX_SENDS_PER_HOUR", 20, 1, 10000)
	c.MaxPendingDrafts = l.number("MAX_PENDING_DRAFTS", 50, 1, 10000)
	timeout := time.Duration(l.number("SMTP_TIMEOUT_SECONDS", 60, 1, 600)) * time.Second

	if l.getenv("SMTP_ACCOUNTS_FILE") == "" {
		c.Senders = []Sender{l.onlySender(because)}
	} else {
		if name := l.firstSet(senderVariables); name != "" {
			l.fail("SMTP_ACCOUNTS_FILE cannot be combined with %s: describe every account in the file, or a single one with variables", name)
		}
		for i, a := range accounts[sender](l, "SMTP_ACCOUNTS_FILE") {
			c.Senders = append(c.Senders, l.sender(fmt.Sprintf("SMTP_ACCOUNTS_FILE: accounts[%d]", i), a, c.Senders))
		}
	}
	for i := range c.Senders {
		c.Senders[i].SMTP.Timeout = timeout
	}
}

func (l *loader) sender(where string, a sender, others []Sender) Sender {
	out := Sender{Name: a.Name, From: l.from(where+".from", a.From, where+".from_name", a.FromName),
		SMTP: smtpclient.Client{Host: a.Host, Port: a.Port, SkipHostnameCheck: a.SkipHostname,
			Username: l.secretFile(where+".username_file", a.UsernameFile), Password: l.secretFile(where+".password_file", a.PasswordFile)}}
	out.SMTP.ImplicitTLS, out.SMTP.RootCAs = l.endpoint(where, "SMTP", a.endpoint)
	for _, o := range others {
		if strings.EqualFold(o.Name, a.Name) { // a person has to tell them apart in a preview
			l.fail("%s.name is already the name of another account", where)
		}
	}
	if (a.UsernameFile == "") != (a.PasswordFile == "") {
		l.fail("%s: username_file and password_file must be set together", where)
	}
	return out
}

func (l *loader) from(addressName, address, nameName, name string) mail.Address {
	if err := message.ValidateAddress(address); err != nil {
		l.fail("%s %w", addressName, err)
	}
	if err := message.ValidateHeaderText(name); err != nil {
		l.fail("%s %w", nameName, err)
	} else if len(name) > 100 {
		l.fail("%s is too long", nameName)
	}
	return mail.Address{Name: name, Address: address}
}

// onlySender reads the account that the variables describe. Its name is its
// address, because there is no variable for it.
func (l *loader) onlySender(because string) Sender {
	out := Sender{Name: l.getenv("MAIL_FROM"), From: l.from("MAIL_FROM", l.getenv("MAIL_FROM"), "MAIL_FROM_NAME", l.getenv("MAIL_FROM_NAME")),
		SMTP: smtpclient.Client{Host: l.getenv("SMTP_HOST"), Port: l.number("SMTP_PORT", 0, 1, 65535),
			SkipHostnameCheck: l.boolean("SMTP_TLS_SKIP_HOSTNAME_CHECK"),
			Username:          l.secret("SMTP_USERNAME_FILE"), Password: l.secret("SMTP_PASSWORD_FILE")}}
	if out.SMTP.Host == "" {
		l.fail("SMTP_HOST, or SMTP_ACCOUNTS_FILE for several accounts, is required, because %s is set", because)
	}
	switch l.getenv("SMTP_TLS") {
	case "tls":
		out.SMTP.ImplicitTLS = true
	case "starttls":
	default:
		l.fail("SMTP_TLS must be tls or starttls; unencrypted SMTP is not supported")
	}
	if path := l.getenv("SMTP_CA_FILE"); path != "" {
		out.SMTP.RootCAs = l.authorities("SMTP_CA_FILE", path)
	} else if out.SMTP.SkipHostnameCheck {
		l.fail("SMTP_TLS_SKIP_HOSTNAME_CHECK requires SMTP_CA_FILE")
	}
	if (l.getenv("SMTP_USERNAME_FILE") == "") != (l.getenv("SMTP_PASSWORD_FILE") == "") {
		l.fail("SMTP_USERNAME_FILE and SMTP_PASSWORD_FILE must be set together")
	}
	return out
}
