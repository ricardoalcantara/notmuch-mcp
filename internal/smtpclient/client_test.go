package smtpclient

import (
	"bytes"
	"context"
	"crypto/x509"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ricardoalcantara/smtp-send-mcp/internal/message"
	"github.com/ricardoalcantara/smtp-send-mcp/internal/smtptest"
)

func clientFor(s *smtptest.Server, cert smtptest.Cert) *Client {
	return &Client{
		Host: "127.0.0.1", Port: s.Port, RootCAs: cert.Pool(),
		Username: "user", Password: "password", Timeout: 5 * time.Second,
	}
}

func testMessage() *message.Message {
	return &message.Message{
		From:       "sender@example.com",
		Recipients: []string{"a@example.com", "b@example.com"},
		Raw:        []byte("Subject: x\r\n\r\n.\r\n..two dots\r\n.one dot\r\nend\r\n"),
	}
}

func TestAccepted(t *testing.T) {
	certs := map[string]smtptest.Cert{
		"private CA":        smtptest.Issued(t, nil),
		"Bridge":            smtptest.SelfSigned(t),
		"Bridge on Windows": smtptest.SelfSignedLeaf(t),
	}
	for name, cert := range certs {
		for _, implicit := range []bool{false, true} {
			for _, mechs := range []string{"PLAIN LOGIN", "LOGIN"} {
				for _, skipName := range []bool{false, true} {
					s := smtptest.Start(t, smtptest.Options{Cert: cert, ImplicitTLS: implicit, AuthMechs: mechs})
					c := clientFor(s, cert)
					c.ImplicitTLS = implicit
					c.SkipHostnameCheck = skipName
					m := testMessage()
					if r := c.Send(context.Background(), m); r.Status != Accepted {
						t.Fatalf("%s implicit=%v %s skip=%v: %+v", name, implicit, mechs, skipName, r)
					}
					got := s.Messages()
					if len(got) != 1 || got[0].From != m.From || !slices.Equal(got[0].To, m.Recipients) || !bytes.Equal(got[0].Data, m.Raw) {
						t.Fatalf("%s: received %q", name, got)
					}
				}
			}
		}
	}
}

func TestWithoutAuthentication(t *testing.T) {
	cert := smtptest.Issued(t, nil)
	s := smtptest.Start(t, smtptest.Options{Cert: cert, AuthMechs: "none"})
	c := clientFor(s, cert)
	c.Username, c.Password = "", ""
	if r := c.Send(context.Background(), testMessage()); r.Status != Accepted {
		t.Fatalf("%+v", r)
	}
}

func TestFailuresBeforeTheContentAreNotSent(t *testing.T) {
	good := smtptest.Issued(t, nil)
	expired := smtptest.Issued(t, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) })
	otherName := smtptest.Issued(t, func(c *x509.Certificate) {
		c.IPAddresses = nil
		c.DNSNames = []string{"other.example.com"}
	})
	clientOnly := smtptest.Issued(t, func(c *x509.Certificate) {
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	})
	stranger := smtptest.Issued(t, nil)
	skip := func(c *Client) { c.SkipHostnameCheck = true }

	cases := map[string]struct {
		opts   smtptest.Options
		change func(*Client)
		want   string
	}{
		"unknown authority":                    {smtptest.Options{Cert: good}, func(c *Client) { c.RootCAs = stranger.Pool() }, "certificate"},
		"unknown authority, name check off":    {smtptest.Options{Cert: good}, func(c *Client) { c.RootCAs = stranger.Pool(); c.SkipHostnameCheck = true }, "certificate"},
		"system authorities":                   {smtptest.Options{Cert: good}, func(c *Client) { c.RootCAs = nil }, "certificate"},
		"expired":                              {smtptest.Options{Cert: expired}, nil, "certificate"},
		"expired, name check off":              {smtptest.Options{Cert: expired}, skip, "certificate"},
		"not a server certificate, name off":   {smtptest.Options{Cert: clientOnly}, skip, "certificate"},
		"wrong name":                           {smtptest.Options{Cert: otherName}, nil, "certificate"},
		"no STARTTLS":                          {smtptest.Options{Cert: good, NoStartTLS: true}, nil, "STARTTLS"},
		"plain server, TLS expected":           {smtptest.Options{Cert: good}, func(c *Client) { c.ImplicitTLS = true }, "TLS"},
		"wrong password":                       {smtptest.Options{Cert: good}, func(c *Client) { c.Password = "wrong-secret" }, "535"},
		"no authentication method in common":   {smtptest.Options{Cert: good, AuthMechs: "XOAUTH2"}, nil, "authentication"},
		"a recipient is refused":               {smtptest.Options{Cert: good, RejectRcpt: "b@example.com"}, nil, "b@example.com"},
		"message refused":                      {smtptest.Options{Cert: good, ContentCode: "554 5.7.1 refused"}, nil, "554"},
		"message refused for now":              {smtptest.Options{Cert: good, ContentCode: "451 try later"}, nil, "451"},
		"connection lost while connecting":     {smtptest.Options{Cert: good, Drop: smtptest.OnConnect}, nil, ""},
		"connection lost at the recipient":     {smtptest.Options{Cert: good, Drop: smtptest.OnRcpt}, nil, ""},
		"connection lost just before the data": {smtptest.Options{Cert: good, Drop: smtptest.OnData}, nil, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := smtptest.Start(t, tc.opts)
			c := clientFor(s, tc.opts.Cert)
			if tc.change != nil {
				tc.change(c)
			}
			r := c.Send(context.Background(), testMessage())
			if r.Status != NotSent {
				t.Fatalf("%+v", r)
			}
			if !strings.Contains(r.Detail, tc.want) {
				t.Errorf("detail %q does not mention %q", r.Detail, tc.want)
			}
			if strings.Contains(r.Detail, "secret") {
				t.Errorf("detail reveals the password: %q", r.Detail)
			}
			if len(s.Messages()) != 0 {
				t.Error("the server got the message")
			}
			if s.Connections() != 1 {
				t.Errorf("%d connections", s.Connections())
			}
			if tc.want == "certificate" && slices.Contains(s.Commands(), "AUTH") {
				t.Error("the password went to a server that was not verified")
			}
			if tc.opts.RejectRcpt != "" && slices.Contains(s.Commands(), "DATA") {
				t.Error("DATA was sent although a recipient was refused")
			}
		})
	}
}

func TestWrongNameAcceptedOnlyWhenAsked(t *testing.T) {
	cert := smtptest.Issued(t, func(c *x509.Certificate) {
		c.IPAddresses = nil
		c.DNSNames = []string{"other.example.com"}
	})
	s := smtptest.Start(t, smtptest.Options{Cert: cert})
	c := clientFor(s, cert)
	c.SkipHostnameCheck = true
	if r := c.Send(context.Background(), testMessage()); r.Status != Accepted {
		t.Fatalf("%+v", r)
	}
}

func TestSkipHostnameCheckNeedsRoots(t *testing.T) {
	cert := smtptest.Issued(t, nil)
	s := smtptest.Start(t, smtptest.Options{Cert: cert})
	c := clientFor(s, cert)
	c.RootCAs, c.SkipHostnameCheck = nil, true
	if r := c.Send(context.Background(), testMessage()); r.Status != NotSent || s.Connections() != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestLostDuringTheContentIsUnknown(t *testing.T) {
	cert := smtptest.Issued(t, nil)
	for name, stage := range map[string]smtptest.Stage{
		"during the content":  smtptest.DuringContent,
		"before the answer":   smtptest.AfterContent,
		"answer is not valid": smtptest.GarbageContent,
	} {
		t.Run(name, func(t *testing.T) {
			s := smtptest.Start(t, smtptest.Options{Cert: cert, Drop: stage})
			m := testMessage()
			m.Raw = append(m.Raw, bytes.Repeat([]byte("filler line\r\n"), 200_000)...)
			if r := clientFor(s, cert).Send(context.Background(), m); r.Status != Unknown {
				t.Fatalf("%+v", r)
			}
			if s.Connections() != 1 {
				t.Errorf("%d connections: the message was tried again", s.Connections())
			}
		})
	}
}

func TestSilentServer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c := &Client{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, Timeout: 100 * time.Millisecond}
	if r := c.Send(context.Background(), testMessage()); r.Status != NotSent {
		t.Fatalf("%+v", r)
	}
}

func TestNoAnswerToTheContentIsUnknown(t *testing.T) {
	cert := smtptest.Issued(t, nil)
	hold := make(chan struct{})
	defer close(hold)
	s := smtptest.Start(t, smtptest.Options{Cert: cert, Hold: hold})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if r := clientFor(s, cert).Send(ctx, testMessage()); r.Status != Unknown {
		t.Fatalf("%+v", r)
	}
}
