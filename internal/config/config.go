// Package config reads the server's settings from the environment. Secrets
// are read from the files that the environment points to.
package config

import (
	"crypto/x509"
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

	"github.com/ricardoalcantara/notmuch-mcp/internal/message"
)

const minTokenLength = 32

// Reading and sending are independent. Setting any variable of a group turns it
// on, and then the group must be complete: half a configuration is an error,
// never a tool that is silently missing.
var (
	sendVariables = []string{"SMTP_HOST", "SMTP_PORT", "SMTP_TLS", "SMTP_CA_FILE", "SMTP_TLS_SKIP_HOSTNAME_CHECK",
		"SMTP_USERNAME_FILE", "SMTP_PASSWORD_FILE", "SMTP_TIMEOUT_SECONDS", "MAIL_FROM", "MAIL_FROM_NAME",
		"MAX_MESSAGE_BYTES", "MAX_RECIPIENTS", "MAX_SENDS_PER_HOUR", "MAX_PENDING_DRAFTS"}
	readVariables = []string{"NOTMUCH_CONFIG", "NOTMUCH_TIMEOUT_SECONDS", "NOTMUCH_MAX_PROCESSES", "MAX_TEXT_CHARS"}
)

// Config is a validated configuration.
type Config struct {
	Read bool // offer the tools that search and read; the notmuch settings are valid
	Send bool // offer the tools that send; the SMTP settings are valid

	NotmuchBin          string // absolute path
	NotmuchConfig       string // absolute path
	NotmuchTimeout      time.Duration
	NotmuchMaxProcesses int
	MaxTextChars        int

	SMTPHost          string
	SMTPPort          int
	ImplicitTLS       bool           // TLS from the first byte; STARTTLS otherwise
	RootCAs           *x509.CertPool // nil means the system's authorities
	SkipHostnameCheck bool
	Username          string // empty means no authentication
	Password          string
	SMTPTimeout       time.Duration

	From mail.Address

	Token        string
	ListenAddr   string
	ListenPort   int
	AllowedHosts []string

	MaxMessageBytes  int
	MaxRecipients    int
	MaxSendsPerHour  int
	MaxPendingDrafts int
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
func (l *loader) secret(name string) string {
	path := l.getenv(name)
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
	if !c.Read && !c.Send {
		l.fail("there is nothing to do: set NOTMUCH_CONFIG to read email, SMTP_HOST and the other SMTP variables to send it, or both")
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

func (l *loader) send(c *Config, because string) {
	c.SMTPHost = l.getenv("SMTP_HOST")
	c.SMTPPort = l.number("SMTP_PORT", 0, 1, 65535)
	c.SkipHostnameCheck = l.boolean("SMTP_TLS_SKIP_HOSTNAME_CHECK")
	c.Username = l.secret("SMTP_USERNAME_FILE")
	c.Password = l.secret("SMTP_PASSWORD_FILE")
	c.SMTPTimeout = time.Duration(l.number("SMTP_TIMEOUT_SECONDS", 60, 1, 600)) * time.Second
	c.From = mail.Address{Name: l.getenv("MAIL_FROM_NAME"), Address: l.getenv("MAIL_FROM")}
	c.MaxMessageBytes = l.number("MAX_MESSAGE_BYTES", 10<<20, 1024, 100<<20)
	c.MaxRecipients = l.number("MAX_RECIPIENTS", 20, 1, 1000)
	c.MaxSendsPerHour = l.number("MAX_SENDS_PER_HOUR", 20, 1, 10000)
	c.MaxPendingDrafts = l.number("MAX_PENDING_DRAFTS", 50, 1, 10000)

	if c.SMTPHost == "" {
		l.fail("SMTP_HOST is required, because %s is set", because)
	}
	switch l.getenv("SMTP_TLS") {
	case "tls":
		c.ImplicitTLS = true
	case "starttls":
	default:
		l.fail("SMTP_TLS must be tls or starttls; unencrypted SMTP is not supported")
	}
	if path := l.getenv("SMTP_CA_FILE"); path != "" {
		c.RootCAs = x509.NewCertPool()
		if data, err := os.ReadFile(path); err != nil {
			l.fail("SMTP_CA_FILE: %w", err)
		} else if !c.RootCAs.AppendCertsFromPEM(data) {
			l.fail("SMTP_CA_FILE has no valid PEM certificate")
		}
	} else if c.SkipHostnameCheck {
		// Any certificate issued to anyone by a public authority would pass.
		l.fail("SMTP_TLS_SKIP_HOSTNAME_CHECK requires SMTP_CA_FILE")
	}
	if (l.getenv("SMTP_USERNAME_FILE") == "") != (l.getenv("SMTP_PASSWORD_FILE") == "") {
		l.fail("SMTP_USERNAME_FILE and SMTP_PASSWORD_FILE must be set together")
	}
	if err := message.ValidateAddress(c.From.Address); err != nil {
		l.fail("MAIL_FROM %w", err)
	}
	if err := message.ValidateHeaderText(c.From.Name); err != nil {
		l.fail("MAIL_FROM_NAME %w", err)
	} else if len(c.From.Name) > 100 {
		l.fail("MAIL_FROM_NAME is too long")
	}
}
