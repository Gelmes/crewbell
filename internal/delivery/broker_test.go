package delivery

import (
	"context"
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
