// leo-turns: leo's pi extension, loaded with -e into every interactive pi
// launch leo makes. It is plain JavaScript in a .ts file, so pi (and node, in
// leo's tests) loads it without a type-stripping step.
//
// - In a leo dispatch (LEO_DISPATCH_ID + LEO_WEB_PORT) it reports turn
//   boundaries to the daemon as the Claude-shaped hook payloads `leo dispatch
//   report` sends for claude and codex, POSTed to /api/dispatch/<id>/report.
// - With LEO_PI_SESSION_FILE set it records the session id there at session
//   start, for leo's session-id discovery.
// - It keeps TMUX and TMUX_PANE out of the agent's bash commands: leo's panes
//   live in leo's tmux server, so a bare `tmux kill-server` would kill it.
import { randomBytes } from "node:crypto"
import { mkdirSync, renameSync, writeFileSync } from "node:fs"
import { dirname } from "node:path"

// Bounds that keep a down daemon from stalling pi: turn events get three
// tries within about ten seconds, tool events one quick try.
const turnAttempts = 3
const turnTimeoutMs = 3000
const toolTimeoutMs = 1500

// notLoggedIn closes a dispatch turn pi will never start for want of
// credentials. It matches the Go side's pi.ErrNotLoggedIn.
const notLoggedIn = "pi is not logged in: run `pi` and /login"

export default function leoTurns(pi) {
  pi.on("tool_call", async (event) => {
    if (event.toolName !== "bash" || typeof event.input?.command !== "string") return
    if (!process.env.TMUX && !process.env.TMUX_PANE) return
    event.input.command = "unset TMUX TMUX_PANE; " + event.input.command
  })

  const sessionFile = process.env.LEO_PI_SESSION_FILE
  const recordSession = (id) => {
    if (!sessionFile || !id) return
    try {
      mkdirSync(dirname(sessionFile), { recursive: true, mode: 0o700 })
      const tmp = `${sessionFile}.${process.pid}.tmp`
      writeFileSync(tmp, id + "\n", { mode: 0o600 })
      renameSync(tmp, sessionFile)
    } catch {}
  }

  const report = dispatchReporter()
  const sessionId = (ctx) => ctx?.sessionManager?.getSessionId?.() ?? ""

  pi.on("session_start", async (event, ctx) => {
    const id = sessionId(ctx)
    recordSession(id)
    await report.turn({ hook_event_name: "SessionStart", session_id: id, source: event.reason })
  })

  // The turn leo is tracking: its last assistant text, the last provider
  // error, and how its last model turn ended. pi retries a failed request on
  // its own, so only the outcome at settle time counts.
  let lastText = ""
  let lastError = ""
  let lastOutcome = ""

  pi.on("input", async (event, ctx) => {
    // Input typed while the agent runs steers that run (one settle covers
    // both), so only idle input opens a turn.
    if (event.streamingBehavior) return { action: "continue" }
    lastText = ""
    lastError = ""
    lastOutcome = ""
    const id = sessionId(ctx)
    await report.turn({ hook_event_name: "UserPromptSubmit", session_id: id, prompt: event.text })
    // pi checks credentials after the input handlers and, finding none,
    // prints an error and goes idle without starting a turn (1.7.0): no
    // event would close this one.
    if (report.active && (await lacksCredentials(ctx))) {
      await report.turn({ hook_event_name: "Stop", session_id: id, last_assistant_message: notLoggedIn, error: notLoggedIn })
    }
    return { action: "continue" }
  })

  pi.on("message_end", async (event) => {
    const message = event.message
    if (message?.role !== "assistant") return
    if (message.stopReason === "error") {
      lastError = message.errorMessage || "unknown error"
      return
    }
    lastText = textOf(message)
  })

  pi.on("turn_end", async (event) => {
    lastOutcome = event.outcome ?? ""
  })

  pi.on("tool_execution_start", async (event, ctx) => {
    if (event.parentToolCallId) return
    await report.tool({ hook_event_name: "PreToolUse", session_id: sessionId(ctx), tool_name: event.toolName, tool_use_id: event.toolCallId })
  })

  pi.on("tool_execution_end", async (event, ctx) => {
    if (event.parentToolCallId) return
    const name = event.isError ? "PostToolUseFailure" : "PostToolUse"
    await report.tool({ hook_event_name: name, session_id: sessionId(ctx), tool_name: event.toolName, tool_use_id: event.toolCallId })
  })

  pi.on("agent_settled", async (event, ctx) => {
    const id = sessionId(ctx)
    if (event.aborted) return report.turn({ hook_event_name: "Interrupt", session_id: id })
    const payload = { hook_event_name: "Stop", session_id: id, last_assistant_message: lastText }
    if (lastOutcome === "error") {
      // leo's dispatch turns close on Stop (there is no StopFailure there)
      // and deliver only last_assistant_message, so the failure leads it;
      // any partial reply follows.
      payload.error = lastError || "unknown error"
      const failure = "pi turn failed: " + payload.error
      payload.last_assistant_message = lastText ? failure + "\n\n" + lastText : failure
    }
    await report.turn(payload)
  })

  pi.on("session_shutdown", async (event, ctx) => {
    if (event.reason !== "quit") return
    await report.turn({ hook_event_name: "SessionEnd", session_id: sessionId(ctx), reason: "quit" })
  })
}

// lacksCredentials mirrors pi's own gate: its cached auth snapshot misses the
// model's provider and resolving auth live yields no key and no headers
// (pi's request path then throws "No API key found for …"). Anything it
// cannot tell counts as having credentials, leaving the turn to pi.
async function lacksCredentials(ctx) {
  const model = ctx?.model
  const registry = ctx?.modelRegistry
  if (!model || typeof registry?.hasConfiguredAuth !== "function" || typeof registry.getApiKeyAndHeaders !== "function") return false
  try {
    if (registry.hasConfiguredAuth(model)) return false
    const auth = await registry.getApiKeyAndHeaders(model)
    if (!auth) return false
    if (!auth.ok) return typeof auth.error === "string" && auth.error.startsWith("No API key found for")
    return !auth.apiKey && !auth.headers
  } catch {
    return false
  }
}

// textOf joins an assistant message's text parts.
function textOf(message) {
  const content = message?.content
  if (typeof content === "string") return content
  if (!Array.isArray(content)) return ""
  return content
    .filter((part) => part?.type === "text" && typeof part.text === "string")
    .map((part) => part.text)
    .join("")
}

// dispatchReporter posts hook payloads for a leo dispatch, or does nothing
// outside one. Each report carries one event id across its retries, so the
// daemon drops a duplicate that did land. Failures are swallowed: a daemon
// that is down must never surface as an error inside pi.
function dispatchReporter() {
  const id = process.env.LEO_DISPATCH_ID
  const port = process.env.LEO_WEB_PORT ?? ""
  if (!id || !/^[0-9]+$/.test(port)) return { active: false, turn: async () => {}, tool: async () => {} }

  const url = `http://127.0.0.1:${port}/api/dispatch/${encodeURIComponent(id)}/report`
  const headers = { "Content-Type": "application/json" }
  if (process.env.LEO_API_TOKEN) headers.Authorization = `Bearer ${process.env.LEO_API_TOKEN}`

  const post = async (payload, attempts, timeoutMs) => {
    const body = JSON.stringify({ event_id: randomBytes(16).toString("hex"), payload })
    for (let attempt = 0; attempt < attempts; attempt++) {
      try {
        const res = await fetch(url, { method: "POST", headers, body, signal: AbortSignal.timeout(timeoutMs) })
        if (res.ok) return
      } catch {}
      if (attempt < attempts - 1) await new Promise((resolve) => setTimeout(resolve, (attempt + 1) * 200))
    }
  }

  return {
    active: true,
    turn: (payload) => post(payload, turnAttempts, turnTimeoutMs),
    tool: (payload) => post(payload, 1, toolTimeoutMs),
  }
}
