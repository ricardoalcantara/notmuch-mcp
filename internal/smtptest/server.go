// Package smtptest is a fake SMTP server for tests. It listens on 127.0.0.1,
// keeps what it receives in memory, never relays anything, and can misbehave
// on request.
package smtptest

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
)

// Stage is a point of the conversation where the server drops the connection.
type Stage int

const (
	Never Stage = iota
	OnConnect
	OnRcpt         // instead of answering RCPT
	OnData         // instead of answering DATA
	DuringContent  // after the first line of the content
	AfterContent   // the whole message arrived, but no answer is sent
	GarbageContent // as AfterContent, but answers something that is not SMTP
)

// Options changes how the server behaves.
type Options struct {
	Cert        Cert
	ImplicitTLS bool
	NoStartTLS  bool
	AuthMechs   string // default "PLAIN LOGIN"
	Username    string // default "user"
	Password    string // default "password"
	RejectRcpt  string // refuse this address
	ContentCode string // answer to the content; default "250 2.0.0 Ok"
	Drop        Stage
	Hold        chan struct{} // if set, wait for it before answering the content
}

// Received is one message that the server accepted.
type Received struct {
	From string
	To   []string
	Data []byte
}

// Server is a running fake server.
type Server struct {
	Port int

	opts Options
	mu   sync.Mutex
	msgs []Received
	cmds []string
	conn int
}

// Start runs a server until the test ends.
func Start(t testing.TB, opts Options) *Server {
	t.Helper()
	if opts.AuthMechs == "" {
		opts.AuthMechs = "PLAIN LOGIN"
	}
	if opts.Username == "" {
		opts.Username, opts.Password = "user", "password"
	}
	if opts.ContentCode == "" {
		opts.ContentCode = "250 2.0.0 Ok"
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &Server{Port: l.Addr().(*net.TCPAddr).Port, opts: opts}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conn++
			s.mu.Unlock()
			go s.serve(c)
		}
	}()
	return s
}

// Messages returns the accepted messages.
func (s *Server) Messages() []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Received(nil), s.msgs...)
}

// Connections returns how many connections were opened.
func (s *Server) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn
}

// Commands returns the verbs received, over all connections.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...)
}

func (s *Server) serve(c net.Conn) {
	defer func() { c.Close() }()
	if s.opts.Drop == OnConnect {
		return
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{s.opts.Cert.TLS}}
	secure := s.opts.ImplicitTLS
	if secure {
		c = tls.Server(c, tlsConfig)
	}
	r := bufio.NewReader(c)
	say := func(format string, args ...any) { fmt.Fprintf(c, format+"\r\n", args...) }
	read := func() (string, bool) {
		line, err := r.ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err == nil
	}
	say("220 fake ESMTP")

	var cur Received
	authed := false
	for {
		line, ok := read()
		if !ok {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)
		s.mu.Lock()
		s.cmds = append(s.cmds, verb)
		s.mu.Unlock()
		switch verb {
		case "EHLO", "HELO":
			say("250-fake")
			if !secure && !s.opts.NoStartTLS {
				say("250-STARTTLS")
			}
			if secure && s.opts.AuthMechs != "none" {
				say("250-AUTH %s", s.opts.AuthMechs)
			}
			say("250 8BITMIME")
		case "STARTTLS":
			say("220 go")
			tc := tls.Server(c, tlsConfig)
			if tc.Handshake() != nil {
				return
			}
			c, r, secure = tc, bufio.NewReader(tc), true
		case "AUTH":
			authed = s.auth(arg, say, read)
			if authed {
				say("235 ok")
			} else {
				say("535 5.7.8 bad credentials")
			}
		case "MAIL":
			if !secure || !authed && s.opts.AuthMechs != "none" {
				say("530 authentication required")
				continue
			}
			cur = Received{From: address(arg)}
			say("250 ok")
		case "RCPT":
			if s.opts.Drop == OnRcpt {
				return
			}
			to := address(arg)
			if to == s.opts.RejectRcpt {
				say("550 5.1.1 no such user")
				continue
			}
			cur.To = append(cur.To, to)
			say("250 ok")
		case "DATA":
			if s.opts.Drop == OnData {
				return
			}
			say("354 go")
			data, ok := s.content(r)
			if !ok || s.opts.Drop == AfterContent {
				return
			}
			if s.opts.Hold != nil {
				<-s.opts.Hold
			}
			if s.opts.Drop == GarbageContent {
				say("what?")
				return
			}
			if strings.HasPrefix(s.opts.ContentCode, "250") {
				cur.Data = data
				s.mu.Lock()
				s.msgs = append(s.msgs, cur)
				s.mu.Unlock()
			}
			say("%s", s.opts.ContentCode)
		case "RSET", "NOOP":
			say("250 ok")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("500 unknown command")
		}
	}
}

// content reads up to the final dot and undoes dot-stuffing, byte for byte.
func (s *Server) content(r *bufio.Reader) ([]byte, bool) {
	var data bytes.Buffer
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, false
		}
		if s.opts.Drop == DuringContent {
			return nil, false
		}
		if bytes.Equal(line, []byte(".\r\n")) {
			return data.Bytes(), true
		}
		data.Write(bytes.TrimPrefix(line, []byte(".")))
	}
}

func (s *Server) auth(arg string, say func(string, ...any), read func() (string, bool)) bool {
	mech, initial, _ := strings.Cut(arg, " ")
	decode := func(v string) string {
		b, _ := base64.StdEncoding.DecodeString(v)
		return string(b)
	}
	switch mech {
	case "PLAIN":
		return decode(initial) == "\x00"+s.opts.Username+"\x00"+s.opts.Password
	case "LOGIN":
		say("334 VXNlcm5hbWU6")
		user, _ := read()
		say("334 UGFzc3dvcmQ6")
		pass, _ := read()
		return decode(user) == s.opts.Username && decode(pass) == s.opts.Password
	}
	return false
}

func address(arg string) string {
	_, rest, _ := strings.Cut(arg, "<")
	addr, _, _ := strings.Cut(rest, ">")
	return addr
}
