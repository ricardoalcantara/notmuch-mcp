// Package smtpclient sends one message over an encrypted SMTP connection and
// reports honestly what is known about the result. It never tries twice.
package smtpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ricardoalcantara/smtp-send-mcp/internal/message"
)

// Status is what is known after an attempt.
type Status string

const (
	// Accepted means that the server took responsibility for the message. It
	// says nothing about delivery.
	Accepted Status = "accepted_by_server"
	// NotSent means that the server certainly did not take the message.
	NotSent Status = "not_sent"
	// Unknown means that the connection failed after the content started to be
	// transmitted, so the server may or may not have taken the message.
	Unknown Status = "unknown_result"
)

// Result is the outcome of Send.
type Result struct {
	Status Status
	Detail string // for the caller; may quote the server's answer
	Code   int    // SMTP code of a refusal, or 0
}

// contentTimeout is how long to wait for the answer to the content, as
// recommended by RFC 5321. Some servers relay the message before answering.
const contentTimeout = 10 * time.Minute

// Client describes the only server that messages go to.
type Client struct {
	Host              string
	Port              int
	ImplicitTLS       bool           // TLS from the first byte; STARTTLS otherwise
	RootCAs           *x509.CertPool // nil means the system's authorities
	SkipHostnameCheck bool           // requires RootCAs
	Username          string         // empty means no authentication
	Password          string
	Timeout           time.Duration // for each network operation
}

// Send makes a single attempt to send m.
func (c *Client) Send(ctx context.Context, m *message.Message) Result {
	tlsConfig, err := c.tlsConfig()
	if err != nil {
		return notSent("TLS configuration", err)
	}
	dialer := net.Dialer{Timeout: c.Timeout}
	tcp, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return notSent("could not connect to the SMTP server", err)
	}
	defer tcp.Close()
	defer context.AfterFunc(ctx, func() { tcp.Close() })()
	slow := &timeoutConn{Conn: tcp}
	slow.timeout.Store(int64(c.Timeout))

	var conn net.Conn = slow
	if c.ImplicitTLS {
		tc := tls.Client(slow, tlsConfig)
		if err := tc.HandshakeContext(ctx); err != nil {
			return notSent("TLS handshake failed", err)
		}
		conn = tc
	}
	client, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		return notSent("the SMTP server did not greet", err)
	}
	if !c.ImplicitTLS {
		if err := client.Hello("localhost"); err != nil {
			return notSent("EHLO failed", err)
		}
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return notSent("the SMTP server does not offer STARTTLS, and unencrypted sending is not supported", nil)
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return notSent("STARTTLS failed", err)
		}
	}
	if c.Username != "" {
		if err := c.authenticate(client); err != nil {
			return notSent("authentication failed", err)
		}
	}
	if err := client.Mail(m.From); err != nil {
		return notSent("the sender was refused", err)
	}
	// All or nothing: a message that was approved for a list of recipients is
	// not sent to only some of them.
	for _, to := range m.Recipients {
		if err := client.Rcpt(to); err != nil {
			client.Quit()
			return notSent("nothing was sent to anyone, because the recipient "+to+" was refused", err)
		}
	}
	content, err := client.Data()
	if err != nil {
		return notSent("the SMTP server did not accept the start of the message", err)
	}

	// From here on, only an explicit answer tells what happened.
	if _, err := content.Write(m.Raw); err != nil {
		return unknown(err)
	}
	slow.timeout.Store(int64(max(c.Timeout, contentTimeout)))
	if err := content.Close(); err != nil {
		var refusal *textproto.Error
		if errors.As(err, &refusal) && refusal.Code >= 400 && refusal.Code <= 599 {
			return notSent("the SMTP server refused the message", err)
		}
		return unknown(err)
	}
	slow.timeout.Store(int64(5 * time.Second))
	client.Quit() // the message is already accepted, whatever this returns
	return Result{Status: Accepted, Detail: "The SMTP server accepted the message. This does not mean that it was delivered."}
}

func (c *Client) tlsConfig() (*tls.Config, error) {
	cfg := &tls.Config{ServerName: c.Host, RootCAs: c.RootCAs, MinVersion: tls.VersionTLS12}
	if !c.SkipHostnameCheck {
		return cfg, nil
	}
	if c.RootCAs == nil {
		return nil, errors.New("the host name check can only be turned off together with a CA file")
	}
	// crypto/tls cannot turn off only the name check. InsecureSkipVerify turns
	// off its whole verification, and VerifyConnection, which runs on every
	// handshake, does the same verification again without the name.
	cfg.InsecureSkipVerify = true
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("the server sent no certificate")
		}
		opts := x509.VerifyOptions{
			Roots:         c.RootCAs,
			Intermediates: x509.NewCertPool(),
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		for _, cert := range cs.PeerCertificates[1:] {
			opts.Intermediates.AddCert(cert)
		}
		if _, err := cs.PeerCertificates[0].Verify(opts); err != nil {
			return &tls.CertificateVerificationError{UnverifiedCertificates: cs.PeerCertificates, Err: err}
		}
		return nil
	}
	return cfg, nil
}

func (c *Client) authenticate(client *smtp.Client) error {
	_, offered := client.Extension("AUTH")
	for _, mech := range strings.Fields(strings.ToUpper(offered)) {
		if mech == "PLAIN" {
			return client.Auth(smtp.PlainAuth("", c.Username, c.Password, c.Host))
		}
	}
	for _, mech := range strings.Fields(strings.ToUpper(offered)) {
		if mech == "LOGIN" {
			return client.Auth(&loginAuth{c.Username, c.Password})
		}
	}
	return errors.New("the SMTP server offers neither PLAIN nor LOGIN authentication")
}

// loginAuth is the LOGIN mechanism, which net/smtp does not have.
type loginAuth struct{ username, password string }

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("refusing to send the password without TLS")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(prompt []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(prompt))) {
	case "username:":
		return []byte(a.username), nil
	case "password:":
		return []byte(a.password), nil
	}
	return nil, errors.New("unexpected LOGIN prompt")
}

// timeoutConn renews the deadline on every read and write, so that a large
// message has the time it needs but a stalled connection does not hang.
type timeoutConn struct {
	net.Conn
	timeout atomic.Int64
}

func (c *timeoutConn) Read(b []byte) (int, error) {
	c.Conn.SetReadDeadline(time.Now().Add(time.Duration(c.timeout.Load())))
	return c.Conn.Read(b)
}

func (c *timeoutConn) Write(b []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(time.Duration(c.timeout.Load())))
	return c.Conn.Write(b)
}

func notSent(what string, err error) Result {
	r := Result{Status: NotSent, Detail: "Not sent: " + what + "."}
	if err != nil {
		r.Detail = "Not sent: " + what + ": " + describe(err)
	}
	var refusal *textproto.Error
	if errors.As(err, &refusal) {
		r.Code = refusal.Code
	}
	return r
}

func unknown(err error) Result {
	return Result{
		Status: Unknown,
		Detail: "Unknown result: the connection failed after the content started to be transmitted, so the message may or may not have been sent. " +
			"Do not send it again before the user checks the sent folder or asks the recipient. Cause: " + describe(err),
	}
}

// describe makes an error, which may quote the server, fit on one short line.
func describe(err error) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, err.Error())
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return s
}
