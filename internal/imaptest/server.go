// Package imaptest is a small IMAP server with invented messages, for tests.
// It listens on 127.0.0.1, forgets everything when it stops, and can fail on
// purpose. It does what a client asks for even when that is a mistake: a plain
// EXPUNGE really removes every message marked as deleted.
package imaptest

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"mime"
	"net"
	"net/mail"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/smtptest"
)

// Message is a message in a folder.
type Message struct {
	UID     uint32
	Raw     string
	Seen    bool
	Deleted bool
}

// Folder is a folder of the account. Names are as sent by the server, which
// means in modified UTF-7.
type Folder struct {
	Name        string
	Attrs       string // such as \Trash
	UIDValidity uint32
	ReadOnly    bool
	Messages    []*Message
	next        uint32
}

// Action is what a Hook makes of a command.
type Action int

const (
	Obey       Action = iota
	Refuse            // answer NO and do nothing
	DropBefore        // close the connection without doing it
	DropAfter         // do it, and close the connection without an answer
	Stall             // never answer
)

// Options configures a Server.
type Options struct {
	Cert     smtptest.Cert
	StartTLS bool // otherwise TLS from the first byte
	NoTLS    bool // with StartTLS: do not offer it
	Caps     string
	Delim    string // default: /
	Hook     func(command string) Action
	// CopyUID changes the COPYUID that tells where a message was copied to; an
	// empty result leaves it out. It is only sent with UIDPLUS.
	CopyUID func(validity, from, to uint32) string
	// TaggedCopyUID sends the COPYUID of a MOVE with its final answer, instead
	// of before it.
	TaggedCopyUID bool
	// Strict imitates a provider that finds an email only by the whole value of
	// a header, with its < and >, and that rewrites the fields that it sends
	// for HEADER.FIELDS. The whole header is sent as it was received.
	Strict bool
	// Blind is a folder whose searches find nothing, whatever it has.
	Blind string
	// Bare makes the server leave the header out of the answer to a FETCH in
	// this folder.
	Bare func(folder string) bool
}

// The user name and the password that the server accepts. The password needs
// quoting.
const (
	Username = "user@example.com"
	Password = `p"a\ss word`
)

// Server is a running server.
type Server struct {
	Port int
	opts Options

	mu       sync.Mutex
	folders  []*Folder
	commands []string
	open     int
	mostOpen int
}

// Start runs a server until the test ends.
func Start(t testing.TB, opts Options) *Server {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if opts.Delim == "" {
		opts.Delim = "/"
	}
	s := &Server{Port: l.Addr().(*net.TCPAddr).Port, opts: opts}
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				stop := make(chan struct{})
				defer close(stop)
				go func() {
					select {
					case <-done:
					case <-stop:
					}
					c.Close()
				}()
				s.count(1)
				// A client that got the answer to its LOGOUT is gone, even if
				// this goroutine has not finished.
				leave := sync.OnceFunc(func() { s.count(-1) })
				defer leave()
				s.serve(c, done, leave)
			})
		}
	})
	t.Cleanup(func() { close(done); l.Close(); wg.Wait() })
	return s
}

func (s *Server) count(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open += n
	s.mostOpen = max(s.mostOpen, s.open)
}

// MostConnections is the largest number of connections open at the same time.
func (s *Server) MostConnections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mostOpen
}

// Folder returns a folder, creating it if needed.
func (s *Server) Folder(name, attrs string) *Folder {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.find(name); f != nil {
		return f
	}
	f := &Folder{Name: name, Attrs: attrs, UIDValidity: 1, next: 1}
	s.folders = append(s.folders, f)
	return f
}

// Add puts a message in a folder.
func (s *Server) Add(folder, raw string) *Message {
	f := s.Folder(folder, "")
	s.mu.Lock()
	defer s.mu.Unlock()
	return f.add(raw)
}

func (f *Folder) add(raw string) *Message {
	m := &Message{UID: f.next, Raw: strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\n", "\r\n")}
	f.next++
	f.Messages = append(f.Messages, m)
	return m
}

// Renumber gives the folder a new UIDVALIDITY and its messages other UIDs, in
// the reverse order, as when a provider rebuilds a folder.
func (s *Server) Renumber(folder string) {
	f := s.Folder(folder, "")
	s.mu.Lock()
	defer s.mu.Unlock()
	f.UIDValidity++
	slices.Reverse(f.Messages)
	for i, m := range f.Messages {
		m.UID = uint32(i + 1)
	}
}

// Remove takes the messages with this subject out of a folder, as when the
// provider does it by itself.
func (s *Server) Remove(folder, subject string) {
	f := s.Folder(folder, "")
	s.mu.Lock()
	defer s.mu.Unlock()
	f.Messages = slices.DeleteFunc(f.Messages, func(m *Message) bool { return strings.Contains(m.Raw, "\r\nSubject: "+subject+"\r\n") })
}

// Subjects lists what is in a folder, with a mark on messages that are marked
// as deleted or that were marked as read.
func (s *Server) Subjects(folder string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	if f := s.find(folder); f != nil {
		for _, m := range f.Messages {
			subject := strings.TrimPrefix(regexp.MustCompile(`(?m)^Subject: [^\r]*`).FindString(m.Raw), "Subject: ")
			if m.Deleted {
				subject += " (deleted)"
			}
			if m.Seen {
				subject += " (seen)"
			}
			out = append(out, subject)
		}
	}
	return strings.Join(out, ", ")
}

// Commands lists the commands received, without their tags and arguments.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commands)
}

func (s *Server) find(name string) *Folder {
	for _, f := range s.folders {
		if f.Name == name || strings.EqualFold(name, "INBOX") && strings.EqualFold(f.Name, name) {
			return f
		}
	}
	return nil
}

// field is a header field. Its raw form has every line that it is folded in.
type field struct{ name, value, raw string }

func fields(message string) []field {
	var out []field
	head, _, _ := strings.Cut(message, "\r\n\r\n")
	for l := range strings.SplitSeq(strings.TrimSuffix(head, "\r\n"), "\r\n") {
		if last := len(out) - 1; last >= 0 && (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) {
			out[last].value += l
			out[last].raw += l + "\r\n"
			continue
		}
		name, value, _ := strings.Cut(l, ":")
		out = append(out, field{name, value, l + "\r\n"})
	}
	for i := range out {
		out[i].value = strings.TrimSpace(out[i].value)
	}
	return out
}

// rewritten is the field with the same meaning and other bytes: a name without
// quotes, a date in UTC and a subject encoded in another way.
func (f field) rewritten() string {
	value := f.value
	switch strings.ToLower(f.name) {
	case "from":
		value = strings.ReplaceAll(value, `"`, "")
	case "date":
		if t, err := mail.ParseDate(value); err == nil {
			value = t.UTC().Format(time.RFC1123Z)
		}
	case "subject":
		if text, err := new(mime.WordDecoder).DecodeHeader(value); err == nil {
			value = mime.BEncoding.Encode("UTF-8", text)
		}
	}
	return f.name + ": " + value + "\r\n"
}

func quote(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }

var literal = regexp.MustCompile(`\{(\d+)\+?\}$`)

// readCommand reads a command and turns its literals into quoted strings.
func readCommand(r *bufio.Reader, w io.Writer) (string, error) {
	var out strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		line = strings.TrimRight(line, "\r\n")
		m := literal.FindStringSubmatchIndex(line)
		if m == nil {
			out.WriteString(line)
			return out.String(), nil
		}
		n, _ := strconv.Atoi(line[m[2]:m[3]])
		if !strings.HasSuffix(line, "+}") {
			fmt.Fprint(w, "+ go on\r\n")
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(r, data); err != nil {
			return "", err
		}
		out.WriteString(line[:m[0]] + quote(string(data)))
	}
}

var word = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|[^ "]+`)

// words splits the arguments and removes the quotes.
func words(s string) []string {
	var out []string
	for _, w := range word.FindAllString(s, -1) {
		if strings.HasPrefix(w, `"`) {
			w = regexp.MustCompile(`\\(.)`).ReplaceAllString(w[1:len(w)-1], "$1")
		}
		out = append(out, w)
	}
	return out
}

func (s *Server) serve(c net.Conn, done <-chan struct{}, leave func()) {
	config := &tls.Config{Certificates: []tls.Certificate{s.opts.Cert.TLS}}
	secure := !s.opts.StartTLS
	if secure {
		c = tls.Server(c, config)
	}
	defer c.Close()
	r := bufio.NewReader(c)
	fmt.Fprint(c, "* OK ready\r\n")
	var selected *Folder
	loggedIn := false
	for {
		line, err := readCommand(r, c)
		if err != nil {
			return
		}
		tag, rest, _ := strings.Cut(line, " ")
		args := words(rest)
		if len(args) == 0 {
			fmt.Fprintf(c, "%s BAD what\r\n", tag)
			continue
		}
		name := strings.ToUpper(args[0])
		args = args[1:]
		if name == "UID" && len(args) > 0 {
			name += " " + strings.ToUpper(args[0])
			args = args[1:]
		}
		action := Obey
		if s.opts.Hook != nil {
			action = s.opts.Hook(name)
		}
		s.mu.Lock()
		s.commands = append(s.commands, name)
		s.mu.Unlock()
		switch action {
		case Refuse:
			fmt.Fprintf(c, "%s NO [CANNOT] refused on\u202E purpose\r\n", tag)
			continue
		case DropBefore:
			return
		case Stall:
			<-done
			return
		}

		var out strings.Builder
		answer := "OK done"
		switch {
		case name == "CAPABILITY":
			fmt.Fprintf(&out, "* CAPABILITY IMAP4rev1 %s", s.opts.Caps)
			if !secure && !s.opts.NoTLS {
				out.WriteString(" STARTTLS LOGINDISABLED")
			}
			out.WriteString("\r\n")
		case name == "LOGOUT":
			leave()
			fmt.Fprintf(c, "* BYE bye\r\n%s OK bye\r\n", tag)
			return
		case name == "STARTTLS" && !secure && !s.opts.NoTLS:
			fmt.Fprintf(c, "%s OK go\r\n", tag)
			tc := tls.Server(c, config)
			c, r, secure = tc, bufio.NewReader(tc), true
			continue
		case name == "LOGIN":
			loggedIn = secure && len(args) == 2 && args[0] == Username && args[1] == Password
			if !loggedIn {
				answer = "NO [AUTHENTICATIONFAILED] wrong"
			}
		case !loggedIn:
			answer = "BAD log in first"
		default:
			s.mu.Lock()
			answer = s.obey(&out, name, args, rest, &selected)
			s.mu.Unlock()
		}
		if action == DropAfter {
			return
		}
		fmt.Fprintf(c, "%s%s %s\r\n", out.String(), tag, answer)
	}
}

func (s *Server) has(capability string) bool {
	return slices.Contains(strings.Fields(s.opts.Caps), capability)
}

// obey runs a command that needs a login. The caller holds the lock.
func (s *Server) obey(out *strings.Builder, name string, args []string, line string, selected **Folder) string {
	switch name {
	case "NOOP":
		return "OK done"
	case "LIST":
		for _, f := range s.folders {
			fmt.Fprintf(out, "* LIST (%s) %s %s\r\n", f.Attrs, quote(s.opts.Delim), quote(f.Name))
		}
		return "OK done"
	case "SELECT", "EXAMINE":
		*selected = nil
		f := s.find(args[0])
		if f == nil {
			return "NO [NONEXISTENT] no such folder"
		}
		*selected = f
		fmt.Fprintf(out, "* %d EXISTS\r\n* OK [UIDVALIDITY %d] ok\r\n", len(f.Messages), f.UIDValidity)
		if f.ReadOnly || name == "EXAMINE" {
			return "OK [READ-ONLY] done"
		}
		return "OK [READ-WRITE] done"
	}
	f := *selected
	if f == nil {
		return "BAD select a folder first"
	}
	remove := func(gone func(*Message) bool) {
		for i := 0; i < len(f.Messages); {
			if gone(f.Messages[i]) {
				f.Messages = slices.Delete(f.Messages, i, i+1)
				fmt.Fprintf(out, "* %d EXPUNGE\r\n", i+1)
			} else {
				i++
			}
		}
	}
	deleted := func(m *Message) bool { return m.Deleted }
	switch name {
	case "UNSELECT":
		*selected = nil
		return "OK done"
	case "CLOSE":
		remove(deleted)
		out.Reset()
		*selected = nil
		return "OK done"
	case "EXPUNGE":
		remove(deleted)
		return "OK done"
	case "UID SEARCH":
		if len(args) != 3 || strings.ToUpper(args[0]) != "HEADER" {
			return "BAD only UID SEARCH HEADER is supported"
		}
		out.WriteString("* SEARCH")
		for _, m := range f.Messages {
			if f.Name != s.opts.Blind && slices.ContainsFunc(fields(m.Raw), func(h field) bool {
				return strings.EqualFold(h.name, args[1]) && (strings.EqualFold(h.value, args[2]) ||
					!s.opts.Strict && strings.Contains(strings.ToLower(h.value), strings.ToLower(args[2])))
			}) {
				fmt.Fprintf(out, " %d", m.UID)
			}
		}
		out.WriteString("\r\n")
		return "OK done"
	}

	// The other commands start with a set of UIDs.
	if len(args) == 0 {
		return "BAD no UIDs"
	}
	in := func(m *Message) bool {
		for part := range strings.SplitSeq(args[0], ",") {
			from, to, isRange := strings.Cut(part, ":")
			if !isRange {
				to = from
			}
			a, _ := strconv.ParseUint(from, 10, 32)
			b, _ := strconv.ParseUint(to, 10, 32)
			if m.UID >= uint32(a) && m.UID <= uint32(b) {
				return true
			}
		}
		return false
	}
	switch {
	case name == "UID FETCH":
		m := regexp.MustCompile(`(?i)BODY(\.PEEK)?\[(HEADER(?:\.FIELDS \(([^)]*)\))?)\]`).FindStringSubmatch(line)
		if m == nil {
			return "BAD only the header can be fetched"
		}
		only := words(m[3])
		bare := s.opts.Bare != nil && s.opts.Bare(f.Name)
		for i, msg := range f.Messages {
			if !in(msg) {
				continue
			}
			if bare {
				fmt.Fprintf(out, "* %d FETCH (UID %d)\r\n", i+1, msg.UID)
				continue
			}
			msg.Seen = msg.Seen || m[1] == ""
			var head strings.Builder
			for _, h := range fields(msg.Raw) {
				switch {
				case len(only) == 0:
					head.WriteString(h.raw)
				case !slices.ContainsFunc(only, func(name string) bool { return strings.EqualFold(name, h.name) }):
				case s.opts.Strict:
					head.WriteString(h.rewritten())
				default:
					head.WriteString(h.raw)
				}
			}
			head.WriteString("\r\n")
			fmt.Fprintf(out, "* %d FETCH (UID %d BODY[%s] {%d}\r\n%s)\r\n", i+1, msg.UID, m[2], head.Len(), head.String())
		}
		return "OK done"
	case f.ReadOnly:
		return "NO [READ-ONLY] no"
	case name == "UID COPY" || name == "UID MOVE" && s.has("MOVE"):
		to := s.find(args[1])
		if to == nil {
			return "NO [TRYCREATE] no such folder"
		}
		code := ""
		for _, m := range slices.Clone(f.Messages) {
			if in(m) {
				copied := to.add(m.Raw)
				copied.Deleted = m.Deleted
				code = fmt.Sprintf("%d %d %d", to.UIDValidity, m.UID, copied.UID)
				if s.opts.CopyUID != nil {
					code = s.opts.CopyUID(to.UIDValidity, m.UID, copied.UID)
				}
			}
		}
		if code != "" && s.has("UIDPLUS") {
			code = "[COPYUID " + code + "] "
		} else {
			code = ""
		}
		if name == "UID MOVE" {
			if code != "" && !s.opts.TaggedCopyUID {
				fmt.Fprintf(out, "* OK %smoved\r\n", code)
				code = ""
			}
			remove(in)
		}
		return "OK " + code + "done"
	case name == "UID STORE":
		for _, m := range f.Messages {
			if in(m) && strings.Contains(line, `+FLAGS`) && strings.Contains(line, `\Deleted`) {
				m.Deleted = true
			}
		}
		return "OK done"
	case name == "UID EXPUNGE" && s.has("UIDPLUS"):
		remove(func(m *Message) bool { return m.Deleted && in(m) })
		return "OK done"
	}
	return "BAD unknown command"
}
