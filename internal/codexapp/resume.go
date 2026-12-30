package codexapp

import "context"

// ResumeThread loads thread into the server, subscribing caller to it, with
// model in place of its saved one. As with `codex resume --model`, the saved
// reasoning effort goes too, for the server's. It has no effect on a thread
// that is already loaded.
func ResumeThread(ctx context.Context, caller Caller, thread, model string) error {
	return caller.Call(ctx, "thread/resume",
		map[string]any{"threadId": thread, "excludeTurns": true, "model": model}, nil)
}
