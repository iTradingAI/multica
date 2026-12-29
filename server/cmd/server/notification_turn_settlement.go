package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/dbreader"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Agent comments stay silent while the request they belong to is still being
// worked on, and its last one is delivered once nothing runs or is queued for
// it (MUL-10815). A request is what one person asked of one agent, with every
// handoff, retry and wakeup that follows from it. Requests on the same issue
// are independent: none waits for, replaces or discards another's report
// (MUL-12028).

func hasAllMention(mentions []mention) bool {
	for _, m := range mentions {
		if m.Type == "all" {
			return true
		}
	}
	return false
}

func hasMemberMention(mentions []mention) bool {
	for _, m := range mentions {
		if m.Type == "member" {
			if _, err := util.ParseUUID(m.ID); err == nil {
				return true
			}
		}
	}
	return false
}

func hasHumanMention(mentions []mention) bool {
	return hasAllMention(mentions) || hasMemberMention(mentions)
}

func hasAgentMention(mentions []mention) bool {
	for _, m := range mentions {
		if m.Type == "agent" || m.Type == "squad" {
			return true
		}
	}
	return false
}

func targetedMemberIDs(mentions []mention, excludeActorID string) map[string]bool {
	targets := map[string]bool{}
	for _, m := range mentions {
		if m.Type != "member" || m.ID == excludeActorID {
			continue
		}
		if _, err := util.ParseUUID(m.ID); err != nil {
			continue
		}
		targets[m.ID] = true
	}
	return targets
}

func isAgentQuestionPayload(raw []byte) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func isSquadResult(details []byte) bool {
	if len(details) == 0 {
		return false
	}
	var d map[string]any
	if err := json.Unmarshal(details, &d); err != nil {
		return false
	}
	return d[inbox.SquadResultDetail] == "true"
}

// canBeReport is false for a comment that already reached everyone it is for, or
// that hands the work to another agent: it is never its request's result.
func canBeReport(mentions []mention, isQuestion bool) bool {
	return !isQuestion && !hasAllMention(mentions) && !hasAgentMention(mentions)
}

// commentNotice is a new comment and what notifying people of it takes.
type commentNotice struct {
	event                            events.Event
	issueID, issueTitle, issueStatus string
	commentID, content               string
	mentions                         []mention
	sourceTaskID                     string // The agent run that wrote it, if any.
	isQuestion                       bool
	questionRecipients               []string
	notified                         map[string]bool // Has it as a question.
}

func (n commentNotice) details() []byte {
	if n.commentID == "" {
		return emptyDetails
	}
	details, _ := json.Marshal(map[string]string{"comment_id": n.commentID})
	return details
}

// deliver notifies everyone the comment reaches right away. One comment is one
// notification per member: agent_question, else `mentioned`, else `new_comment`.
// A member who muted mentions still gets the comment.
//
// Quiet delivery (MUL-10815, MUL-11687, MUL-12028):
//   - Agent comments outside any task (source_task_id IS NULL) deliver
//     immediately because no task completion will ever settle them.
//   - A run's comment with @all, or a question nobody in particular is
//     asked, reaches every subscriber at once.
//   - A run's comment with a directed @member or an addressed question
//     reaches only the named recipients at once; quiet-mode subscribers
//     stay silent (squad_handoffs="all" subscribers see it live). An
//     @mentioned member who muted mentions still receives new_comment
//     via bypassHandoff.
//   - Any other comment of a run stays silent and waits as its
//     request's report until that request is finished. An explicit
//     @agent/@squad handoff is never a report.
func (n commentNotice) deliver(ctx context.Context, q *db.Queries, pub inbox.Publisher) {
	details := n.details()
	notified := map[string]bool{}
	maps.Copy(notified, n.notified)
	if len(n.mentions) > 0 {
		skip := maps.Clone(notified)
		skip[n.event.ActorID] = true
		maps.Copy(notified, notifyMentionedMembers(pub, q, n.event, n.mentions, n.issueID, n.issueTitle, n.issueStatus,
			n.issueTitle, n.content, skip, details))
	}

	liveDetails := details
	bypassHandoff := map[string]bool{}
	if n.sourceTaskID != "" && !hasAllMention(n.mentions) {
		targeted := targetedMemberIDs(n.mentions, n.event.ActorID)
		if !n.isQuestion || len(n.questionRecipients) > 0 || len(targeted) > 0 {
			liveDetails = withDetail(details, inbox.SquadHandoffDetail, "true")
			for id := range targeted {
				if !notified[id] {
					bypassHandoff[id] = true
				}
			}
		}
	}
	notifySubscribersWithDetailsOverride(ctx, q, pub, n.issueID, n.issueStatus, n.event.WorkspaceID, n.event,
		notified, "new_comment", "info", n.issueTitle, n.content, liveDetails, bypassHandoff, details)
}

// finalReplyIsResult reports whether a run's final reply is its request's result:
// always, unless an agent it mentions took over. Those were started before.
func finalReplyIsResult(ctx context.Context, q *db.Queries, reply db.Comment) (bool, error) {
	if !hasAgentMention(parseMentions(reply.Content)) {
		return true, nil
	}
	taken, err := q.IsCommentTakenUp(ctx, db.IsCommentTakenUpParams{IssueID: reply.IssueID, CommentID: reply.ID})
	return !taken, err
}

// trackReport records a run's comment as the latest word on its request and
// notifies the people it reaches right away. A comment that is never the
// request's result, such as an explicit @agent handoff or a question, still
// replaces the report that was waiting. One that is gone by now does nothing.
//
// Both happen in one transaction under the lock settlement takes, so a
// settlement running meanwhile sees either none of the comment or all of it, and
// never tells someone a second time.
//
// A run's final reply can be handled twice: by the server that wrote it, and by
// the sweep when that server seems to have stopped. The reservation it clears
// here decides, so the second one tells nobody.
func trackReport(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, bus *events.Bus, n commentNotice) {
	issueUUID, taskUUID, commentUUID := optionalUUID(n.issueID), optionalUUID(n.sourceTaskID), optionalUUID(n.commentID)
	if !issueUUID.Valid || !commentUUID.Valid {
		n.deliver(ctx, queries, bus)
		return
	}
	workspace := optionalUUID(n.event.WorkspaceID)
	isFinalReply := taskUUID.Valid && commentUUID == service.FinalReplyID(taskUUID)
	var announcements inbox.Deferred
	record := func(q *db.Queries, notify bool) error {
		if _, err := q.LockIssueForReports(ctx, issueUUID); err != nil {
			return err
		}
		if isFinalReply {
			owed, err := q.IsReplyOwed(ctx, db.IsReplyOwedParams{IssueID: issueUUID, CommentID: commentUUID})
			if err != nil || !owed {
				return err
			}
		}
		comment, err := q.GetComment(ctx, commentUUID)
		if errors.Is(err, pgx.ErrNoRows) || comment.DeletedAt.Valid {
			return q.DeletePendingReport(ctx, db.DeletePendingReportParams{IssueID: issueUUID, CommentID: commentUUID})
		}
		if err != nil {
			return err
		}
		if comment.IssueID != issueUUID || comment.WorkspaceID != workspace || comment.SourceTaskID != taskUUID {
			return nil
		}
		mayBeReport := canBeReport(n.mentions, n.isQuestion)
		if isFinalReply {
			if mayBeReport, err = finalReplyIsResult(ctx, q, comment); err != nil {
				return err
			}
		}
		if taskUUID.Valid {
			if err := recordReport(ctx, q, comment, mayBeReport); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if notify && !n.event.CommentDeliveryCommitted {
			legacy, err := legacyCommentDelivery(ctx, q, comment)
			if err != nil {
				return err
			}
			if !legacy.known {
				n.deliver(ctx, q, &announcements)
			}
		}
		return nil
	}
	err := withIssueNotifyLock(ctx, pool, queries, workspace, issueUUID, func(q *db.Queries) error { return record(q, true) })
	if err == nil {
		announcements.Flush(bus)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return // The issue is gone.
	}
	if isFinalReply {
		// The sweep still has the reservation. Notifying in steps could leave it
		// half done, to be repeated.
		slog.Warn("request report: track final reply failed; the issue notify sweep tries again",
			"issue_id", n.issueID, "comment_id", n.commentID, "error", err)
		return
	}
	// One failed row undoes everything, so give each member their own try. The
	// report comes last: it is not settled before the live rows it has to see.
	slog.Warn("request report: track comment failed; retrying in steps",
		"issue_id", n.issueID, "comment_id", n.commentID, "error", err)
	if !n.event.CommentDeliveryCommitted {
		var live commentDeliverySavepoints
		err := withIssueNotifyLockTx(ctx, pool, queries, workspace, issueUUID, func(tx pgx.Tx, q *db.Queries) error {
			comment, err := q.LockLiveComment(ctx, db.LockLiveCommentParams{ID: commentUUID, WorkspaceID: workspace})
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && comment.IssueID != issueUUID) {
				return nil
			}
			if err != nil {
				return err
			}
			legacy, err := legacyCommentDelivery(ctx, q, comment)
			if err == nil && !legacy.known {
				live.tx = tx
				n.deliver(ctx, q, &live)
			}
			return err
		})
		if err != nil {
			slog.Warn("request report: check comment delivery fence failed", "comment_id", n.commentID, "error", err)
			return
		}
		live.Flush(bus)
	}
	if err := withIssueNotifyLock(ctx, pool, queries, workspace, issueUUID, func(q *db.Queries) error { return record(q, false) }); err != nil {
		slog.Warn("request report: record comment failed",
			"issue_id", n.issueID, "comment_id", n.commentID, "error", err)
	}
}

func recordReport(ctx context.Context, q *db.Queries, comment db.Comment, mayBeReport bool) error {
	task, err := q.GetAgentTaskInWorkspace(ctx, db.GetAgentTaskInWorkspaceParams{
		ID: comment.SourceTaskID, WorkspaceID: comment.WorkspaceID,
	})
	if err != nil || task.IssueID != comment.IssueID {
		return err
	}
	request, err := q.GetTaskRequest(ctx, comment.SourceTaskID)
	if err != nil {
		return err
	}
	if _, err := q.SupersedePendingReports(ctx, db.SupersedePendingReportsParams{
		IssueID: comment.IssueID, RequestTaskID: request, RunIds: []pgtype.UUID{comment.SourceTaskID},
	}); err != nil {
		return err
	}
	if !mayBeReport {
		// It may have been reserved as a run's final reply.
		return q.DeletePendingReport(ctx, db.DeletePendingReportParams{IssueID: comment.IssueID, CommentID: comment.ID})
	}
	return q.InsertPendingReport(ctx, db.InsertPendingReportParams{
		IssueID: comment.IssueID, CommentID: comment.ID, WorkspaceID: comment.WorkspaceID,
		RequestTaskID: request, ReportedAt: comment.CreatedAt,
	})
}

// adoptPendingCursor moves the pending comment a server from before
// issue_pending_report left on issue_notify_cursor, and returns the cursor. Such
// a server can still run next to this one during a deploy.
func adoptPendingCursor(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (db.IssueNotifyCursor, error) {
	cursor, err := q.GetIssueNotifyCursor(ctx, issueID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !cursor.PendingSince.Valid) {
		return cursor, nil
	}
	if err != nil {
		return cursor, err
	}
	if !cursor.PendingCommentID.Valid || cursor.PendingCommentID == cursor.LastSettledCommentID {
		return cursor, q.ClearPendingIssueNotify(ctx, issueID)
	}
	comment, err := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{
		ID: cursor.PendingCommentID, WorkspaceID: cursor.WorkspaceID,
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (comment.DeletedAt.Valid || comment.IssueID != issueID ||
		comment.AuthorType != "agent" || comment.Type == "system") {
		return cursor, q.ClearPendingIssueNotify(ctx, issueID)
	}
	if err != nil {
		return cursor, err
	}
	if !comment.SourceTaskID.Valid || !canBeReport(parseMentions(comment.Content), isAgentQuestionPayload(comment.Question)) {
		return cursor, q.ClearPendingIssueNotify(ctx, issueID)
	}
	task, err := q.GetAgentTaskInWorkspace(ctx, db.GetAgentTaskInWorkspaceParams{
		ID: comment.SourceTaskID, WorkspaceID: comment.WorkspaceID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return cursor, err
	}
	if err == nil && task.IssueID == comment.IssueID {
		if err := recordReport(ctx, q, comment, true); err != nil {
			return cursor, err
		}
		return cursor, q.ClearPendingIssueNotify(ctx, issueID)
	}
	legacy, err := legacyCommentDelivery(ctx, q, comment)
	if err != nil {
		return cursor, err
	}
	if legacy.known {
		// A scoped legacy outbox already owns delivery for this comment.
		return cursor, q.ClearPendingIssueNotify(ctx, issueID)
	}
	slog.Warn("request report: legacy cursor has no verifiable source", "issue_id", issueID, "comment_id", comment.ID)
	return cursor, nil
}

// oldServerDelivery is how long a server from before issue_pending_report may
// take to write the notifications of a report it has marked settled.
const oldServerDelivery = time.Minute

// settlement is what settleReports did.
type settlement struct {
	delivered int
	// For the request of the run whose end was handled: whether it is
	// still being worked on, and whether it has a report, which marks the issue
	// unread: delivered now or before, or kept for the sweeper. Known on failure
	// too, unless the pending reports could not be read.
	running, reported bool
}

// settleReports delivers the report of every request on the issue that has
// finished and drops the reports of aborted ones, or all of them when the issue
// is gone. handled is the run whose end is being handled, or invalid.
//
// A report leaves the pending list in the transaction that stores its
// notifications. If any of that fails, nothing is stored, nobody is told, and
// the sweeper tries again.
func settleReports(
	ctx context.Context,
	pool *pgxpool.Pool,
	queries *db.Queries,
	bus *events.Bus,
	workspaceID string,
	issueID, handled pgtype.UUID,
) (settlement, error) {
	return settleScannedReports(ctx, pool, queries, bus, workspaceID, issueID, handled, nil)
}

func settleScannedReports(
	ctx context.Context,
	pool *pgxpool.Pool,
	queries *db.Queries,
	bus *events.Bus,
	workspaceID string,
	issueID, handled pgtype.UUID,
	legacyScan *db.IssueNotifyCursor,
) (settlement, error) {
	var result settlement
	var waiting bool // The handled run's request has a pending report.
	var announcements inbox.Deferred
	var entered bool
	if err := withIssueNotifyLock(ctx, pool, queries, optionalUUID(workspaceID), issueID, func(q *db.Queries) error {
		entered = true
		issue, err := q.LockIssueForReports(ctx, issueID)
		if errors.Is(err, pgx.ErrNoRows) {
			return q.DeletePendingReportsOfIssue(ctx, issueID)
		}
		if err != nil {
			return err
		}
		if legacyScan != nil {
			current, err := q.GetIssueNotifyCursor(ctx, issueID)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil &&
				(current.PendingCommentID != legacyScan.PendingCommentID ||
					!current.PendingSince.Valid || !current.PendingSince.Time.Equal(legacyScan.PendingSince.Time))) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		cursor, err := adoptPendingCursor(ctx, q, issueID)
		if err != nil {
			return err
		}
		pending, err := q.ListPendingReports(ctx, issueID)
		if err != nil || (len(pending) == 0 && !handled.Valid) {
			return err
		}
		waiting = slices.ContainsFunc(pending, func(report db.IssuePendingReport) bool {
			return report.RequestTaskID == handled
		})
		if handled.Valid && !waiting {
			request, err := q.GetTaskRequest(ctx, handled)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil {
				waiting = slices.ContainsFunc(pending, func(report db.IssuePendingReport) bool {
					return report.RequestTaskID == request
				})
			}
		}
		runs, err := service.LoadRequestRuns(ctx, q, issueID, handled, pending)
		if err != nil {
			return err
		}
		if err := runs.ReserveMissingReplies(ctx); err != nil {
			return err
		}
		request := runs.Request(handled)
		result.running = request.Valid && runs.Running(request)
		if result.reported, err = reportedBefore(ctx, q, optionalUUID(workspaceID), issueID, handled, pending); err != nil {
			return err
		}
		for _, report := range pending {
			waiting = waiting || (request.Valid && report.RequestTaskID == request)
		}
		superseded := map[pgtype.UUID]bool{}
		for _, report := range pending {
			if superseded[report.CommentID] {
				continue
			}
			progress, err := runs.Progress(ctx, report)
			if err != nil {
				return err
			}
			if progress == service.RequestRunning {
				continue
			}
			// Normally the later comment did this when it was posted, but a server
			// from before issue_pending_report may have handled that one.
			replaced, err := q.SupersedePendingReports(ctx, db.SupersedePendingReportsParams{
				IssueID: issueID, RequestTaskID: report.RequestTaskID, RunIds: runs.RunIDs(report.RequestTaskID),
			})
			if err != nil {
				return err
			}
			for _, id := range replaced {
				superseded[id] = true
			}
			if superseded[report.CommentID] {
				continue
			}
			// Such a server settles on the cursor, leaves the report's row here,
			// and writes the notifications afterwards. deliverReport has to see
			// them.
			settledElsewhere := cursor.LastSettledCommentID == report.CommentID
			comment, err := q.GetComment(ctx, report.CommentID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			drop := err != nil || comment.DeletedAt.Valid || comment.IssueID != issueID || comment.WorkspaceID != report.WorkspaceID || progress == service.RequestAborted
			if !drop && settledElsewhere && time.Since(cursor.SettledAt.Time) < oldServerDelivery {
				legacy, err := legacyCommentDelivery(ctx, q, comment)
				if err != nil {
					return err
				}
				if !legacy.known {
					result.reported = result.reported || report.RequestTaskID == request
					continue
				}
			}
			if err := q.DeletePendingReport(ctx, db.DeletePendingReportParams{IssueID: issueID, CommentID: report.CommentID}); err != nil {
				return err
			}
			if drop {
				continue
			}
			if !settledElsewhere {
				if err := q.MarkIssueCommentSettled(ctx, db.MarkIssueCommentSettledParams{
					IssueID: issueID, WorkspaceID: report.WorkspaceID, CommentID: comment.ID,
				}); err != nil {
					return err
				}
			}
			if err := deliverReport(ctx, q, &announcements, workspaceID, issue, report.RequestTaskID, comment, settledElsewhere); err != nil {
				return err
			}
			result.delivered++
			result.reported = result.reported || report.RequestTaskID == request
		}
		return nil
	}); err != nil {
		return settlement{running: result.running, reported: waiting}, err
	}
	if !entered {
		if _, err := queries.GetIssue(ctx, issueID); errors.Is(err, pgx.ErrNoRows) {
			return result, queries.DeletePendingReportsOfIssue(ctx, issueID)
		} else if err != nil {
			return result, err
		}
	}
	announcements.Flush(bus)
	return result, nil
}

// reportedBefore reports whether the run's own report is already out, delivered
// or replaced by a later one: it left one, and it is not pending. People may have
// read it since.
func reportedBefore(ctx context.Context, q *db.Queries, workspaceID, issueID, run pgtype.UUID, pending []db.IssuePendingReport) (bool, error) {
	if !run.Valid {
		return false, nil
	}
	comment, err := q.LatestLiveAgentCommentForTask(ctx, db.LatestLiveAgentCommentForTaskParams{IssueID: issueID, WorkspaceID: workspaceID, TaskID: run})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || slices.ContainsFunc(pending, func(r db.IssuePendingReport) bool { return r.CommentID == comment.ID }) {
		return false, err
	}
	if comment.ID == service.FinalReplyID(run) {
		return finalReplyIsResult(ctx, q, comment)
	}
	return canBeReport(parseMentions(comment.Content), isAgentQuestionPayload(comment.Question)), nil
}

// isRequestWaiting reports whether an agent of the request stopped to wait for
// something that will start the work again. Any of its agents may have set the
// wait, not only the one that wrote the report: a reviewer approves, and the
// leader it hands back to waits for CI.
func isRequestWaiting(ctx context.Context, q *db.Queries, report db.Comment, request pgtype.UUID) (bool, error) {
	runs, err := q.ListWaitingRuns(ctx, db.ListWaitingRunsParams{WorkspaceID: report.WorkspaceID, IssueID: report.IssueID})
	if err != nil {
		return false, err
	}
	for _, run := range runs {
		of, err := q.GetTaskRequest(ctx, run)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if err == nil && of == request {
			return true, nil
		}
	}
	return false, nil
}

// deliverReport notifies the issue's subscribers of a request's result and marks
// the issue unread. Whoever asked gets it wherever the agent wrote it, even on
// someone else's issue. A report that already @mentions specific people reached
// them when it was posted; the only other person it goes to is the one who
// asked, who also gets it if their own mention never arrived.
//
// Nobody is notified of one comment twice: a member who followed the request
// live has it as a handoff row, which becomes the result, and an older server
// may have told some of them already. That server marked the issue unread as
// well, and people may have read it since, so then only the ones told now are
// marked. settledElsewhere is true when it is known to have settled the comment.
//
// It runs inside the settlement's transaction. The fan-out helpers log a failed
// statement and go on, but that statement also fails the commit.
func deliverReport(ctx context.Context, q *db.Queries, pub inbox.Publisher, workspaceID string, issue db.LockIssueForReportsRow, request pgtype.UUID, comment db.Comment, settledElsewhere bool) error {
	issueID, authorID := util.UUIDToString(comment.IssueID), util.UUIDToString(comment.AuthorID)
	waiting, err := isRequestWaiting(ctx, q, comment, request)
	if err != nil {
		return err
	}
	fields := map[string]string{"comment_id": util.UUIDToString(comment.ID), inbox.SquadResultDetail: "true"}
	if waiting {
		fields[inbox.RequestWaitingDetail] = "true"
	}
	details, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	legacy, err := legacyCommentDelivery(ctx, q, comment)
	if err != nil {
		return err
	}
	// R12 used a separately generated comment ID. A reserved final reply
	// from this server already stored its immediate fan-out. Its request may
	// still tell the requester, while the receipt owns completion unread.
	reservedReply := legacy.activeReceipt && comment.SourceTaskID.Valid && comment.ID == service.FinalReplyID(comment.SourceTaskID)
	if legacy.known && !reservedReply {
		mentions := parseMentions(comment.Content)
		var requester string
		if legacy.pending && len(legacy.eligible) != 0 {
			requester, _, err = service.ResolveIssueRunRequester(ctx, q, comment.WorkspaceID, request)
			if err != nil {
				return err
			}
		}
		return deliverLegacyReport(ctx, q, pub, legacy, issue, comment, mentions, requester, details)
	}
	recipients, err := q.ListCommentRecipients(ctx, db.ListCommentRecipientsParams{WorkspaceID: comment.WorkspaceID, IssueID: comment.IssueID, CommentID: comment.ID})
	if err != nil {
		return err
	}
	told := make(map[string]bool, len(recipients)+1)
	var live []string
	for _, r := range recipients {
		id := util.UUIDToString(r.RecipientID)
		told[id] = true
		settledElsewhere = settledElsewhere || r.IsResult
		if r.IsHandoff {
			live = append(live, id)
		}
	}
	if len(live) > 0 {
		if err := q.MarkHandoffAsResult(ctx, db.MarkHandoffAsResultParams{WorkspaceID: comment.WorkspaceID, IssueID: comment.IssueID, CommentID: comment.ID, ResultDetails: details}); err != nil {
			return err
		}
		for _, id := range live {
			// Every client refetches the inbox on a batch read of no rows, and
			// none raises a banner for it.
			pub.Publish(events.Event{
				Type: protocol.EventInboxBatchRead, WorkspaceID: workspaceID, ActorType: "agent", ActorID: authorID,
				Payload: map[string]any{"recipient_id": id, "count": 0},
			})
		}
	}

	author := events.Event{
		Type:        "task:completed",
		WorkspaceID: workspaceID,
		ActorType:   "agent",
		ActorID:     authorID,
	}
	toldBefore := maps.Clone(told)
	mentioned := targetedMemberIDs(parseMentions(comment.Content), authorID)
	requester, _, err := service.ResolveIssueRunRequester(ctx, q, comment.WorkspaceID, request)
	if err != nil {
		return err
	}
	asked := false
	if requester != "" && !(mentioned[requester] && told[requester]) {
		asked, err = q.IsIssueSubscriber(ctx, db.IsIssueSubscriberParams{
			IssueID: comment.IssueID, UserType: "member", UserID: parseUUID(requester),
		})
		if err != nil {
			return err
		}
		if asked && !told[requester] {
			told[requester] = true
			createMemberInboxItem(ctx, q, pub, requester, workspaceID, author, issueID, issue.Status,
				"new_comment", "info", issue.Title, comment.Content, details,
				loadUserPrefs(ctx, q, workspaceID, []string{requester}))
		}
	}
	if len(mentioned) == 0 {
		notifySubscribers(ctx, q, pub, issueID, issue.Status, workspaceID, author,
			told, "new_comment", "info", issue.Title, comment.Content, details)
	}

	markUnread := func(members []pgtype.UUID, includeLiveFollowers bool) {
		publishIssueUnreadForSelected(ctx, pub, q, comment.IssueID, issueID, "completed", comment.AuthorID, authorID, comment.SourceTaskID, members, includeLiveFollowers)
	}
	switch {
	case reservedReply:
		return nil
	case settledElsewhere:
		recipients, err := q.ListCommentRecipients(ctx, db.ListCommentRecipientsParams{WorkspaceID: comment.WorkspaceID, IssueID: comment.IssueID, CommentID: comment.ID})
		if err != nil {
			return err
		}
		var toldNow []pgtype.UUID
		for _, r := range recipients {
			if !toldBefore[util.UUIDToString(r.RecipientID)] {
				toldNow = append(toldNow, r.RecipientID)
			}
		}
		markUnread(toldNow, false)
	case len(mentioned) > 0:
		members := make([]pgtype.UUID, 0, len(mentioned)+1)
		for id := range mentioned {
			members = append(members, parseUUID(id))
		}
		if asked && !mentioned[requester] {
			members = append(members, parseUUID(requester))
		}
		markUnread(members, true)
	default:
		publishIssueUnread(ctx, pub, q, comment.IssueID, issueID, "completed", comment.AuthorID, authorID, comment.SourceTaskID)
	}
	return nil
}

// settleCompletedTask runs on task:completed. When the run's request is
// finished but left no report to deliver, the issue is still marked unread, so
// its sidebar dot does not depend on the agent having commented.
func settleCompletedTask(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, bus *events.Bus, e events.Event) {
	payload, ok := e.Payload.(map[string]any)
	if !ok {
		return
	}
	issueID, _ := payload["issue_id"].(string)
	issueUUID, err := util.ParseUUID(issueID)
	if err != nil {
		return
	}
	taskID, _ := payload["task_id"].(string)
	taskUUID := optionalUUID(taskID)

	var completedTask *db.AgentTaskQueue
	if taskUUID.Valid {
		if t, lookupErr := queries.GetAgentTask(ctx, taskUUID); lookupErr == nil {
			if t.IssueID != issueUUID {
				return
			}
			completedTask = &t
		} else if !errors.Is(lookupErr, pgx.ErrNoRows) {
			slog.Warn("request report: look up completed task failed", "task_id", taskID, "error", lookupErr)
			return
		}
	}

	workspace := optionalUUID(e.WorkspaceID)
	var captured *db.DirectedIssueCompletion
	if taskUUID.Valid && workspace.Valid {
		row, err := queries.GetDirectedIssueCompletion(ctx, db.GetDirectedIssueCompletionParams{
			WorkspaceID: workspace, IssueID: issueUUID, CompletionTaskID: taskUUID,
		})
		if err == nil {
			captured = &row
		} else if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("issue unread: read completion receipt failed", "task_id", taskID, "error", err)
			return
		}
	}
	result, err := settleReports(ctx, pool, queries, bus, e.WorkspaceID, issueUUID, taskUUID)
	if err != nil {
		slog.Warn("request report: settle completed task failed", "issue_id", issueID, "task_id", taskID, "error", err)
	}
	if result.running {
		return
	}
	if completedTask != nil && service.HasWakeupCheckin(*completedTask) {
		skipDirectedIssueCompletion(ctx, queries, captured)
		return
	}
	if captured != nil {
		if err == nil {
			approveDirectedIssueCompletion(ctx, pool, queries, bus, workspace, issueUUID, captured.CompletionTaskID)
		}
		return
	}
	if !result.reported {
		markIssueUnreadForCompletedRun(ctx, pool, bus, queries, e, issueUUID, completedTask, taskUUID, nil, err != nil, nil)
	}
}

// settleEndedTask runs when a run failed for good or was cancelled: its request
// drops the progress comment that was waiting, and no other request is touched.
func settleEndedTask(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, bus *events.Bus, workspaceID, issueID, taskID string) {
	issueUUID, err := util.ParseUUID(issueID)
	if err != nil {
		return
	}
	if _, err := settleReports(ctx, pool, queries, bus, workspaceID, issueUUID, optionalUUID(taskID)); err != nil {
		slog.Warn("request report: settle ended task failed",
			"issue_id", issueID, "task_id", taskID, "error", err)
	}
}

func withIssueNotifyLock(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, workspaceID, issueID pgtype.UUID, fn func(q *db.Queries) error) error {
	return withIssueNotifyLockTx(ctx, pool, queries, workspaceID, issueID, func(_ pgx.Tx, q *db.Queries) error {
		return fn(q)
	})
}

func withIssueNotifyLockTx(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, workspaceID, issueID pgtype.UUID, fn func(tx pgx.Tx, q *db.Queries) error) error {
	if pool == nil {
		return errors.New("turn settlement: database pool is required")
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	qtx := queries.WithTx(tx)
	if err := qtx.LockIssueNotifyCursor(ctx, issueID); err != nil {
		return err
	}
	// Match teardown's parent lock order and hold both rows until the
	// cursor write commits. A delete that wins either lock leaves no row
	// for the locking read, so the whole cursor operation is skipped.
	if _, err := qtx.LockIssueNotifyWorkspace(ctx, workspaceID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if _, err := qtx.LockIssueNotifyIssue(ctx, db.LockIssueNotifyIssueParams{
		IssueID: issueID, WorkspaceID: workspaceID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if err := fn(tx, qtx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func issueHasActiveWork(ctx context.Context, starter dbreader.TxStarter, params db.IssueHasActiveWorkParams) (bool, error) {
	return service.IssueHasActiveWork(ctx, starter, params)
}
