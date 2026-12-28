// Package trash moves emails to the trash of their IMAP account, and can also
// delete them for good from there. An email that cannot be moved safely stays
// where it is, and one that cannot be deleted safely stays in the trash. It
// never tries twice, and reports honestly what is known about each email.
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
	// How long to wait for a deleted email to leave the folder that has
	// everything, and how often to look.
	settle, every time.Duration
}

// New returns a Mover. The timeout is for each network operation.
func New(a Account, timeout time.Duration) *Mover {
	return &Mover{account: a, timeout: timeout, turn: make(chan struct{}, 1), settle: 60 * time.Second, every: 5 * time.Second}
}

// purpose is what a session does with the emails.
type purpose struct {
	forGood bool
	failed  Status // of an email that stays where it is
	prefix  string // of the reason
}

var (
	toTrash = purpose{false, NotMoved, "Not moved: "}
	forGood = purpose{true, NotDeleted, "Not deleted: "}
)

func (p purpose) no(why string) Result { return Result{p.failed, p.prefix + why} }

// Move makes a single attempt to move each email to the trash, and returns a
// result for each one, in the same order.
func (m *Mover) Move(ctx context.Context, emails []Email) []Result {
	return m.run(ctx, emails, toTrash)
}

func (m *Mover) run(ctx context.Context, emails []Email, p purpose) []Result {
	results := make([]Result, len(emails))
	set := func(which []int, r Result) {
		for _, i := range which {
			if results[i].Status == "" {
				results[i] = r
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
		set(all, p.no("another request is using this account, and it took too long."))
		return results
	}
	s, err := m.connect(ctx, p)
	if err != nil {
		set(all, p.no(describe(err)))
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
	var known []bool
	if p.forGood {
		if known = s.inAll(emails); s.lost {
			set(all, p.no("the connection failed before this email was tried."))
			return results
		}
	}
	for _, folder := range order {
		if s.moveFolder(folder, emails, byFolder[folder], set); s.lost {
			set(all, p.no("the connection failed before this email was tried."))
			break
		}
	}
	if p.forGood {
		s.confirm(ctx, emails, results, known, m.settle, m.every)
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
	all     string // the folder that has every email, if the server marks one
	purpose purpose
	lost    bool // the connection failed
}

func (m *Mover) connect(ctx context.Context, p purpose) (*session, error) {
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
	s := &session{conn: conn, timeout: m.timeout, purpose: p, unwatch: context.AfterFunc(ctx, func() { conn.Close() })}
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
	if s.purpose.forGood && !s.client.Caps().Has(imap.CapUIDPlus) {
		return errors.New("the IMAP server does not support UIDPLUS, and without it other emails of the trash could be deleted")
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
				if strings.EqualFold(string(attr), string(imap.MailboxAttrAll)) {
					s.all = l.Mailbox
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
func (s *session) moveFolder(local string, emails []Email, which []int, set func([]int, Result)) {
	name, err := s.find(local)
	if err != nil {
		set(which, s.purpose.no("could not tell which folder it is in: "+describe(err)))
		return
	}
	if name == s.trash {
		set(which, s.purpose.no("it is already in the trash."))
		return
	}
	numbering, err := s.open(name)
	if err != nil {
		set(which, s.purpose.no(describe(err)))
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
			set(same[e], s.purpose.no(describe(err)))
		}
		for n, uid := range uids {
			r, at := s.move(uid)
			if s.purpose.forGood && r.Status == Moved {
				r = s.erase(e, at)
			}
			set(same[e][n:n+1], r)
			if s.lost {
				return
			}
			if !s.purpose.forGood {
				continue
			}
			// The trash may be open now. The UIDs that are left are only good
			// if the folder is still numbered the same way.
			if again, err := s.open(name); err != nil {
				set(which, s.purpose.no(describe(err)))
				return
			} else if again != numbering {
				set(which, s.purpose.no("the server renumbered the folder meanwhile."))
				return
			}
		}
		if s.lost {
			return
		}
	}
}

// open opens a folder to change it, and returns its UIDVALIDITY.
func (s *session) open(name string) (uint32, error) {
	var selected *imap.SelectData
	if err := s.do(func() (err error) { selected, err = s.client.Select(name, nil).Wait(); return err }); err != nil {
		return 0, fmt.Errorf("could not open the folder: %w", err)
	}
	if selected.ReadOnly {
		return 0, errors.New("the server says that the folder is read-only")
	}
	return selected.UIDValidity, nil
}

// locate finds the want emails of the open folder that are e, or fails.
func (s *session) locate(e Email, want int) ([]imap.UID, error) {
	got, err := s.search(e)
	switch {
	case err != nil:
		return nil, err
	case got.unread > 0:
		return nil, errors.New("the server did not show the header of an email with this Message-ID")
	case len(got.found) == want:
		return got.found, nil
	case len(got.found) > 0:
		return nil, fmt.Errorf("the folder has %d emails that look the same, and %d approved", len(got.found), want)
	case got.sameID > 0:
		return nil, errors.New("the email with this Message-ID on the server has a different header than the approved one")
	}
	return nil, errors.New("it is not in the folder, or the server does not find it by its Message-ID; it may have been moved already")
}

// matches is what a search for an email gives.
type matches struct {
	found  []imap.UID // the ones that are the email
	sameID int        // how many have its Message-ID, including those
	unread int        // how many the server found without showing their header
}

// search looks for e in the open folder. The Message-ID goes with its < and >,
// because some providers only find the whole value.
func (s *session) search(e Email) (matches, error) {
	var got matches
	var candidates imap.UIDSet
	err := s.do(func() error {
		data, err := s.client.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: "<" + e.ID + ">"}}}, nil).Wait()
		if err == nil {
			candidates, _ = data.All.(imap.UIDSet)
		}
		return err
	})
	if err != nil {
		return got, fmt.Errorf("could not search the folder: %w", err)
	}
	uids, ok := candidates.Nums()
	if !ok || len(uids) > maxCandidates {
		return got, errors.New("too many emails of the folder have this Message-ID")
	}
	if len(uids) == 0 {
		return got, nil
	}
	headers, err := s.headers(candidates)
	if err != nil {
		return got, err
	}
	for _, uid := range uids {
		h := headers[uid]
		if h == (Header{}) {
			got.unread++
			continue
		}
		if strings.Contains(h.MessageID, "<"+e.ID+">") {
			got.sameID++
		}
		if e.is(h) {
			got.found = append(got.found, uid)
		}
	}
	return got, nil
}

// is reports whether h is the header of the email that the user approved.
func (e *Email) is(h Header) bool { return h == e.Header && h.HasID(e.ID) }

// headers reads the header of emails of the open folder. The ones that do not
// exist are left out, and one that the server does not show is empty.
//
// It asks for the whole header, because some providers rewrite the fields when
// they are asked for one by one, and then they differ from the approved ones.
func (s *session) headers(uids imap.UIDSet) (map[imap.UID]Header, error) {
	// Peek: looking at an email must not mark it as read.
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	out := map[imap.UID]Header{}
	err := s.do(func() error {
		messages, err := s.client.Fetch(uids, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
		for _, m := range messages {
			if m.UID == 0 {
				continue
			}
			if len(m.BodySection) == 1 {
				out[m.UID] = ParseHeader(m.BodySection[0].Bytes)
			} else if _, ok := out[m.UID]; !ok {
				out[m.UID] = Header{}
			}
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("could not check the email on the server: %w", err)
	}
	return out, nil
}

const mayRepeat = " The email may be in its folder, in the trash or in both. Look there before trying again. Cause: "

// place is where an email is in the trash. The zero value is unknown.
type place struct {
	numbering uint32 // UIDVALIDITY
	uid       imap.UID
}

// destination reads a COPYUID, which must be about uid and nothing else.
func destination(uid imap.UID, numbering uint32, from, to imap.NumSet) place {
	single := func(set imap.NumSet) imap.UID {
		if set, ok := set.(imap.UIDSet); ok && len(set) == 1 && set[0].Start == set[0].Stop {
			return set[0].Start
		}
		return 0
	}
	if at := single(to); at != 0 && numbering != 0 && single(from) == uid {
		return place{numbering, at}
	}
	return place{}
}

// move moves a single email of the open folder.
func (s *session) move(uid imap.UID) (Result, place) {
	set := imap.UIDSetNum(uid)
	var at place
	// Without MOVE, the library's Move copies, marks and expunges without
	// waiting to know if the copy worked, so that case is handled below.
	if s.client.Caps().Has(imap.CapMove) {
		err := s.do(func() error {
			data, err := s.client.Move(set, s.trash).Wait()
			if err == nil {
				at = destination(uid, data.UIDValidity, data.SourceUIDs, data.DestUIDs)
			}
			return err
		})
		switch {
		case err == nil:
			return Result{Moved, "Moved to the trash."}, at
		case refused(err):
			return s.purpose.no("the server refused: " + describe(err)), at
		}
		return Result{Unknown, "Unknown result: the connection failed during the move." + mayRepeat + describe(err)}, at
	}
	if !s.client.Caps().Has(imap.CapUIDPlus) {
		return s.purpose.no("the server cannot move emails safely."), at
	}

	for _, step := range []struct {
		do     func() error
		failed string
	}{
		{func() error {
			data, err := s.client.Copy(set, s.trash).Wait()
			if err == nil {
				at = destination(uid, data.UIDValidity, data.SourceUIDs, data.DestUIDs)
			}
			return err
		}, "the server refused to copy it to the trash: "},
		{func() error { return s.markDeleted(set) },
			"there is a copy in the trash, but the server refused to remove the original: "},
		{func() error { return s.client.UIDExpunge(set).Close() },
			"there is a copy in the trash, but the original is still in its folder, marked as deleted: "},
	} {
		if err := s.do(step.do); refused(err) {
			return s.purpose.no(step.failed + describe(err)), at
		} else if err != nil {
			return Result{Unknown, "Unknown result: the connection failed during the move." + mayRepeat + describe(err)}, at
		}
	}
	return Result{Moved, "Moved to the trash."}, at
}

func (s *session) markDeleted(set imap.UIDSet) error {
	flags := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}
	return s.client.Store(set, flags, nil).Close()
}

// describe makes an error, which may quote the server, fit on one short line.
func describe(err error) string {
	s := mail.CleanLine(err.Error())
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return s
}
