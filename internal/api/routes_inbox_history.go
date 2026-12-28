package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

func (s *Server) routesInboxHistory() {
	s.mux.HandleFunc("GET /v1/inbox/search", s.handleSearchInbox)
}

type inboxHistoryItemView struct {
	enrichedInboxItem
	TaskID    string  `json:"task_id,omitempty"`
	TaskTitle string  `json:"task_title,omitempty"`
	Snippet   string  `json:"snippet,omitempty"`
	Rank      float64 `json:"rank,omitempty"`
}

func parseDateOrUnix(raw string, endOfDay bool) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		if endOfDay {
			return t.Add(24*time.Hour - time.Second).Unix()
		}
		return t.Unix()
	}
	return 0
}

func (s *Server) handleSearchInbox(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	q := r.URL.Query()
	tab := strings.TrimSpace(q.Get("tab"))
	if tab == "" {
		tab = "open"
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	hits, embedModel, err := s.hybridSearchInbox(r.Context(), store.InboxSearchFilter{
		Tab:      tab,
		Query:    q.Get("q"),
		AgentID:  q.Get("agent"),
		Space:    q.Get("space"),
		TaskID:   q.Get("task"),
		FromUnix: parseDateOrUnix(q.Get("from"), false),
		ToUnix:   parseDateOrUnix(q.Get("to"), true),
		Limit:    limit,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rawItems := make([]store.InboxItem, len(hits))
	for i, h := range hits {
		rawItems[i] = h.Item
	}
	enriched := s.enrichInboxItems(rawItems)
	out := make([]inboxHistoryItemView, len(hits))
	for i, h := range hits {
		out[i] = inboxHistoryItemView{
			enrichedInboxItem: enriched[i],
			TaskID:            h.TaskID,
			TaskTitle:         h.TaskTitle,
			Snippet:           h.Snippet,
			Rank:              h.Rank,
		}
	}
	counts, _ := s.store.InboxTabCounts()
	mode := "list"
	if strings.TrimSpace(q.Get("q")) != "" {
		if embedModel != "" {
			mode = "hybrid"
		} else {
			mode = "fts5"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tab":         tab,
		"query":       strings.TrimSpace(q.Get("q")),
		"mode":        mode,
		"embed_model": embedModel,
		"counts":      counts,
		"items":       out,
	})
}
