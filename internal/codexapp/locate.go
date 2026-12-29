package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	lookupPageSize = 100
	lookupPages    = 20
)

// Locate reports whether the message with id is in one of the server's loaded
// threads. An error means the search could not be done, which says nothing
// about the message.
func (s *Session) Locate(ctx context.Context, id string) (bool, error) {
	mode, err := s.Settled(ctx)
	if err != nil {
		return false, err
	}
	if mode == ModeDirect {
		return false, errors.New("codexapp: locate: the agent runs without an app-server")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	return s.locate(ctx, id)
}

func (s *Session) locate(ctx context.Context, id string) (found bool, err error) {
	for attempt := range lookupAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false, fmt.Errorf("codexapp: locate %s: %w", id, ctx.Err())
			case <-s.deps.After(lookupRetry):
			}
		}
		if found, err = s.lookup(ctx, id); found {
			return true, nil
		}
	}
	return false, err
}

// lookup searches once, over the live connection or a fresh one.
func (s *Session) lookup(ctx context.Context, id string) (bool, error) {
	var conn *Conn
	if lk := s.currentLink(); lk != nil && lk.conn.Err() == nil {
		conn = lk.conn
	} else {
		dialed, err := Dial(ctx, s.launch.Socket())
		if err != nil {
			return false, err
		}
		defer func() { _ = dialed.Close() }()
		conn = dialed
	}
	threads, err := s.candidates(ctx, conn, id)
	if err != nil {
		return false, err
	}
	searched := false
	failure := errors.New("codexapp: locate: no thread to search")
	for _, thread := range threads {
		found, err := searchThread(ctx, conn, thread, id)
		var refused *RPCError
		switch {
		case found:
			return true, nil
		case err == nil:
			searched = true
		case errors.As(err, &refused): // such as a thread with no turns yet
			failure = err
		default:
			return false, err
		}
	}
	if searched {
		return false, nil
	}
	return false, failure
}

// candidates are the threads the message could be in, likeliest first: the one
// it was sent to, the one on screen, then every loaded one.
func (s *Session) candidates(ctx context.Context, conn *Conn, id string) ([]string, error) {
	current := s.Current().Thread
	s.mu.Lock()
	sent := s.sent.thread(id)
	s.mu.Unlock()
	var loaded struct {
		Data []string `json:"data"`
	}
	var refused *RPCError
	if err := conn.Call(ctx, "thread/loaded/list", nil, &loaded); err != nil && !errors.As(err, &refused) {
		return nil, err
	}
	seen := map[string]bool{"": true}
	var out []string
	for _, thread := range append([]string{sent, current}, loaded.Data...) {
		if !seen[thread] {
			seen[thread] = true
			out = append(out, thread)
		}
	}
	return out, nil
}

// searchThread looks for the user message, newest items first.
func searchThread(ctx context.Context, conn Caller, thread, id string) (bool, error) {
	params := map[string]any{"threadId": thread, "limit": lookupPageSize, "sortDirection": "desc"}
	for range lookupPages {
		var page struct {
			Data []struct {
				Item Item `json:"item"`
			} `json:"data"`
			NextCursor json.RawMessage `json:"nextCursor"`
		}
		if err := conn.Call(ctx, "thread/items/list", params, &page); err != nil {
			return false, err
		}
		for _, entry := range page.Data {
			if entry.Item.Type == itemUserMessage && entry.Item.ClientID == id {
				return true, nil
			}
		}
		if len(page.NextCursor) == 0 || string(page.NextCursor) == "null" {
			return false, nil
		}
		params = map[string]any{"threadId": thread, "limit": lookupPageSize, "sortDirection": "desc", "cursor": page.NextCursor}
	}
	return false, fmt.Errorf("codexapp: locate %s: gave up after %d pages of thread %s", id, lookupPages, thread)
}
