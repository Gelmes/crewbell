package api

import (
	"net/http"
	"sort"
)

type digestAgent struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	LiveState       string `json:"live_state"`
	Busy            bool   `json:"busy"`
	BusySince       int64  `json:"busy_since,omitempty"`
	CurrentActivity string `json:"current_activity,omitempty"`
	AvatarURL       string `json:"avatar_url,omitempty"`
}

type spaceDigest struct {
	Space      string        `json:"space"`
	Agents     int           `json:"agents"`
	Working    int           `json:"working"`
	Waiting    int           `json:"waiting"`
	Idle       int           `json:"idle"`
	Sleeping   int           `json:"sleeping"`
	OpenTasks  int           `json:"open_tasks"`
	DoneTasks  int           `json:"done_tasks"`
	InboxOpen  int           `json:"inbox_open"`
	LiveAgents []digestAgent `json:"live_agents"`
}

func (s *Server) routesM3() {
	s.mux.HandleFunc("GET /v1/digest", s.handleDigest)
	s.mux.HandleFunc("GET /", s.handleRoot)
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
		d := &spaceDigest{Space: name, LiveAgents: []digestAgent{}}
		bySpace[name] = d
		return d
	}

	if spaces, err := s.store.ListSpaces(); err == nil {
		for _, sp := range spaces {
			ensure(sp.Name)
		}
	}
	if agents, err := s.store.ListAgents(""); err == nil {
		s.enrichAgentsLiveState(agents)
		for _, a := range agents {
			d := ensure(a.Space)
			d.Agents++
			switch a.LiveState {
			case "working":
				d.Working++
			case "waiting":
				d.Waiting++
			case "idle":
				d.Idle++
			default:
				d.Sleeping++
			}
			d.LiveAgents = append(d.LiveAgents, digestAgent{
				ID:              a.ID,
				Name:            a.CanonicalName,
				LiveState:       a.LiveState,
				Busy:            a.Busy,
				BusySince:       a.BusySince,
				CurrentActivity: a.CurrentActivity,
				AvatarURL:       a.AvatarURL,
			})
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

	stateRank := func(st string) int {
		switch st {
		case "waiting":
			return 0
		case "working":
			return 1
		case "idle":
			return 2
		default:
			return 3
		}
	}
	out := make([]spaceDigest, 0, len(bySpace))
	for _, d := range bySpace {
		sort.Slice(d.LiveAgents, func(i, j int) bool {
			ri, rj := stateRank(d.LiveAgents[i].LiveState), stateRank(d.LiveAgents[j].LiveState)
			if ri != rj {
				return ri < rj
			}
			return d.LiveAgents[i].Name < d.LiveAgents[j].Name
		})
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Space < out[j].Space })
	writeJSON(w, http.StatusOK, map[string]any{"spaces": out})
}
