package web

import (
	"github.com/blackpaw-studio/leo/internal/consult"
	"github.com/blackpaw-studio/leo/internal/turns"
)

// DispatchWork is when each dispatch that shares its caller's workspace was
// working, for the shared flag of the turns beside it.
func (s *Server) DispatchWork() []turns.Work {
	if s.consults == nil {
		return nil
	}
	return dispatchWork(s.consults.RunRecords())
}

func dispatchWork(records []consult.Record) []turns.Work {
	var work []turns.Work
	for _, rec := range records {
		if rec.Isolation == "worktree" || rec.Cwd == "" || rec.Status == consult.StatusQueued {
			continue
		}
		if len(rec.Turns) == 0 {
			work = append(work, turns.Work{Cwd: rec.Cwd, From: rec.StartedAt, To: rec.EndedAt})
			continue
		}
		for _, turn := range rec.Turns {
			if turn.Queued || turn.Steer { // not sent yet, or part of another turn
				continue
			}
			w := turns.Work{Cwd: rec.Cwd, From: turn.StartedAt, To: turn.EndedAt}
			if w.To.IsZero() {
				w.To = rec.EndedAt // zero as well while the run goes on
			}
			work = append(work, w)
		}
	}
	return work
}
