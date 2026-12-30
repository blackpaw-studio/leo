package codexapp

import "context"

// ResumeThread loads thread into the server, subscribing caller to it, with
// model in place of its saved one. As with `codex resume --model`, the saved
// reasoning effort goes too, for the server's. It has no effect on a thread
// that is already loaded.
//
// Loading can take long, so only ctx bounds it.
func ResumeThread(ctx context.Context, conn *Conn, thread, model string) error {
	return conn.CallUntil(ctx, "thread/resume",
		map[string]any{"threadId": thread, "excludeTurns": true, "model": model}, nil)
}
