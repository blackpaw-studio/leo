package codexapp

import "maps"

// Which thread is on screen is worked out from notifications alone:
// thread/loaded/list cannot say. This file is the pure part; Tracker feeds it.
//
// One gap is inherent: after /resume to an older thread codex says nothing
// until that thread's next turn.

const statusActive = "active"

// ThreadStatus is a thread's runtime status. Type is "notLoaded", "idle",
// "systemError" or "active"; ActiveFlags accompany "active".
type ThreadStatus struct {
	Type        string   `json:"type"`
	ActiveFlags []string `json:"activeFlags,omitempty"`
}

// Thread is what leo reads of a codex thread.
type Thread struct {
	ID             string       `json:"id"`
	ParentThreadID string       `json:"parentThreadId,omitempty"` // set for subagents
	Ephemeral      bool         `json:"ephemeral"`
	Preview        string       `json:"preview"` // empty until a first message
	Status         ThreadStatus `json:"status"`
}

// Current is the thread on screen. Used means it has had a turn: only then
// does it have a rollout that can be resumed.
type Current struct {
	Thread string
	Used   bool
}

type threadState struct {
	ignored bool // ephemeral or a subagent: never on screen
	active  bool
	used    bool
}

// Follower is the immutable state of the current-thread rules: a non-ephemeral,
// parentless thread takes over when it starts, or when it goes from not-active
// to active.
type Follower struct {
	current string
	threads map[string]threadState
}

// NewFollower starts from what is already known, or from the zero Current.
func NewFollower(seed Current) Follower {
	f := Follower{threads: map[string]threadState{}}
	if seed.Thread == "" {
		return f
	}
	f.current = seed.Thread
	f.threads[seed.Thread] = threadState{used: seed.Used}
	return f
}

// Current is the thread to send to.
func (f Follower) Current() Current {
	return Current{Thread: f.current, Used: f.threads[f.current].used}
}

// Started applies thread/started.
func (f Follower) Started(t Thread) Follower {
	state := f.observe(t)
	return f.with(t.ID, state, !state.ignored)
}

// StatusChanged applies thread/status/changed. unknown means the thread has
// never been described and turned active: read it and pass it to Classified.
// The state is then unchanged.
func (f Follower) StatusChanged(id string, status ThreadStatus) (next Follower, unknown bool) {
	state, known := f.threads[id]
	active := status.Type == statusActive
	if !known {
		return f, active
	}
	if state.ignored {
		return f, false
	}
	took := active && !state.active
	state.active = active
	state.used = state.used || active
	return f.with(id, state, took), false
}

// Classified applies the thread/read of a thread StatusChanged reported as
// unknown: it has just turned active, so it takes over unless it is ignored.
func (f Follower) Classified(t Thread) Follower {
	state := f.observe(t)
	state.used = true
	return f.with(t.ID, state, !state.ignored)
}

// knows reports whether id is a thread that has been described and can be on
// screen.
func (f Follower) knows(id string) bool {
	state, known := f.threads[id]
	return known && !state.ignored
}

// noted records a thread that has just turned active without letting it take
// over: it is older work the caller knows is not on screen.
func (f Follower) noted(t Thread) Follower {
	state := f.observe(t)
	state.active, state.used = true, true
	return f.with(t.ID, state, false)
}

// recorded records a thread found already loaded. It never takes over.
func (f Follower) recorded(t Thread) Follower {
	return f.with(t.ID, f.observe(t), false)
}

// seeded takes c as the current thread if there is none yet.
func (f Follower) seeded(c Current) Follower {
	if f.current != "" || c.Thread == "" {
		return f
	}
	state := f.threads[c.Thread]
	state.used = state.used || c.Used
	return f.with(c.Thread, state, true)
}

// observe merges a thread description into what is known. Used never goes back.
func (f Follower) observe(t Thread) threadState {
	active := t.Status.Type == statusActive
	return threadState{
		ignored: t.Ephemeral || t.ParentThreadID != "",
		active:  active,
		used:    f.threads[t.ID].used || active || t.Preview != "",
	}
}

func (f Follower) with(id string, state threadState, takeOver bool) Follower {
	threads := maps.Clone(f.threads)
	if threads == nil {
		threads = map[string]threadState{}
	}
	threads[id] = state
	current := f.current
	if takeOver {
		current = id
	}
	return Follower{current: current, threads: threads}
}
