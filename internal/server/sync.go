package server

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ricardoalcantara/notmuch-mcp/internal/mailsync"
)

const syncDescription = "Ask the user's machine to synchronize the email now, and wait until it ends, for up to 2 minutes. " +
	"It only downloads new email: it does not send, move or delete anything, so it needs no confirmation. " +
	"Use it when the user expects a recent email that search_email did not find, and then search again. " +
	"Do not use it before every search: the email is already synchronized regularly. " +
	"Results: synced (a synchronization that started after this call ended well); " +
	"already_synced (the last one started less than a minute ago and ended well, so no other was requested); " +
	"failed; still_running (it did not end in time); no_answer (nothing on the user's machine took the request yet); " +
	"unknown_result (the request was taken, but there is no news of how it ended). " +
	"Only synced and already_synced mean that the email is up to date. With any other result, tell the user instead of calling it again and again."

type syncInput struct{}

type syncOutput struct {
	Status     string `json:"status" jsonschema:"synced, already_synced, failed, still_running, no_answer or unknown_result"`
	StartedAt  string `json:"started_at,omitempty" jsonschema:"When the synchronization started, in UTC."`
	FinishedAt string `json:"finished_at,omitempty" jsonschema:"When it ended, in UTC."`
	Detail     string `json:"detail"`
}

func (s *Server) addSyncTool(ms *mcp.Server) {
	yes, no := true, false
	mcp.AddTool(ms, &mcp.Tool{
		Name:        "sync_mail",
		Title:       "Synchronize the email now",
		Description: syncDescription,
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &no, IdempotentHint: true, OpenWorldHint: &yes},
	}, s.sync)
}

// StopWaiting ends the calls that wait for a sync, so that they do not delay
// the end of the server.
func (s *Server) StopWaiting() {
	if s.syncer != nil {
		s.syncer.Stop()
	}
}

func (s *Server) sync(ctx context.Context, _ *mcp.CallToolRequest, _ syncInput) (*mcp.CallToolResult, syncOutput, error) {
	ctx, cancel := whileConnected(ctx)
	defer cancel()
	start := time.Now()
	r, err := s.syncer.Sync(ctx)
	ms := time.Since(start).Milliseconds()
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		s.log.Info("sync wait cancelled", "ms", ms)
		return nil, syncOutput{}, errors.New("cancelled; the request stays")
	case errors.Is(err, mailsync.ErrStopping):
		s.log.Info("sync wait cancelled", "ms", ms)
		return nil, syncOutput{}, errors.New("the server is stopping, so it is not known how the synchronization went; the request stays")
	case err != nil:
		reason := "cannot write the request"
		if errors.Is(err, os.ErrPermission) {
			reason = "no permission to write the request"
		}
		s.log.Warn("sync failed", "reason", reason)
		return nil, syncOutput{}, errors.New("no synchronization was requested: the server cannot write in the folder that it shares with the host. The user has to fix that")
	}
	out := syncOutput{Status: string(r.Outcome), StartedAt: when(r.Started), FinishedAt: when(r.Finished), Detail: describeSync(r)}
	if r.Outcome == mailsync.Synced && r.Recent {
		out.Status = "already_synced"
	}
	s.log.Info("sync finished", "status", out.Status, "ms", ms)
	if r.Outcome == mailsync.Synced {
		return nil, out, nil
	}
	return notAccepted(out)
}

func describeSync(r mailsync.Result) string {
	const recent = " It is the last one, which started less than a minute ago, so no other was requested. Another one can be requested a minute after it started."
	var text string
	switch r.Outcome {
	case mailsync.Synced:
		text = "The email was synchronized. Search again to find what is new."
	case mailsync.Failed:
		text = "The synchronization ended without success, so new email may be missing. The host says: " + r.Word + "."
	case mailsync.Unknown:
		text = "The host took the request, but did not say how the synchronization went. New email may be missing."
	case mailsync.Running:
		text = "The synchronization has not ended yet. It goes on by itself; search again later."
		if r.Queued {
			text = "A synchronization that started before this request is still running. The one that was requested starts when it ends, without another call."
		}
	case mailsync.NoAnswer:
		text = "Nothing on the host has taken the request, so the email was not synchronized. " +
			"The service that waits for requests may be stopped. The request stays, and calling again does not make a new one."
	}
	if r.Recent {
		text += recent
	}
	return text
}

func when(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
