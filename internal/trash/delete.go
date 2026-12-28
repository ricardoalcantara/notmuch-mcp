package trash

import (
	"context"
	"errors"
	"time"

	"github.com/emersion/go-imap/v2"
)

// The results of Delete, besides Unknown.
const (
	Deleted    Status = "deleted"
	InTrash    Status = "left_in_trash"
	NotDeleted Status = "not_deleted" // it was not taken out of its folder
)

// Delete makes a single attempt to delete each email for good, and returns a
// result for each one, in the same order.
//
// It moves the email to the trash and expunges it there, because providers with
// labels only take an email out of the folder when it is expunged elsewhere. It
// needs UIDPLUS, which tells where the email is in the trash and allows
// expunging nothing else.
func (m *Mover) Delete(ctx context.Context, emails []Email) []Result {
	return m.run(ctx, emails, forGood)
}

// erase deletes for good an email that was just moved to the trash. It never
// searches the trash, which can have an older email that looks the same.
func (s *session) erase(e Email, at place) Result {
	stays := func(why string) Result {
		return Result{InTrash, "Not deleted for good: it is in the trash. " + why}
	}
	unknown := func(why string, err error) Result {
		return Result{Unknown, "Unknown result: " + why + " The email may be in the trash or deleted for good. Look there. Cause: " + describe(err)}
	}
	if at.uid == 0 {
		return stays("The server did not say clearly which email of the trash it is.")
	}
	numbering, err := s.open(s.trash)
	if err != nil {
		return stays("Cause: " + describe(err))
	}
	if numbering != at.numbering {
		return stays("The server renumbered the trash meanwhile.")
	}
	set := imap.UIDSetNum(at.uid)
	headers, err := s.headers(set)
	if err != nil {
		return stays("Cause: " + describe(err))
	}
	if h, ok := headers[at.uid]; !ok || !e.is(h) {
		return stays("The place that the server gave for it in the trash does not have the approved email.")
	}

	if err := s.do(func() error { return s.markDeleted(set) }); refused(err) {
		return stays("The server refused to delete it: " + describe(err))
	} else if err != nil {
		// Some servers delete an email as soon as it is marked.
		return unknown("the connection failed while it was being deleted.", err)
	}
	if err := s.do(func() error { return s.client.UIDExpunge(set).Close() }); refused(err) {
		return stays("It is marked as deleted, but the server refused to delete it: " + describe(err))
	} else if err != nil {
		return unknown("the connection failed while it was being deleted.", err)
	}
	// The answer to an expunge is the same if nothing was expunged.
	if headers, err = s.headers(set); err != nil {
		return unknown("the server accepted the deletion, but it could not be confirmed.", err)
	} else if _, ok := headers[at.uid]; ok {
		return stays("The server accepted the deletion, but the email is still there.")
	}
	return Result{Deleted, "Deleted from the trash."} // confirm says how much was checked
}

// inAll tells which emails the folder that has everything shows before they are
// deleted. For the others, not finding them there later proves nothing: that
// server may not find them by their Message-ID.
func (s *session) inAll(emails []Email) []bool {
	known := make([]bool, len(emails))
	if s.all == "" || s.openAll() != nil {
		return known
	}
	for i, e := range emails {
		got, err := s.search(e)
		if s.lost {
			break
		}
		known[i] = err == nil && len(got.found) > 0
	}
	return known
}

// openAll opens the folder that has everything, only to look.
func (s *session) openAll() error {
	return s.do(func() error {
		_, err := s.client.Select(s.all, &imap.SelectOptions{ReadOnly: true}).Wait()
		return err
	})
}

// confirm looks for the deleted emails in the folder that has everything, if
// the server marks one. A provider with labels can take an email out of the
// trash, answer that all went well, and still keep it there. Such a folder can
// also take a while to be updated, so it is looked at until it settles.
//
// Without such a folder nothing more can be known, and the answer says so. It
// may not exist, or be hidden, which is a setting of Proton Mail Bridge. The
// same goes for an email that the folder did not show before, as told by known.
func (s *session) confirm(ctx context.Context, emails []Email, results []Result, known []bool, settle, every time.Duration) {
	var pending []int
	for i, r := range results {
		if r.Status == Deleted {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return
	}
	if s.all == "" {
		for _, i := range pending {
			results[i].Detail = "Deleted: the server confirmed that it is no longer in the trash. Only the trash was checked, because the server does not show a folder marked as having all the email. A provider with labels may still keep it there."
		}
		return
	}
	where := "the folder " + describe(errors.New(s.all))
	for _, i := range pending {
		if known[i] {
			results[i].Detail = "Deleted for good: it is no longer in the trash, nor in " + where + "."
		} else {
			results[i].Detail = "Deleted: the server confirmed that it is no longer in the trash. Only the trash was checked, because a search in " + where + " did not find it there before the deletion either. A provider with labels may still keep it there."
		}
	}
	give := func(why string) {
		for _, i := range pending {
			results[i] = Result{Unknown, "Unknown result: it is no longer in the trash, but " + why}
		}
	}
	for deadline := time.Now().Add(settle); ; {
		err := s.openAll()
		var left []int
		for _, i := range pending {
			if err != nil {
				break
			}
			var got matches
			if got, err = s.search(emails[i]); len(got.found)+got.unread > 0 {
				left = append(left, i)
			}
		}
		if err != nil {
			give("it could not be looked for in " + where + ". Look there. Cause: " + describe(err))
			return
		}
		if pending = left; len(pending) == 0 {
			return
		}
		if time.Now().Add(every).After(deadline) {
			give(where + " still has an email like this one. The provider may keep it there, for example because of a label, or be slow to update that folder. Look there later.")
			return
		}
		select {
		case <-ctx.Done():
			give("there was no time to wait for " + where + ". Look there.")
			return
		case <-time.After(every):
		}
	}
}
