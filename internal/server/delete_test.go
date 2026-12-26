package server

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/imaptest"
	"github.com/ricardoalcantara/notmuch-mcp/internal/nmtest"
)

func TestDeleteEveryCopyOfTheAccount(t *testing.T) {
	t.Parallel()
	a := startTrash(t, nmtest.New(t), nil, nil)
	for _, where := range [][2]string{{"one", "INBOX"}, {"one", "Sent"}, {"two", "INBOX"}} {
		a.put(where[0], where[1], letter("a@example.com", "ana@example.com", "a"))
	}
	a.put("one", "INBOX", letter("keep@example.com", "ana@example.com", "keep"))
	a.store.Index()
	before := files(t, a.store.Dir)
	cs := a.connect(t)
	p := get[prepareDeleteOutput](t, cs, "prepare_delete", map[string]any{"message_ids": []string{"a@example.com"}, "account": "one"})
	if p.ToDelete != 2 || len(p.Emails) != 2 || p.Emails[0].Folder != "INBOX" || p.Emails[1].Folder != "Sent" || p.ID == "" || !strings.Contains(p.Warning, "cannot be undone") {
		t.Fatalf("%+v", p)
	}
	if len(a.imap["one"].Commands()) != 0 {
		t.Error("prepare_delete used the server")
	}
	// The user cannot leave out a folder, because it could be the same email.
	if text, isErr := call(t, cs, "prepare_delete", map[string]any{"message_ids": []string{"a@example.com"}, "folder": "INBOX"}); !isErr {
		t.Errorf("with a folder: %s", text)
	}
	r := get[deleteOutput](t, cs, "delete_email", map[string]any{"id": p.ID})
	if r.Deleted != 2 || r.LeftInTrash+r.NotDeleted+r.Unknown != 0 || r.Results[1].Status != "deleted" || !strings.Contains(r.Note, "synchronization") {
		t.Errorf("%+v", r)
	}
	subjects(t, a, "one", "INBOX", "keep")
	subjects(t, a, "one", "Sent", "")
	subjects(t, a, "one", "Trash", "")
	subjects(t, a, "two", "INBOX", "a")
	if files(t, a.store.Dir) != before {
		t.Error("the local mail changed")
	}
	if text, isErr := call(t, cs, "delete_email", map[string]any{"id": p.ID}); !isErr || !strings.Contains(text, "already used") || !strings.Contains(text, "2 deleted") {
		t.Errorf("second use: %s", text)
	}
}

// What was approved for the trash must never delete for good.
func TestDeleteAndTrashIDsAreNotInterchangeable(t *testing.T) {
	t.Parallel()
	a := startTrash(t, nmtest.New(t), nil, nil)
	a.put("one", "INBOX", letter("a@example.com", "ana@example.com", "a"))
	a.store.Index()
	cs := a.connect(t)
	forTrash := get[prepareTrashOutput](t, cs, "prepare_trash", ids("a@example.com")).ID
	forGood := get[prepareDeleteOutput](t, cs, "prepare_delete", ids("a@example.com")).ID
	if text, isErr := call(t, cs, "delete_email", map[string]any{"id": forTrash}); !isErr || !strings.Contains(text, "prepare_delete") {
		t.Errorf("trash id: %s", text)
	}
	if text, isErr := call(t, cs, "trash_email", map[string]any{"id": forGood}); !isErr || !strings.Contains(text, "prepare_trash") {
		t.Errorf("delete id: %s", text)
	}
	subjects(t, a, "one", "INBOX", "a")
	if len(a.imap["one"].Commands()) != 0 {
		t.Error("the server was used")
	}
}

// With labels, two copies can be one email. If one of them cannot be shown or
// deleted, the others of the account must stay too.
func TestDeleteWithAProblemInOneCopy(t *testing.T) {
	t.Parallel()
	a := startTrash(t, nmtest.New(t), nil, nil)
	a.put("one", "INBOX", letter("a@example.com", "ana@example.com", "a"))
	gone := a.put("one", "Sent", letter("a@example.com", "ana@example.com", "a"))
	a.put("two", "INBOX", letter("a@example.com", "ana@example.com", "a"))
	a.store.Index()
	os.Remove(gone)
	cs := a.connect(t)
	p := get[prepareDeleteOutput](t, cs, "prepare_delete", ids("a@example.com"))
	if p.ToDelete != 1 || len(p.Emails) != 3 || !strings.Contains(p.Emails[0].Problem, "Another copy") || !strings.Contains(p.Emails[1].Problem, "could not be read") || p.Emails[2].Problem != "" {
		t.Fatalf("%+v", p)
	}
	get[deleteOutput](t, cs, "delete_email", map[string]any{"id": p.ID})
	subjects(t, a, "one", "INBOX", "a")
	subjects(t, a, "two", "INBOX", "")
	if p := get[prepareTrashOutput](t, cs, "prepare_trash", ids("a@example.com")); p.ToMove != 2 {
		t.Errorf("the trash changed: %+v", p)
	}
}

func TestDeleteLimits(t *testing.T) {
	t.Parallel()
	a := startTrash(t, nmtest.New(t), nil, nil)
	var all []string
	for i := range 6 {
		id := fmt.Sprintf("%d@example.com", i)
		a.put("one", "INBOX", letter(id, "ana@example.com", "x"))
		all = append(all, id)
	}
	a.store.Index()
	cs := a.connect(t)
	if text, isErr := call(t, cs, "prepare_delete", ids(all[:4]...)); !isErr || !strings.Contains(text, "at most 3") {
		t.Error(text)
	}
	prepare := func(list []string) map[string]any {
		return map[string]any{"id": get[prepareDeleteOutput](t, cs, "prepare_delete", ids(list...)).ID}
	}
	first, second := prepare(all[:3]), prepare(all[3:5])
	if r := get[deleteOutput](t, cs, "delete_email", first); r.Deleted != 3 {
		t.Errorf("%+v", r)
	}
	if text, isErr := call(t, cs, "delete_email", second); !isErr || !strings.Contains(text, "hourly limit") {
		t.Errorf("5 in an hour: %s", text)
	}
	// The trash has its own limit.
	p := get[prepareTrashOutput](t, cs, "prepare_trash", ids(all[5]))
	if r := get[trashOutput](t, cs, "trash_email", map[string]any{"id": p.ID}); r.Moved != 1 {
		t.Errorf("%+v", r)
	}
	a.advance(31 * time.Minute)
	if text, isErr := call(t, cs, "delete_email", second); !isErr || !strings.Contains(text, "expired") {
		t.Errorf("after 31 minutes: %s", text)
	}
}

func TestDeletePartialResult(t *testing.T) {
	t.Parallel()
	a := startTrash(t, nmtest.New(t), func(c string) imaptest.Action {
		if c == "UID STORE" {
			return imaptest.Refuse
		}
		return imaptest.Obey
	}, nil)
	a.put("two", "INBOX", letter("sentinel-1@example.com", "sentinel@example.com", "sentinel"))
	a.store.AddTo("two/INBOX", letter("sentinel-2@example.com", "sentinel@example.com", "sentinel 2"))
	a.put("one", "INBOX", letter("sentinel-3@example.com", "sentinel@example.com", "sentinel 3"))
	a.store.Index()
	cs := a.connect(t)
	p := get[prepareDeleteOutput](t, cs, "prepare_delete", ids("sentinel-1@example.com", "sentinel-2@example.com", "sentinel-3@example.com"))
	r := get[deleteOutput](t, cs, "delete_email", map[string]any{"id": p.ID})
	if r.LeftInTrash != 1 || r.NotDeleted != 1 || r.Deleted != 1 || r.Results[0].Status != "left_in_trash" || r.Results[1].Status != "not_deleted" || r.Results[2].Status != "deleted" {
		t.Errorf("%+v", r)
	}
	logs := a.logs.String()
	if !strings.Contains(logs, `"delete finished"`) || strings.Contains(strings.ToLower(logs), "sentinel") || strings.Contains(logs, p.ID) {
		t.Errorf("log:\n%s", logs)
	}
}

func TestDeleteSurvivesTheClient(t *testing.T) {
	t.Parallel()
	a := startTrash(t, nmtest.New(t), nil, nil)
	a.put("two", "INBOX", letter("a@example.com", "ana@example.com", "a"))
	a.store.Index()
	p, _, err := a.srv.prepareDelete(context.Background(), prepareDeleteInput{MessageIDs: []string{"a@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, r, err := a.srv.deleteEmail(ctx, nil, deleteInput{ID: p.ID}); err != nil || r.Deleted != 1 {
		t.Errorf("%+v, %v", r, err)
	}
}
