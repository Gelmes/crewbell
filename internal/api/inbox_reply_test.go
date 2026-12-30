package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestInboxTypedRepliesDeliveredOnceOnWebAndPhoneRoutes(t *testing.T) {
	type cardCase struct {
		name    string
		kind    string
		refID   string
		title   string
		options []string
		reply   string
		typed   bool
	}
	cases := []cardCase{
		{
			name:    "fyi",
			kind:    "fyi",
			refID:   "m100",
			title:   "Build finished with warnings",
			options: []string{"Dismiss"},
			reply:   "Please fix the two warnings before release",
			typed:   true,
		},
		{
			name:    "question",
			kind:    "question",
			refID:   "m101",
			title:   "Deploy to staging now?",
			options: []string{"Yes", "No"},
			reply:   "Wait until after the nightly run",
			typed:   true,
		},
		{
			name:    "task",
			kind:    "task",
			refID:   "t55",
			title:   "Review draft changelog",
			options: []string{"Done", "Dismiss"},
			reply:   "Add the migration note and re-send",
			typed:   true,
		},
		{
			name:    "stuck",
			kind:    "fyi",
			refID:   "stuck:agent",
			title:   "Start stuck: Worker-One",
			options: []string{"Dismiss"},
			reply:   "I cleared the prompt, continue now",
			typed:   false, // also verify freeform text works even without explicit typed:true (e.g. phone client)
		},
	}

	for _, route := range []string{"web", "phone"} {
		for _, tc := range cases {
			t.Run(route+"_"+tc.name, func(t *testing.T) {
				st, err := store.Open(":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				log, _ := events.Open("")
				srv := api.New(st, log)
				ownerKey := srv.HubKey()
				ctx := context.Background()

				ag, err := st.CreateAgent(ctx, store.Agent{
					CanonicalName: "Worker-One",
					Space:         "work",
					CLIKind:       "claude",
					RunStyle:      "workday",
					Status:        "sleeping",
				})
				if err != nil {
					t.Fatal(err)
				}
				refID := tc.refID
				if refID == "stuck:agent" {
					refID = "stuck:" + ag.ID
				}
				it, err := st.CreateInboxItem(ctx, store.InboxItem{
					Kind:    tc.kind,
					AgentID: ag.ID,
					Space:   "work",
					RefID:   refID,
					Title:   tc.title,
					Body:    "Card details",
					Options: tc.options,
				})
				if err != nil {
					t.Fatal(err)
				}

				path := "/v1/inbox/" + it.ID + "/resolve"
				if route == "phone" {
					path = "/v1/client/inbox/" + it.ID + "/resolve"
				}
				payloadMap := map[string]any{"resolution": tc.reply}
				if tc.typed {
					payloadMap["typed"] = true
				}
				rawBody, _ := json.Marshal(payloadMap)
				req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901"+path, bytes.NewReader(rawBody))
				req.Host = "127.0.0.1:7901"
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Crewbell-Key", ownerKey)
				rr := httptest.NewRecorder()
				srv.ServeHTTP(rr, req)
				if rr.Code != http.StatusOK {
					t.Fatalf("%s resolve failed: %d %s", route, rr.Code, rr.Body.String())
				}

				var resp map[string]any
				if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
					t.Fatalf("decode response: %v", err)
				}
				if gotSentTo, _ := resp["sent_to"].(string); gotSentTo != "Worker-One" {
					t.Fatalf("expected sent_to=Worker-One, got %q (body=%s)", gotSentTo, rr.Body.String())
				}

				// Verify exactly 1 delivery queued for ag, with wake=1, quoting the card title and reply text.
				rows, err := st.DB().Query(`
					SELECT m.text, m.wake
					FROM deliveries d JOIN messages m ON m.id = d.msg_id
					WHERE d.target_agent_id = ?`, ag.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var texts []string
				var wakes []int
				for rows.Next() {
					var txt string
					var wake int
					if err := rows.Scan(&txt, &wake); err != nil {
						t.Fatal(err)
					}
					texts = append(texts, txt)
					wakes = append(wakes, wake)
				}
				if len(texts) != 1 {
					t.Fatalf("expected exactly 1 delivery for %s/%s, got %d (%v)", route, tc.name, len(texts), texts)
				}
				if wakes[0] != 1 {
					t.Fatalf("expected wake=1 for typed reply, got %d", wakes[0])
				}
				if !strings.Contains(texts[0], tc.title) {
					t.Fatalf("expected delivered message to quote card title %q, got %q", tc.title, texts[0])
				}
				if !strings.Contains(texts[0], tc.reply) {
					t.Fatalf("expected delivered message to include reply %q, got %q", tc.reply, texts[0])
				}
			})
		}
	}
}

func TestInboxDismissAndNonAnswerButtonsDeliverNothing(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Worker-One", Space: "work", CLIKind: "claude", Status: "sleeping"})

	for _, tc := range []struct {
		route      string
		kind       string
		options    []string
		resolution string
	}{
		{"web", "fyi", []string{"Dismiss"}, "Dismiss"},
		{"phone", "fyi", []string{"Dismiss"}, "Dismissed"},
		{"web", "question", []string{"Yes", "No"}, "Dismiss"},
		{"web", "task", []string{"Done", "Dismiss"}, "Done"},
		{"phone", "task", []string{"Done", "Dismiss"}, "Dismiss"},
	} {
		it, _ := st.CreateInboxItem(ctx, store.InboxItem{
			Kind: tc.kind, AgentID: ag.ID, Space: "work", Title: "Notice", Options: tc.options,
		})
		path := "/v1/inbox/" + it.ID + "/resolve"
		if tc.route == "phone" {
			path = "/v1/client/inbox/" + it.ID + "/resolve"
		}
		raw, _ := json.Marshal(map[string]any{"resolution": tc.resolution})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901"+path, bytes.NewReader(raw))
		req.Host = "127.0.0.1:7901"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("resolve %+v failed: %d %s", tc, rr.Code, rr.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if sentTo, _ := resp["sent_to"].(string); sentTo != "" {
			t.Fatalf("expected empty sent_to for %+v, got %q", tc, sentTo)
		}
	}

	var count int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries WHERE target_agent_id = ?`, ag.ID).Scan(&count)
	if count != 0 {
		t.Fatalf("dismiss and non-answer buttons must deliver 0 messages, got %d", count)
	}
}

func TestInboxTypedReplyFallsBackToSpaceLeadAndErrorsWhenNoneAvailable(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	lead, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Space-Lead", Space: "work", CLIKind: "claude", Status: "sleeping"})
	retired, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Old-Worker", Space: "work", CLIKind: "claude", Status: "offline"})
	_, _ = st.UpdateAgentFields(ctx, retired.ID, func(a *store.Agent) { a.RetiredAt = 1700000000 })
	if err := st.UpsertSpace(ctx, store.Space{Name: "work", LeadAgent: lead.ID}); err != nil {
		t.Fatal(err)
	}

	// 1. Card whose agent is retired -> routes to Space-Lead.
	itRetired, _ := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "fyi", AgentID: retired.ID, Space: "work", Title: "Old worker report", Options: []string{"Dismiss"},
	})
	req1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/"+itRetired.ID+"/resolve",
		bytes.NewBufferString(`{"resolution":"Please follow up on this","typed":true}`))
	req1.Host = "127.0.0.1:7901"
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("X-Crewbell-Key", ownerKey)
	rr1 := httptest.NewRecorder()
	srv.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusOK {
		t.Fatalf("expected 200 routing to space lead, got %d %s", rr1.Code, rr1.Body.String())
	}
	var resp1 map[string]any
	_ = json.Unmarshal(rr1.Body.Bytes(), &resp1)
	if resp1["sent_to"] != "Space-Lead" {
		t.Fatalf("expected sent_to=Space-Lead, got %v", resp1["sent_to"])
	}
	var leadText string
	if err := st.DB().QueryRow(`SELECT m.text FROM deliveries d JOIN messages m ON m.id=d.msg_id WHERE d.target_agent_id=?`, lead.ID).Scan(&leadText); err != nil {
		t.Fatalf("expected delivery to Space-Lead: %v", err)
	}
	if !strings.Contains(leadText, "Old worker report") || !strings.Contains(leadText, "routed to space lead") {
		t.Fatalf("expected title and lead fallback note in %q", leadText)
	}

	// 2. Card in a space with NO active agent and NO space lead -> returns error and keeps card OPEN (never drops silently).
	itOrphan, _ := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "fyi", AgentID: "a-missing", Space: "orphan-space", Title: "Orphan notice", Options: []string{"Dismiss"},
	})
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/"+itOrphan.ID+"/resolve",
		bytes.NewBufferString(`{"resolution":"Do not lose this reply","typed":true}`))
	req2.Host = "127.0.0.1:7901"
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Crewbell-Key", ownerKey)
	rr2 := httptest.NewRecorder()
	srv.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 when no active agent or space lead exists, got %d %s", rr2.Code, rr2.Body.String())
	}
	stillOpen, _ := st.GetInboxItem(itOrphan.ID)
	if stillOpen.Status != "open" {
		t.Fatalf("card must remain open when typed reply cannot be delivered, got status=%q", stillOpen.Status)
	}
}

func TestInboxApproveWithNoteOnAgentlessCardAndShortPhoneRepliesAndStartFreshNote(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	// 1. Should 1: Approve + note on system cards with empty AgentID, device ID ("d1"),
	//    or workflow ID ("workflow:w1") in a space with no lead MUST succeed, saving the note.
	for _, sc := range []struct {
		kind    string
		agentID string
		title   string
	}{
		{"push_key_approval", "", "Approve push key"},
		{"webauthn_approval", "d1", "Approve passkey for device d1"},
		{"workflow_gate", "workflow:w1", "Approve workflow gate"},
	} {
		itSys, _ := st.CreateInboxItem(ctx, store.InboxItem{
			Kind: sc.kind, AgentID: sc.agentID, Space: "no-lead-space", Title: sc.title, Options: []string{"Approve", "Deny"},
		})
		r1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/"+itSys.ID+"/resolve",
			bytes.NewBufferString(`{"resolution":"Approve","note":"Rotated on laptop"}`))
		r1.Host = "127.0.0.1:7901"
		r1.Header.Set("Content-Type", "application/json")
		r1.Header.Set("X-Crewbell-Key", ownerKey)
		rr1 := httptest.NewRecorder()
		srv.ServeHTTP(rr1, r1)
		if rr1.Code != http.StatusOK {
			t.Fatalf("expected 200 for Approve+note on %s (agent_id=%q), got %d %s", sc.kind, sc.agentID, rr1.Code, rr1.Body.String())
		}
		gotSys, _ := st.GetInboxItem(itSys.ID)
		if gotSys.Status != "resolved" || !strings.Contains(gotSys.Resolution, "Rotated on laptop") {
			t.Fatalf("expected %s card resolved with note kept, got %+v", sc.kind, gotSys)
		}
	}

	// 2. Should 3: Phone route without typed:true must deliver short replies ("ok", "got it", "Done") on FYI cards.
	ag, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Worker-Phone", Space: "work", CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	for _, reply := range []string{"ok", "got it", "Done"} {
		itFYI, _ := st.CreateInboxItem(ctx, store.InboxItem{
			Kind: "fyi", AgentID: ag.ID, Space: "work", RefID: "stuck:" + ag.ID, Title: "Status update", Options: []string{"Dismiss"},
		})
		body, _ := json.Marshal(map[string]any{"resolution": reply})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/inbox/"+itFYI.ID+"/resolve", bytes.NewReader(body))
		req.Host = "127.0.0.1:7901"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("phone short reply %q failed: %d %s", reply, rr.Code, rr.Body.String())
		}
	}
	var count int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries WHERE target_agent_id=?`, ag.ID).Scan(&count)
	if count != 3 {
		t.Fatalf("expected 3 deliveries for short phone FYI replies (ok, got it, Done), got %d", count)
	}
	// Nit check: non-message RefID ("stuck:...") must NOT be stored in messages.reply_to.
	var badReplyTo int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE to_ref=? AND reply_to != ''`, ag.ID).Scan(&badReplyTo)
	if badReplyTo != 0 {
		t.Fatalf("expected empty reply_to for non-message ref_id, got %d non-empty", badReplyTo)
	}

	// 3. Nit check: scheduled offline agent returns sent_note indicating next scheduled run.
	schedAg, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Daily-Job", Space: "work", CLIKind: "claude", RunStyle: "scheduled", Status: "sleeping",
	})
	itSched, _ := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "fyi", AgentID: schedAg.ID, Space: "work", Title: "Daily summary", Options: []string{"Dismiss"},
	})
	rSched := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/"+itSched.ID+"/resolve",
		bytes.NewBufferString(`{"resolution":"Adjust next run","typed":true}`))
	rSched.Host = "127.0.0.1:7901"
	rSched.Header.Set("Content-Type", "application/json")
	rSched.Header.Set("X-Crewbell-Key", ownerKey)
	rrSched := httptest.NewRecorder()
	srv.ServeHTTP(rrSched, rSched)
	var respSched map[string]any
	_ = json.Unmarshal(rrSched.Body.Bytes(), &respSched)
	if note, _ := respSched["sent_note"].(string); !strings.Contains(note, "next scheduled run") {
		t.Fatalf("expected sent_note mentioning next scheduled run, got %+v", respSched)
	}

	// 4. Should 4: "Start fresh" + note on resume_missing card MUST start fresh (ResumeID=="") AND deliver note.
	ctrl := &fakeControllerBackend{ready: true}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")
	agMissing, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Missing-Chat", Space: "work", CLIKind: "claude", RunStyle: "workday",
		Status: "offline", LastConversationID: "stale-conv-123",
	})
	itFresh, _ := st.CreateInboxItem(ctx, store.InboxItem{
		Kind: "resume_missing", AgentID: agMissing.ID, Space: "work", Title: "Saved chat missing", Options: []string{"Start fresh", "Dismiss"},
	})
	rFresh := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/inbox/"+itFresh.ID+"/resolve",
		bytes.NewBufferString(`{"resolution":"Start fresh","note":"Check the build log"}`))
	rFresh.Host = "127.0.0.1:7901"
	rFresh.Header.Set("Content-Type", "application/json")
	rFresh.Header.Set("X-Crewbell-Key", ownerKey)
	rrFresh := httptest.NewRecorder()
	srv.ServeHTTP(rrFresh, rFresh)
	if rrFresh.Code != http.StatusOK {
		t.Fatalf("Start fresh + note failed: %d %s", rrFresh.Code, rrFresh.Body.String())
	}
	ctrl.mu.Lock()
	launchedCount := len(ctrl.launched)
	var resumeUsed string
	if launchedCount > 0 {
		resumeUsed = ctrl.launched[0].ResumeID
	}
	ctrl.mu.Unlock()
	if launchedCount != 1 || resumeUsed != "" {
		t.Fatalf("expected Start fresh + note to launch 1 fresh session (ResumeID==\"\"), got launches=%d resumeID=%q", launchedCount, resumeUsed)
	}
	var noteCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries WHERE target_agent_id=?`, agMissing.ID).Scan(&noteCount)
	if noteCount != 1 {
		t.Fatalf("expected note queued for fresh session, got %d deliveries", noteCount)
	}
}

func TestCloseThreadNotifiesInboxSubscribersAndAlreadyClosedReturnsDetails(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	ownerKey := srv.HubKey()
	ctx := context.Background()

	ctrl := &fakeControllerBackend{ready: true}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")
	ag, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Lead-Worker", Space: "work", CLIKind: "claude", RunStyle: "workday", Status: "sleeping",
	})
	if _, err := srv.StartAgent(ctx, ag.ID, false, true); err != nil {
		t.Fatal(err)
	}
	tok := ctrl.launched[0].Token

	// Subscribe to inbox notifications (feeds SSE /v1/client/events).
	subCh := make(chan store.InboxItem, 16)
	st.OnInboxChanged(func(it store.InboxItem) {
		select {
		case subCh <- it:
		default:
		}
	})

	// Agent sends a question to user -> creates open inbox item.
	sendReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages",
		bytes.NewBufferString(`{"to_kind":"user","to_ref":"user","text":"Approve deploy?","expects_reply":true,"options":["Yes","No"]}`))
	sendReq.Host = "127.0.0.1:7901"
	sendReq.Header.Set("Content-Type", "application/json")
	sendReq.Header.Set("Authorization", "Bearer "+tok)
	sendReq.Header.Set("X-Crewbell-PID", "9191")
	rrSend := httptest.NewRecorder()
	srv.ServeHTTP(rrSend, sendReq)
	if rrSend.Code != http.StatusCreated && rrSend.Code != http.StatusOK {
		t.Fatalf("send question failed: %d %s", rrSend.Code, rrSend.Body.String())
	}
	var msgResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rrSend.Body.Bytes(), &msgResp)

	recvEvent := func(label string) store.InboxItem {
		t.Helper()
		select {
		case ev := <-subCh:
			return ev
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s inbox notification", label)
			return store.InboxItem{}
		}
	}

	// Drain initial open-card notification.
	itOpen := recvEvent("open")
	if itOpen.Status != "open" {
		t.Fatalf("expected open inbox notification, got %+v", itOpen)
	}

	// Agent closes thread via /v1/threads/close -> MUST broadcast dismissed inbox notification with closer's name.
	closeBody, _ := json.Marshal(map[string]any{"ids": []string{msgResp.ID}, "reason": "answered in terminal"})
	closeReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/threads/close", bytes.NewReader(closeBody))
	closeReq.Host = "127.0.0.1:7901"
	closeReq.Header.Set("Content-Type", "application/json")
	closeReq.Header.Set("Authorization", "Bearer "+tok)
	closeReq.Header.Set("X-Crewbell-PID", "9191")
	rrClose := httptest.NewRecorder()
	srv.ServeHTTP(rrClose, closeReq)
	if rrClose.Code != http.StatusOK {
		t.Fatalf("close_thread failed: %d %s", rrClose.Code, rrClose.Body.String())
	}

	// Expect dismissed notification on subCh (order with audited FYI notice may vary, check first 2 events).
	var gotDismissed *store.InboxItem
	for i := 0; i < 2; i++ {
		ev := recvEvent("dismissed")
		if ev.ID == itOpen.ID && ev.Status == "dismissed" {
			evCopy := ev
			gotDismissed = &evCopy
			break
		}
	}
	if gotDismissed == nil {
		t.Fatalf("expected dismissed inbox notification for %s after close_thread", itOpen.ID)
	}
	if gotDismissed.Resolution != "closed by Lead-Worker: answered in terminal" {
		t.Fatalf("unexpected close resolution: %q", gotDismissed.Resolution)
	}

	// Stale page pressing "Yes" on BOTH web and phone routes gets 409 with already_closed=true and resolution details.
	for _, path := range []string{"/v1/inbox/" + itOpen.ID + "/resolve", "/v1/client/inbox/" + itOpen.ID + "/resolve"} {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901"+path, bytes.NewBufferString(`{"resolution":"Yes"}`))
		r.Host = "127.0.0.1:7901"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, r)
		if rr.Code != http.StatusConflict {
			t.Fatalf("%s expected 409 Conflict, got %d %s", path, rr.Code, rr.Body.String())
		}
		var conflict map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &conflict)
		if conflict["already_closed"] != true {
			t.Fatalf("%s expected already_closed=true, got %+v", path, conflict)
		}
		if resStr, _ := conflict["resolution"].(string); resStr != "closed by Lead-Worker: answered in terminal" {
			t.Fatalf("%s expected resolution details, got %q", path, resStr)
		}
	}
}
