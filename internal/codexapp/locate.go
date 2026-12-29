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
// threads. An error means the search could not be completed, which says
// nothing about the message. (false, nil) means every thread it could be in
// was searched: the one Send gave it to, or, if this Session did not send it,
// every loaded one.
//
// The search takes at most 5 s once the session has settled.
func (s *Session) Locate(ctx context.Context, id string) (bool, error) {
	mode, err := s.Settled(ctx)
	if err != nil {
		return false, err
	}
	if mode == ModeDirect {
		return false, errNoAppServer
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	return s.locate(ctx, id)
}

func (s *Session) locate(ctx context.Context, id string) (found bool, err error) {
	ctx, cancel := s.within(ctx, lookupTimeout)
	defer cancel()
	for attempt := range lookupAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false, fmt.Errorf("codexapp: locate %s: %w", id, context.Cause(ctx))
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
	s.mu.Lock()
	sentTo := s.sent.thread(id)
	s.mu.Unlock()
	threads, listRefusal, err := s.candidates(ctx, conn, sentTo)
	if err != nil {
		return false, err
	}
	// unsearched is why a thread the message could be in was not looked at.
	// Sent from here, it can only be where it was sent; otherwise anywhere.
	var unsearched error
	if sentTo == "" {
		unsearched = listRefusal
	}
	if len(threads) == 0 {
		unsearched = errors.New("codexapp: locate: no thread to search")
	}
	for _, thread := range threads {
		found, err := searchThread(ctx, conn, thread, id)
		var refused *RPCError
		switch {
		case found:
			return true, nil
		case err == nil:
		case !errors.As(err, &refused):
			return false, err
		case sentTo == "" || thread == sentTo: // such as a thread with no turns yet
			unsearched = err
		}
	}
	return false, unsearched
}

// candidates are the threads the message could be in, likeliest first: the one
// it was sent to, the one on screen, then every loaded one. listRefusal is set
// when the server would not list those.
func (s *Session) candidates(ctx context.Context, conn *Conn, sentTo string) (threads []string, listRefusal, err error) {
	var loaded struct {
		Data []string `json:"data"`
	}
	var refused *RPCError
	if err := conn.Call(ctx, "thread/loaded/list", nil, &loaded); errors.As(err, &refused) {
		listRefusal = err
	} else if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{"": true}
	for _, thread := range append([]string{sentTo, s.Current().Thread}, loaded.Data...) {
		if !seen[thread] {
			seen[thread] = true
			threads = append(threads, thread)
		}
	}
	return threads, listRefusal, nil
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
			if entry.Item.Type == ItemUserMessage && entry.Item.ClientID == id {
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
