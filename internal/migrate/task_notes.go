package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/crewbell/crewbell/internal/store"
)

// TaskNotesUpdate describes one Crewbell task that received (or would receive in dry-run)
// backfilled notes from ~/.peerlink/tasks.json.
type TaskNotesUpdate struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	BeforeNotes int    `json:"before_notes"`
	AfterNotes  int    `json:"after_notes"`
	AddedNotes  int    `json:"added_notes"`
}

// TaskNotesMismatch records a task whose ID exists in both systems but whose title differs,
// so it was intentionally skipped (we never match on ID alone).
type TaskNotesMismatch struct {
	ID            string `json:"id"`
	PeerlinkTitle string `json:"peerlink_title"`
	CrewbellTitle string `json:"crewbell_title"`
}

// TaskNotesReport summarizes a dry-run or live backfill of task notes from ~/.peerlink/tasks.json.
type TaskNotesReport struct {
	SourceDir            string              `json:"source_dir"`
	DryRun               bool                `json:"dry_run"`
	PeerlinkTasks        int                 `json:"peerlink_tasks"`
	MatchedTasks         int                 `json:"matched_tasks"`
	TasksUpdated         int                 `json:"tasks_updated"`
	NotesAdded           int                 `json:"notes_added"`
	Unchanged            int                 `json:"unchanged"`
	SkippedMissing       int                 `json:"skipped_missing"`
	SkippedTitleMismatch []TaskNotesMismatch `json:"skipped_title_mismatch,omitempty"`
	Updated              []TaskNotesUpdate   `json:"updated,omitempty"`
}

func legacyTaskTitle(t legacyTask) string {
	title := nonEmpty(t.Title, firstLine(t.Text, 120))
	if jira := t.Jira.First(); jira != "" && !strings.Contains(title, jira) {
		title = fmt.Sprintf("[%s] %s", jira, title)
	}
	return title
}

func readLegacyTasksFile(path string) ([]legacyTask, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil, nil
	}
	var list []legacyTask
	if err := json.Unmarshal(b, &list); err == nil {
		return list, nil
	}
	var byID map[string]legacyTask
	if err := json.Unmarshal(b, &byID); err == nil {
		out := make([]legacyTask, 0, len(byID))
		for id, t := range byID {
			if t.ID == "" {
				t.ID = id
			}
			out = append(out, t)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return out, nil
	}
	return nil, fmt.Errorf("parse %s: expected JSON array or object of tasks", path)
}

type taskNoteKey struct {
	Ts   int64
	By   string
	Text string
}

type taskNoteNoTsKey struct {
	By   string
	Text string
}

// ImportTaskNotes reads <srcDir>/tasks.json (read-only) and backfills missing notes onto
// existing Crewbell tasks that match on BOTH id AND title (never id alone).
// It is strictly idempotent: running it twice changes nothing on the second run.
func ImportTaskNotes(ctx context.Context, srcDir string, st *store.Store, dryRun bool) (TaskNotesReport, error) {
	rep := TaskNotesReport{
		SourceDir: srcDir,
		DryRun:    dryRun,
	}
	if st == nil {
		return rep, fmt.Errorf("store is required")
	}
	tasksPath := filepath.Join(srcDir, "tasks.json")
	tasksList, err := readLegacyTasksFile(tasksPath)
	if err != nil {
		return rep, fmt.Errorf("read %s: %w", tasksPath, err)
	}
	rep.PeerlinkTasks = len(tasksList)

	for _, t := range tasksList {
		id := strings.TrimSpace(t.ID)
		if id == "" {
			continue
		}

		wantTitle := strings.TrimSpace(legacyTaskTitle(t))
		rawNotes := t.Log
		if len(rawNotes) == 0 {
			rawNotes = t.Notes
		}
		fallbackTs := tsOr(t.Updated, tsOr(t.Created, 0))
		peerNotes := make([]store.TaskNote, 0, len(rawNotes)+1)
		for _, n := range rawNotes {
			if strings.TrimSpace(n.Text) == "" {
				continue
			}
			peerNotes = append(peerNotes, store.TaskNote{
				By:      strings.TrimSpace(n.By),
				Text:    n.Text,
				Blocked: n.Blocked,
				Ts:      tsOr(n.Ts, fallbackTs),
			})
		}
		if len(peerNotes) == 0 && strings.TrimSpace(t.Note) != "" {
			peerNotes = append(peerNotes, store.TaskNote{
				By:   "import",
				Text: strings.TrimSpace(t.Note),
				Ts:   fallbackTs,
			})
		}

		var (
			titleMismatch *TaskNotesMismatch
			updateInfo    *TaskNotesUpdate
			matched       bool
		)

		mergeFn := func(existing store.Task) ([]store.TaskNote, bool, bool) {
			haveTitle := strings.TrimSpace(existing.Title)
			if wantTitle == "" || haveTitle == "" || wantTitle != haveTitle {
				titleMismatch = &TaskNotesMismatch{
					ID:            id,
					PeerlinkTitle: wantTitle,
					CrewbellTitle: haveTitle,
				}
				return nil, false, false
			}
			matched = true

			seen := make(map[taskNoteKey]bool, len(existing.Notes))
			seenNoTs := make(map[taskNoteNoTsKey]bool, len(existing.Notes))
			for _, n := range existing.Notes {
				k := taskNoteKey{Ts: n.Ts, By: strings.TrimSpace(n.By), Text: strings.TrimSpace(n.Text)}
				seen[k] = true
				if n.Ts == 0 {
					seenNoTs[taskNoteNoTsKey{By: k.By, Text: k.Text}] = true
				}
			}

			var toAdd []store.TaskNote
			for _, cand := range peerNotes {
				k := taskNoteKey{Ts: cand.Ts, By: strings.TrimSpace(cand.By), Text: strings.TrimSpace(cand.Text)}
				if seen[k] {
					continue
				}
				if cand.Ts == 0 && seenNoTs[taskNoteNoTsKey{By: k.By, Text: k.Text}] {
					continue
				}
				seen[k] = true
				if cand.Ts == 0 {
					seenNoTs[taskNoteNoTsKey{By: k.By, Text: k.Text}] = true
				}
				toAdd = append(toAdd, cand)
			}

			if len(toAdd) == 0 {
				return nil, false, false
			}

			merged := make([]store.TaskNote, 0, len(existing.Notes)+len(toAdd))
			merged = append(merged, existing.Notes...)
			merged = append(merged, toAdd...)
			sort.SliceStable(merged, func(i, j int) bool { return merged[i].Ts < merged[j].Ts })

			blocked := existing.Blocked
			for _, n := range toAdd {
				if n.Blocked {
					blocked = true
				}
			}
			updateInfo = &TaskNotesUpdate{
				ID:          existing.ID,
				Title:       existing.Title,
				BeforeNotes: len(existing.Notes),
				AfterNotes:  len(merged),
				AddedNotes:  len(toAdd),
			}
			return merged, blocked, true
		}

		if dryRun {
			existing, err := st.GetTask(id)
			if errors.Is(err, store.ErrNotFound) {
				rep.SkippedMissing++
				continue
			}
			if err != nil {
				return rep, err
			}
			mergeFn(existing)
		} else {
			_, _, err := st.UpdateTaskNotesTx(ctx, id, mergeFn)
			if errors.Is(err, store.ErrNotFound) {
				rep.SkippedMissing++
				continue
			}
			if err != nil {
				return rep, err
			}
		}

		if titleMismatch != nil {
			rep.SkippedTitleMismatch = append(rep.SkippedTitleMismatch, *titleMismatch)
			continue
		}
		if !matched {
			continue
		}
		rep.MatchedTasks++
		if updateInfo == nil {
			rep.Unchanged++
			continue
		}
		rep.TasksUpdated++
		rep.NotesAdded += updateInfo.AddedNotes
		rep.Updated = append(rep.Updated, *updateInfo)
	}

	return rep, nil
}
