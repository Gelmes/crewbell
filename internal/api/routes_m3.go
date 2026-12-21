package api

import (
	"net/http"
	"sort"

	"github.com/crewbell/crewbell/internal/webui"
)

type spaceDigest struct {
	Space     string `json:"space"`
	Agents    int    `json:"agents"`
	OpenTasks int    `json:"open_tasks"`
	DoneTasks int    `json:"done_tasks"`
	InboxOpen int    `json:"inbox_open"`
}

func (s *Server) routesM3() {
	s.mux.HandleFunc("GET /v1/digest", s.handleDigest)
	s.mux.Handle("GET /", webui.Handler())
}

func (s *Server) handleDigest(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	bySpace := map[string]*spaceDigest{}
	ensure := func(name string) *spaceDigest {
		if name == "" {
			name = "default"
		}
		if d, ok := bySpace[name]; ok {
			return d
		}
		d := &spaceDigest{Space: name}
		bySpace[name] = d
		return d
	}

	if spaces, err := s.store.ListSpaces(); err == nil {
		for _, sp := range spaces {
			ensure(sp.Name)
		}
	}
	if agents, err := s.store.ListAgents(""); err == nil {
		for _, a := range agents {
			ensure(a.Space).Agents++
		}
	}
	if tasks, err := s.store.ListTasks(""); err == nil {
		for _, t := range tasks {
			d := ensure(t.Space)
			if t.Status == "done" {
				d.DoneTasks++
			} else if t.Status == "open" || t.Status == "in_progress" {
				d.OpenTasks++
			}
		}
	}
	if items, err := s.store.ListInbox("open"); err == nil {
		for _, it := range items {
			if it.Kind != "fyi" {
				ensure(it.Space).InboxOpen++
			}
		}
	}

	out := make([]spaceDigest, 0, len(bySpace))
	for _, d := range bySpace {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Space < out[j].Space })
	writeJSON(w, http.StatusOK, map[string]any{"spaces": out})
}
