// Package trash moves emails to the trash of their IMAP account. It never
// deletes: an email that cannot be moved safely stays where it is. It never
// tries twice, and reports honestly what is known about each email.
package trash

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/ricardoalcantara/notmuch-mcp/internal/mail"
	"github.com/ricardoalcantara/notmuch-mcp/internal/tlsconf"
)

// Status is what is known about an email after an attempt.
type Status string

const (
	Moved    Status = "moved"
	NotMoved Status = "not_moved"
	// Unknown means that the connection failed while the email was being moved.
	Unknown Status = "unknown_result"
)

// Result is what happened to one email.
type Result struct {
	Status Status
	Detail string // for the caller; may quote the server's answer
}

// Account is an IMAP account that is synchronized to a folder of this machine.
type Account struct {
	Name              string
	Dir               string // the folder, as in the paths that notmuch reports
	Host              string
	Port              int
	ImplicitTLS       bool           // TLS from the first byte; STARTTLS otherwise
	RootCAs           *x509.CertPool // nil means the system's authorities
	SkipHostnameCheck bool           // requires RootCAs
	Username          string
	Password          string
	Trash             string // empty: the folder that the server marks as \Trash
}

// Folder returns the folder that a message file is in, which is the path
// between the folder of the account and cur or new.
func (a *Account) Folder(file string) (string, bool) {
	rest, ok := strings.CutPrefix(file, strings.TrimSuffix(a.Dir, "/")+"/")
	if !ok || path.Clean(file) != file {
		return "", false
	}
	dir := path.Dir(rest)
	folder, sub := path.Dir(dir), path.Base(dir)
	if folder == "." || sub != "cur" && sub != "new" {
		return "", false
	}
	return folder, true
}

// headerFields are the ones that identify an email.
var headerFields = []string{"Message-ID", "From", "Subject", "Date"}

// Header is what an email on the server must have in common with the one that
// the user approved. A Message-ID is not enough, because whoever writes an
// email chooses it.
type Header struct{ MessageID, From, Subject, Date string }

// ParseHeader reads the header of a message as it is written, without decoding
// it. Only white space, which changes when a line is folded, is normalized. The
// values of a repeated field are kept on separate lines.
func ParseHeader(raw []byte) Header {
	var h Header
	var current *string
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			break
		}
		text := line
		if line[0] != ' ' && line[0] != '\t' {
			var name string
			name, text, _ = strings.Cut(line, ":")
			current = nil
			for i, to := range []*string{&h.MessageID, &h.From, &h.Subject, &h.Date} {
				if strings.EqualFold(strings.TrimSpace(name), headerFields[i]) {
					current = to
					*to += "\n"
				}
			}
		}
		if current != nil {
			*current += " " + text
		}
	}
	for _, v := range []*string{&h.MessageID, &h.From, &h.Subject, &h.Date} {
		lines := strings.Split(strings.TrimPrefix(*v, "\n"), "\n")
		for i, l := range lines {
			lines[i] = strings.Join(strings.Fields(l), " ")
		}
		*v = strings.Join(lines, "\n")
	}
	return h
}

// HasID reports whether the header has exactly one Message-ID, and it is id.
func (h Header) HasID(id string) bool { return id != "" && h.MessageID == "<"+id+">" }

// Email is one copy of a message, in one folder of the account.
type Email struct {
	ID     string // Message-ID without <>
	Folder string // as returned by Account.Folder
	Header Header
}

// maxCandidates is how many emails with the same Message-ID are looked at.
const maxCandidates = 50

// Mover moves emails of one account, over one connection at a time.
type Mover struct {
	account Account
	timeout time.Duration
	turn    chan struct{}
}

// New returns a Mover. The timeout is for each network operation.
func New(a Account, timeout time.Duration) *Mover {
	return &Mover{account: a, timeout: timeout, turn: make(chan struct{}, 1)}
}

// Move makes a single attempt to move each email to the trash, and returns a
// result for each one, in the same order.
func (m *Mover) Move(ctx context.Context, emails []Email) []Result {
	results := make([]Result, len(emails))
	set := func(which []int, status Status, detail string) {
		for _, i := range which {
			if results[i].Status == "" {
				results[i] = Result{status, detail}
			}
		}
	}
	all := make([]int, len(emails))
	for i := range emails {
		all[i] = i
	}
	select {
	case m.turn <- struct{}{}:
		defer func() { <-m.turn }()
	case <-ctx.Done():
		set(all, NotMoved, "Not moved: another request is using this account, and it took too long.")
		return results
	}
	s, err := m.connect(ctx)
	if err != nil {
		set(all, NotMoved, "Not moved: "+describe(err))
		return results
	}
	defer s.close()

	// Emails of the same folder go together, to open each folder once.
	var order []string
	byFolder := map[string][]int{}
	for i, e := range emails {
		if byFolder[e.Folder] == nil {
			order = append(order, e.Folder)
		}
		byFolder[e.Folder] = append(byFolder[e.Folder], i)
	}
	for _, folder := range order {
		if s.moveFolder(folder, emails, byFolder[folder], set); s.lost {
			set(all, NotMoved, "Not moved: the connection failed before this email was tried.")
			break
		}
	}
	return results
}

// session is a connection that is logged in and knows where the trash is.
type session struct {
	conn    net.Conn
	client  *imapclient.Client
	timeout time.Duration
	unwatch func() bool
	folders []folder
	trash   string // as named by the server
	lost    bool   // the connection failed
}

func (m *Mover) connect(ctx context.Context) (*session, error) {
	a := &m.account
	config, err := tlsconf.New(a.Host, a.RootCAs, a.SkipHostnameCheck)
	if err != nil {
		return nil, fmt.Errorf("TLS configuration: %w", err)
	}
	dialer := net.Dialer{Timeout: m.timeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(a.Host, strconv.Itoa(a.Port)))
	if err != nil {
		return nil, fmt.Errorf("could not connect to the IMAP server: %w", err)
	}
	s := &session{conn: conn, timeout: m.timeout, unwatch: context.AfterFunc(ctx, func() { conn.Close() })}
	if err := s.start(a, config); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *session) start(a *Account, config *tls.Config) error {
	err := s.do(func() (err error) {
		if a.ImplicitTLS {
			secure := tls.Client(s.conn, config)
			if err := secure.Handshake(); err != nil {
				return err
			}
			s.client = imapclient.New(secure, nil)
			return s.client.WaitGreeting()
		}
		s.client, err = imapclient.NewStartTLS(s.conn, &imapclient.Options{TLSConfig: config})
		return err
	})
	if err != nil {
		return fmt.Errorf("could not open a secure connection to the IMAP server: %w", err)
	}
	if err := s.do(func() error { return s.client.Login(a.Username, a.Password).Wait() }); err != nil {
		return fmt.Errorf("could not log in to the IMAP server: %w", err)
	}
	// Ask again: what the server supports can change after the login.
	if err := s.do(func() error { _, err := s.client.Capability().Wait(); return err }); err != nil {
		return fmt.Errorf("could not ask the IMAP server what it supports: %w", err)
	}
	if caps := s.client.Caps(); !caps.Has(imap.CapMove) && !caps.Has(imap.CapUIDPlus) {
		return errors.New("the IMAP server supports neither MOVE nor UIDPLUS, and without them other emails could be deleted")
	}
	return s.findFolders(a.Trash)
}

// do gives an operation its time limit. The library has none while it waits
// for an answer, and closing the connection is the only way to interrupt it.
func (s *session) do(operation func() error) error {
	defer time.AfterFunc(s.timeout, func() { s.conn.Close() }).Stop()
	err := operation()
	if err != nil && !refused(err) {
		s.lost = true
	}
	return err
}

// refused tells the server's explicit no from a failure that says nothing
// about what the server did.
func refused(err error) bool {
	var answer *imap.Error
	return errors.As(err, &answer) && (answer.Type == imap.StatusResponseTypeNo || answer.Type == imap.StatusResponseTypeBad)
}

func (s *session) close() {
	if s.client != nil {
		if !s.lost {
			// LOGOUT leaves the folder without expunging it, unlike CLOSE.
			s.timeout = min(s.timeout, 5*time.Second)
			s.do(func() error { return s.client.Logout().Wait() })
		}
		s.client.Close()
	}
	s.conn.Close()
	s.unwatch()
}

func (s *session) findFolders(trash string) error {
	var options *imap.ListOptions
	if caps := s.client.Caps(); caps.Has(imap.CapSpecialUse) && caps.Has(imap.CapListExtended) {
		options = &imap.ListOptions{ReturnSpecialUse: true}
	}
	var marked []string
	err := s.do(func() error {
		list, err := s.client.List("", "*", options).Collect()
		for _, l := range list {
			f := folder{name: l.Mailbox, delim: l.Delim}
			for _, attr := range l.Attrs {
				if strings.EqualFold(string(attr), string(imap.MailboxAttrTrash)) {
					marked = append(marked, l.Mailbox)
				}
			}
			s.folders = append(s.folders, f)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("could not list the folders of the account: %w", err)
	}
	if trash != "" {
		if s.trash, err = s.find(trash); err != nil {
			return fmt.Errorf("the configured trash: %w", err)
		}
		return nil
	}
	if len(marked) != 1 {
		return fmt.Errorf("the server marks %d folders as the trash; the name of the folder must be configured", len(marked))
	}
	s.trash = marked[0]
	return nil
}

// find returns the server's name of a folder of this machine.
func (s *session) find(local string) (string, error) {
	var found []string
	for _, f := range s.folders {
		if f.matches(local) {
			found = append(found, f.name)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("%d folders of the server match its name", len(found))
	}
	return found[0], nil
}

// moveFolder moves the emails that are in one folder. It leaves without a
// result the ones that were not tried because the connection failed.
func (s *session) moveFolder(local string, emails []Email, which []int, set func([]int, Status, string)) {
	name, err := s.find(local)
	if err != nil {
		set(which, NotMoved, "Not moved: could not tell which folder it is in: "+describe(err))
		return
	}
	if name == s.trash {
		set(which, NotMoved, "Not moved: it is already in the trash.")
		return
	}
	var selected *imap.SelectData
	if err := s.do(func() (err error) { selected, err = s.client.Select(name, nil).Wait(); return err }); err != nil {
		set(which, NotMoved, "Not moved: could not open the folder: "+describe(err))
		return
	}
	if selected.ReadOnly {
		set(which, NotMoved, "Not moved: the server says that the folder is read-only.")
		return
	}

	// Copies with the same header cannot be told apart, so they are moved only
	// if all of them were approved.
	var order []Email
	same := map[Email][]int{}
	for _, i := range which {
		if same[emails[i]] == nil {
			order = append(order, emails[i])
		}
		same[emails[i]] = append(same[emails[i]], i)
	}
	for _, e := range order {
		uids, err := s.locate(e, len(same[e]))
		if err != nil {
			set(same[e], NotMoved, "Not moved: "+describe(err))
		}
		for n, uid := range uids {
			r := s.move(uid)
			set(same[e][n:n+1], r.Status, r.Detail)
			if s.lost {
				break
			}
		}
		if s.lost {
			return
		}
	}
}

// locate finds the want emails of the open folder that are e, or fails.
func (s *session) locate(e Email, want int) ([]imap.UID, error) {
	var candidates imap.UIDSet
	err := s.do(func() error {
		data, err := s.client.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: e.ID}}}, nil).Wait()
		if err == nil {
			candidates, _ = data.All.(imap.UIDSet)
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("could not search the folder: %w", err)
	}
	uids, ok := candidates.Nums()
	if !ok || len(uids) > maxCandidates {
		return nil, errors.New("too many emails of the folder have this Message-ID")
	}
	var found []imap.UID
	sameID := 0
	if len(uids) > 0 {
		// Peek: looking at an email must not mark it as read.
		section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, HeaderFields: headerFields, Peek: true}
		err := s.do(func() error {
			messages, err := s.client.Fetch(candidates, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
			for _, m := range messages {
				if m.UID == 0 || len(m.BodySection) != 1 {
					continue
				}
				h := ParseHeader(m.BodySection[0].Bytes)
				if strings.Contains(h.MessageID, "<"+e.ID+">") {
					sameID++
				}
				if h == e.Header && h.HasID(e.ID) {
					found = append(found, m.UID)
				}
			}
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("could not check the email on the server: %w", err)
		}
	}
	switch {
	case len(found) == want:
		return found, nil
	case len(found) > 0:
		return nil, fmt.Errorf("the folder has %d emails that look the same, and %d approved", len(found), want)
	case sameID > 0:
		return nil, errors.New("the email with this Message-ID on the server has a different header than the approved one")
	}
	return nil, errors.New("it is not in the folder, or the server does not find it by its Message-ID; it may have been moved already")
}

const mayRepeat = " The email may be in its folder, in the trash or in both. Look there before trying again. Cause: "

// move moves a single email of the open folder.
func (s *session) move(uid imap.UID) Result {
	set := imap.UIDSetNum(uid)
	// Without MOVE, the library's Move copies, marks and expunges without
	// waiting to know if the copy worked, so that case is handled below.
	if s.client.Caps().Has(imap.CapMove) {
		err := s.do(func() error { _, err := s.client.Move(set, s.trash).Wait(); return err })
		switch {
		case err == nil:
			return Result{Moved, "Moved to the trash."}
		case refused(err):
			return Result{NotMoved, "Not moved: the server refused: " + describe(err)}
		}
		return Result{Unknown, "Unknown result: the connection failed during the move." + mayRepeat + describe(err)}
	}
	if !s.client.Caps().Has(imap.CapUIDPlus) {
		return Result{NotMoved, "Not moved: the server cannot move emails safely."}
	}

	for _, step := range []struct {
		do     func() error
		failed string
	}{
		{func() error { _, err := s.client.Copy(set, s.trash).Wait(); return err },
			"Not moved: the server refused to copy it to the trash: "},
		{func() error {
			flags := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}
			return s.client.Store(set, flags, nil).Close()
		}, "Not moved: there is a copy in the trash, but the server refused to remove the original: "},
		{func() error { return s.client.UIDExpunge(set).Close() },
			"Not moved: there is a copy in the trash, but the original is still in its folder, marked as deleted: "},
	} {
		if err := s.do(step.do); refused(err) {
			return Result{NotMoved, step.failed + describe(err)}
		} else if err != nil {
			return Result{Unknown, "Unknown result: the connection failed during the move." + mayRepeat + describe(err)}
		}
	}
	return Result{Moved, "Moved to the trash."}
}

// describe makes an error, which may quote the server, fit on one short line.
func describe(err error) string {
	s := mail.CleanLine(err.Error())
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return s
}
