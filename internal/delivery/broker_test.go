package delivery

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestDeliveryPushAckAcrossGenerationsAndHotReload(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "api", Space: "acme"})
	a2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "web", Space: "acme"})
	log, _ := events.Open("")
	b := NewBroker(st, log)

	// Attach stream on gen 1; hot-reload replaces stream cleanly.
	ch1, _ := b.AttachStream(a2.ID, 1, 100)
	ch2, detach2 := b.AttachStream(a2.ID, 1, 100)
	defer detach2()

	ev := <-ch1
	if ev.Type != "stream_replaced" {
		t.Fatalf("expected stream_replaced on old stream, got %+v", ev)
	}

	// Send message -> pushed immediately to ch2.
	sent, err := b.Send(ctx, Message{FromAgentID: a1.ID, FromName: "api", ToKind: "agent", ToRef: a2.ID, Text: "Ready?", ExpectsReply: true, Wake: true})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	pushed := <-ch2
	if pushed.Type != "message" || pushed.Message == nil || pushed.Message.ID != sent.ID {
		t.Fatalf("expected pushed message %s, got %+v", sent.ID, pushed)
	}

	// PullDue hands it out, Ack(transport) + Ack(seen_in_turn) stops redelivery permanently (even if called twice).
	due, err := b.PullDue(ctx, a2.ID)
	if err != nil || len(due) != 1 {
		t.Fatalf("expected 1 due msg, got %d err=%v", len(due), err)
	}
	if err := b.Ack(ctx, a2.ID, []string{sent.ID}, "seen_in_turn", nil); err != nil {
		t.Fatalf("ack seen_in_turn: %v", err)
	}
	// Duplicate transport ack must not downgrade seen_in_turn!
	if err := b.Ack(ctx, a2.ID, []string{sent.ID}, "transport", nil); err != nil {
		t.Fatalf("idempotent ack: %v", err)
	}
	dueAgain, _ := b.PullDue(ctx, a2.ID)
	if len(dueAgain) != 0 {
		t.Fatalf("expected 0 due msgs after seen_in_turn, got %d", len(dueAgain))
	}

	// Fencing closes old generation stream immediately.
	b.Fence(a2.ID, 2)
	fenced := <-ch2
	if fenced.Type != "fenced" {
		t.Fatalf("expected fenced event, got %+v", fenced)
	}
}

func TestAuditedCloseThreadOnUserInboxItem(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "web", Space: "acme"})
	log, _ := events.Open("")
	b := NewBroker(st, log)

	m, err := b.Send(ctx, Message{FromAgentID: a1.ID, FromName: "web", ToKind: "user", ToRef: "user", Text: "Ship behind flag?", ExpectsReply: true, Options: []string{"Yes", "No"}})
	if err != nil {
		t.Fatalf("send user question: %v", err)
	}

	// Closing without a reason must fail (Inbox-safety policy).
	if _, err := b.CloseThreads(ctx, a1.ID, []string{m.ID}, ""); err == nil {
		t.Fatalf("expected close_thread without reason to fail")
	}

	// Closing with a reason succeeds and posts an audited FYI notice.
	closed, err := b.CloseThreads(ctx, a1.ID, []string{m.ID}, "Superseded by staging deploy")
	if err != nil || len(closed) != 1 {
		t.Fatalf("audited close failed: %v %v", closed, err)
	}
	fyis, _ := st.ListInbox("open")
	if len(fyis) != 1 || fyis[0].Kind != "fyi" || fyis[0].Space != "acme" {
		t.Fatalf("expected 1 open audited FYI in space acme, got %+v", fyis)
	}
}

func TestConfirmTransportSeenAndInboxSpaceInheritance(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "api", Space: "trial"})
	a2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "web", Space: "trial"})
	log, _ := events.Open("")
	b := NewBroker(st, log)

	// Inbox question inherits sender's space ("trial"), not "default".
	_, err = b.Send(ctx, Message{FromAgentID: a1.ID, FromName: "api", ToKind: "user", ToRef: "user", Text: "Deploy?", ExpectsReply: true, Options: []string{"Yes", "No"}})
	if err != nil {
		t.Fatalf("send question: %v", err)
	}
	items, _ := st.ListInbox("open")
	if len(items) != 1 || items[0].Space != "trial" {
		t.Fatalf("expected inbox item in space trial, got %+v", items)
	}

	// Stop/SessionStart transport ack -> ConfirmTransportSeen promotes to seen_in_turn so it never requeues.
	m, _ := b.Send(ctx, Message{FromAgentID: a1.ID, FromName: "api", ToKind: "agent", ToRef: a2.ID, Text: "Ping", Wake: true})
	due, _ := b.PullDue(ctx, a2.ID)
	if len(due) != 1 {
		t.Fatalf("expected 1 due msg, got %d", len(due))
	}
	if err := b.Ack(ctx, a2.ID, []string{m.ID}, "transport", nil); err != nil {
		t.Fatalf("ack transport: %v", err)
	}
	if err := b.ConfirmTransportSeen(ctx, a2.ID); err != nil {
		t.Fatalf("confirm transport seen: %v", err)
	}
	// Even if retry timer were reset, seen_in_turn must never be returned by PullDue again.
	dueAfter, _ := b.PullDue(ctx, a2.ID)
	if len(dueAfter) != 0 {
		t.Fatalf("expected 0 due msgs after ConfirmTransportSeen, got %d", len(dueAfter))
	}
}

func TestCloseThreadCancelsUndeliveredMessage(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "sender", Space: "projects"})
	a2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "receiver", Space: "projects"})
	b := NewBroker(st, nil)

	m, err := b.Send(ctx, Message{FromAgentID: a1.ID, FromName: "sender", ToKind: "agent", ToRef: a2.ID, Text: "Cancel me", Wake: true})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	closed, err := b.CloseThreads(ctx, a1.ID, []string{m.ID}, "no longer needed")
	if err != nil || len(closed) != 1 {
		t.Fatalf("close_thread failed: closed=%v err=%v", closed, err)
	}
	if state, _ := b.DeliveryState(a2.ID, m.ID); state != "completed" {
		t.Fatalf("expected delivery state completed after close_thread, got %q", state)
	}
	if due, _ := b.PullDue(ctx, a2.ID); len(due) != 0 {
		t.Fatalf("closed message must not be returned by PullDue, got %+v", due)
	}
	if unseen, _ := b.ListUnseen(ctx, a2.ID); len(unseen) != 0 {
		t.Fatalf("closed message must not be counted as waiting in ListUnseen, got %+v", unseen)
	}
	if dt, _ := b.ListDeliveredTransport(ctx, a2.ID); len(dt) != 0 {
		t.Fatalf("closed message must not appear in ListDeliveredTransport, got %+v", dt)
	}
}

func TestCloseThreadAuthorizationAndPerRecipient(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "sender", Space: "projects"})
	a2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "rcpt1", Space: "projects"})
	a3, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "rcpt2", Space: "projects"})
	a4, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "bystander", Space: "other"})
	b := NewBroker(st, nil)

	// 1. Space announcement to a2 and a3: recipient a2 closing only closes its own copy.
	ann, err := b.Send(ctx, Message{
		FromAgentID: a1.ID, FromName: "sender", ToKind: "space", ToRef: "projects",
		Kind: "announcement", Text: "Team update", Wake: true,
	})
	if err != nil {
		t.Fatalf("send announcement: %v", err)
	}
	if _, err := b.CloseThreads(ctx, a2.ID, []string{ann.ID}, "done"); err != nil {
		t.Fatalf("recipient close failed: %v", err)
	}
	if st2, _ := b.DeliveryState(a2.ID, ann.ID); st2 != "completed" {
		t.Fatalf("expected a2 delivery completed, got %q", st2)
	}
	if due2, _ := b.PullDue(ctx, a2.ID); len(due2) != 0 {
		t.Fatalf("expected 0 due for a2, got %d", len(due2))
	}
	if due3, _ := b.PullDue(ctx, a3.ID); len(due3) != 1 || due3[0].ID != ann.ID {
		t.Fatalf("a3 must still receive announcement after a2 closed its copy, got %+v", due3)
	}

	// 2. Bystander (a4) trying to close a message from user -> a2 MUST be refused.
	userMsg, err := b.Send(ctx, Message{
		FromAgentID: "", FromName: "owner", ToKind: "agent", ToRef: a2.ID,
		Text: "Owner task", Wake: true,
	})
	if err != nil {
		t.Fatalf("send owner msg: %v", err)
	}
	if _, err := b.CloseThreads(ctx, a4.ID, []string{userMsg.ID}, "hijack"); err == nil {
		t.Fatalf("expected bystander close_thread to be refused")
	}
	if st2, _ := b.DeliveryState(a2.ID, userMsg.ID); st2 != "queued" {
		t.Fatalf("bystander refusal must leave delivery queued, got %q", st2)
	}

	// 3. Sender (a1) closing an announcement cancels all remaining undelivered copies.
	ann2, err := b.Send(ctx, Message{
		FromAgentID: a1.ID, FromName: "sender", ToKind: "space", ToRef: "projects",
		Kind: "announcement", Text: "Retracted update", Wake: true,
	})
	if err != nil {
		t.Fatalf("send ann2: %v", err)
	}
	if _, err := b.CloseThreads(ctx, a1.ID, []string{ann2.ID}, "retracted"); err != nil {
		t.Fatalf("sender close failed: %v", err)
	}
	if due2, _ := b.PullDue(ctx, a2.ID); len(due2) != 1 || due2[0].ID != userMsg.ID {
		t.Fatalf("expected only userMsg for a2 (ann2 cancelled), got %+v", due2)
	}
	if due3, _ := b.PullDue(ctx, a3.ID); len(due3) != 0 {
		t.Fatalf("expected 0 due for a3 after sender cancelled ann2, got %+v", due3)
	}
}

func TestPullDueWithBudgetLeavesOverflowQueued(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open(filepath.Join(t.TempDir(), "ev"))
	defer log.Close()
	ctx := context.Background()

	a1, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Sender", Space: "projects"})
	a2, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Receiver", Space: "projects"})
	b := NewBroker(st, log)

	// Queue 4 messages of ~3,000 chars each (~12,000 chars total).
	var sentIDs []string
	for i := 1; i <= 4; i++ {
		text := fmt.Sprintf("MSG_%d_START %s MSG_%d_END", i, strings.Repeat("x", 3000), i)
		m, err := b.Send(ctx, Message{
			FromAgentID: a1.ID, FromName: "Sender", ToKind: "agent", ToRef: a2.ID,
			Text: text, Wake: true,
		})
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		sentIDs = append(sentIDs, m.ID)
	}

	// First budgeted pull (9,000 chars) should return only the first 2 messages (~6,100 chars),
	// leaving messages 3 and 4 untouched in 'queued' state.
	batch1, err := b.PullDueWithBudget(ctx, a2.ID, 9000)
	if err != nil {
		t.Fatalf("pull batch1: %v", err)
	}
	if len(batch1) != 2 || batch1[0].ID != sentIDs[0] || batch1[1].ID != sentIDs[1] {
		t.Fatalf("expected batch1=[%s,%s], got %d msgs", sentIDs[0], sentIDs[1], len(batch1))
	}
	if st2, _ := b.DeliveryState(a2.ID, sentIDs[2]); st2 != "queued" {
		t.Fatalf("overflow msg %s must remain queued, got %q", sentIDs[2], st2)
	}
	if st3, _ := b.DeliveryState(a2.ID, sentIDs[3]); st3 != "queued" {
		t.Fatalf("overflow msg %s must remain queued, got %q", sentIDs[3], st3)
	}

	// Ack only batch1; next pull must immediately return batch2 ([msg3, msg4]) without retry delay.
	if err := b.Ack(ctx, a2.ID, []string{sentIDs[0], sentIDs[1]}, "transport", nil); err != nil {
		t.Fatalf("ack batch1: %v", err)
	}
	batch2, err := b.PullDueWithBudget(ctx, a2.ID, 9000)
	if err != nil {
		t.Fatalf("pull batch2: %v", err)
	}
	if len(batch2) != 2 || batch2[0].ID != sentIDs[2] || batch2[1].ID != sentIDs[3] {
		t.Fatalf("expected batch2=[%s,%s], got %d msgs", sentIDs[2], sentIDs[3], len(batch2))
	}

	// A single oversized message (> maxChars) must still be delivered so the queue never stalls.
	huge, err := b.Send(ctx, Message{
		FromAgentID: a1.ID, FromName: "Sender", ToKind: "agent", ToRef: a2.ID,
		Text: strings.Repeat("H", 11000), Wake: true,
	})
	if err != nil {
		t.Fatalf("send huge: %v", err)
	}
	if err := b.Ack(ctx, a2.ID, []string{sentIDs[2], sentIDs[3]}, "transport", nil); err != nil {
		t.Fatalf("ack batch2: %v", err)
	}
	batch3, err := b.PullDueWithBudget(ctx, a2.ID, 9000)
	if err != nil {
		t.Fatalf("pull huge: %v", err)
	}
	if len(batch3) != 1 || batch3[0].ID != huge.ID {
		t.Fatalf("expected oversized single message %s to still deliver, got %+v", huge.ID, batch3)
	}
}

func TestCloseThreadOutcomesSuppressFYIForAnsweredOrReplaced(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open(filepath.Join(t.TempDir(), "ev"))
	defer log.Close()
	ctx := context.Background()

	ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Planner", Space: "projects"})
	b := NewBroker(st, log)

	// 1. answered_elsewhere: no FYI card, item moves to Answered (status=resolved) with reason.
	q1, err := b.Send(ctx, Message{
		FromAgentID: ag.ID, FromName: ag.CanonicalName, ToKind: "user", ToRef: "user",
		Text: "Should we deploy v2?", ExpectsReply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q1.ID}, CloseThreadOptions{
		Outcome: "answered_elsewhere",
	}); err == nil {
		t.Fatalf("expected answered_elsewhere without reason to fail")
	}
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q1.ID}, CloseThreadOptions{
		Outcome: "answered_elsewhere",
		Reason:  "Owner approved in terminal",
	}); err != nil {
		t.Fatalf("answered_elsewhere close failed: %v", err)
	}
	openItems, _ := st.ListInbox("open")
	if len(openItems) != 0 {
		t.Fatalf("answered_elsewhere must not create any FYI card, got open=%+v", openItems)
	}
	answered, _ := st.SearchInbox(store.InboxSearchFilter{Tab: "answered"})
	if len(answered) != 1 || answered[0].Item.Status != "resolved" || !strings.Contains(answered[0].Item.Resolution, "Answered elsewhere") || !strings.Contains(answered[0].Item.Resolution, "Owner approved in terminal") {
		t.Fatalf("expected q1 under Answered with resolved status & reason, got %+v", answered)
	}

	// 2. replaced: validates replaced_by strictly (missing, unknown, self, older, other agent, non-user all refused).
	otherAg, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Other", Space: "projects"})
	q2, err := b.Send(ctx, Message{
		FromAgentID: ag.ID, FromName: ag.CanonicalName, ToKind: "user", ToRef: "user",
		Text: "Old phrasing of question", ExpectsReply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherAgMsg, err := b.Send(ctx, Message{
		FromAgentID: otherAg.ID, FromName: otherAg.CanonicalName, ToKind: "user", ToRef: "user",
		Text: "Another agent question", ExpectsReply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	agentToAgentMsg, err := b.Send(ctx, Message{
		FromAgentID: ag.ID, FromName: ag.CanonicalName, ToKind: "agent", ToRef: otherAg.ID,
		Text: "Not a user message",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Missing replaced_by (even with reason) -> refused.
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q2.ID}, CloseThreadOptions{
		Outcome: "replaced", Reason: "no id provided",
	}); err == nil {
		t.Fatalf("expected replaced without replaced_by to fail")
	}
	// Unknown id -> refused.
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q2.ID}, CloseThreadOptions{
		Outcome: "replaced", ReplacedBy: "m9999", Reason: "does not exist",
	}); err == nil {
		t.Fatalf("expected replaced with unknown id to fail")
	}
	// Self id -> refused.
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q2.ID}, CloseThreadOptions{
		Outcome: "replaced", ReplacedBy: q2.ID, Reason: "self replace",
	}); err == nil {
		t.Fatalf("expected replaced with own id to fail")
	}
	// Older message (q1 was sent before q2) -> refused.
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q2.ID}, CloseThreadOptions{
		Outcome: "replaced", ReplacedBy: q1.ID, Reason: "older msg",
	}); err == nil {
		t.Fatalf("expected replaced with older message to fail")
	}
	// Another agent's message -> refused.
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q2.ID}, CloseThreadOptions{
		Outcome: "replaced", ReplacedBy: otherAgMsg.ID, Reason: "other agent",
	}); err == nil {
		t.Fatalf("expected replaced with another agent's message to fail")
	}
	// Non-user message -> refused.
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q2.ID}, CloseThreadOptions{
		Outcome: "replaced", ReplacedBy: agentToAgentMsg.ID, Reason: "not to user",
	}); err == nil {
		t.Fatalf("expected replaced with non-user message to fail")
	}
	// Verify q2 is STILL open after all those refusals!
	openBefore, _ := st.ListInbox("open")
	foundQ2Open := false
	for _, it := range openBefore {
		if it.RefID == q2.ID {
			foundQ2Open = true
		}
	}
	if !foundQ2Open {
		t.Fatalf("q2 must remain open after invalid replaced_by attempts, got open=%+v", openBefore)
	}

	// Valid replacement: newer message to user from the SAME agent -> succeeds with no FYI card!
	q2Replacement, err := b.Send(ctx, Message{
		FromAgentID: ag.ID, FromName: ag.CanonicalName, ToKind: "user", ToRef: "user",
		Text: "Updated combined question", ExpectsReply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q2.ID}, CloseThreadOptions{
		Outcome:    "replaced",
		ReplacedBy: q2Replacement.ID,
		Reason:     "Combined into single question",
	}); err != nil {
		t.Fatalf("valid replaced close failed: %v", err)
	}
	openItems, _ = st.ListInbox("open")
	for _, it := range openItems {
		if it.Kind == "fyi" || it.RefID == q2.ID {
			t.Fatalf("replaced must close q2 and create no FYI card, got open=%+v", openItems)
		}
	}
	answered, _ = st.SearchInbox(store.InboxSearchFilter{Tab: "answered"})
	foundQ2 := false
	for _, h := range answered {
		if h.Item.RefID == q2.ID {
			foundQ2 = true
			if h.Item.Status != "dismissed" || !strings.Contains(h.Item.Resolution, "Replaced by "+q2Replacement.ID) || !strings.Contains(h.Item.Resolution, "Combined into single question") {
				t.Fatalf("unexpected q2 resolution: %+v", h.Item)
			}
		}
	}
	if !foundQ2 {
		t.Fatalf("expected q2 under Answered tab, got %+v", answered)
	}

	// 3. dropped (default): STILL posts the one-line FYI card per rule r5.
	q3, err := b.Send(ctx, Message{
		FromAgentID: ag.ID, FromName: ag.CanonicalName, ToKind: "user", ToRef: "user",
		Text: "No longer relevant question", ExpectsReply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q3.ID}, CloseThreadOptions{
		Outcome: "dropped",
		Reason:  "Issue resolved automatically",
	}); err != nil {
		t.Fatalf("dropped close failed: %v", err)
	}
	openItems, _ = st.ListInbox("open")
	foundDroppedQ3 := false
	for _, it := range openItems {
		if it.Kind == "fyi" && strings.Contains(it.Title, "Dropped "+q3.ID) {
			foundDroppedQ3 = true
		}
	}
	if !foundDroppedQ3 {
		t.Fatalf("dropped must still post one-line FYI card for %s, got open=%+v", q3.ID, openItems)
	}

	// 4. Unknown outcome is rejected.
	if _, err := b.CloseThreadsWithOptions(ctx, ag.ID, []string{q3.ID}, CloseThreadOptions{
		Outcome: "bogus",
		Reason:  "test",
	}); err == nil {
		t.Fatalf("expected unknown outcome to fail")
	}
}
