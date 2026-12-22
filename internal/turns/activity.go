package turns

import (
	"context"
	"time"
)

// This file tracks who works in which work tree, for a turn's shared flag. It
// is fed by every agent's hooks, whether or not that agent has snapshots.

// rootOf is the work tree holding dir, "" when there is none.
func (s *Service) rootOf(ctx context.Context, dir string) string {
	s.mu.Lock()
	root, ok := s.roots[dir]
	s.mu.Unlock()
	if ok {
		return root
	}
	root, err := toplevel(ctx, s.Runner, dir)
	if err != nil {
		return "" // not cached: the directory may become a repository
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roots[dir] = root
	return root
}

// markWorking notes that agent started working in root, which every other
// turn open there shares.
func (s *Service) markWorking(agent, root string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.working, agent)
	if root == "" {
		return
	}
	s.working[agent] = root
	s.shareOthersLocked(agent, root)
}

// markIdle notes that agent stopped working. One not known to have been
// working started before this daemon did, or without a hook: it has shared
// the open turns all the same.
func (s *Service) markIdle(agent, root string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.working[agent]; !known && root != "" {
		s.shareOthersLocked(agent, root)
	}
	delete(s.working, agent)
}

func (s *Service) shareOthersLocked(agent, root string) {
	for name, st := range s.agents {
		if name != agent && st.open != nil && st.open.root == root {
			st.open.shared = true
		}
	}
}

// othersWorkingLocked reports whether an agent other than this one is working
// in root.
func (s *Service) othersWorkingLocked(agent, root string) bool {
	for name, at := range s.working {
		if name != agent && at == root {
			return true
		}
	}
	return false
}

// dispatchWorked reports whether a dispatch worked in root between from and
// to.
func (s *Service) dispatchWorked(ctx context.Context, root string, from, to time.Time) bool {
	if s.Dispatches == nil {
		return false
	}
	for _, w := range s.Dispatches.Work() {
		if w.From.After(to) || (!w.To.IsZero() && w.To.Before(from)) {
			continue
		}
		if s.rootOf(ctx, w.Cwd) == root {
			return true
		}
	}
	return false
}
