// Replays one recorded pi event log (argv[3], JSONL of {"ev": <event>, ...})
// against leo's pi extension (argv[2], a copy saved as .mjs) with a fake
// `pi` API and a fake fetch, then prints what the extension did:
// {posts: [{url, headers, body}], commands: [<bash command after tool_call
// handlers>]}. HARNESS_FAIL_FIRST=n makes the first n fetches throw.
import { pathToFileURL } from "node:url"
import { readFileSync } from "node:fs"

const [extPath, eventsPath] = process.argv.slice(2)
const posts = []
let failFirst = Number(process.env.HARNESS_FAIL_FIRST ?? "0")

globalThis.fetch = async (url, init) => {
  posts.push({ url: String(url), headers: init.headers, body: JSON.parse(init.body) })
  if (failFirst > 0) {
    failFirst--
    throw new Error("daemon down")
  }
  return { ok: true, status: 200 }
}

const handlers = {}
const pi = {
  on(name, fn) {
    ;(handlers[name] ??= []).push(fn)
    return () => {}
  },
}
const mod = await import(pathToFileURL(extPath).href)
await mod.default(pi)

let sessionId = ""
const ctx = { sessionManager: { getSessionId: () => sessionId } }

// A recorded {"ev":"_model", model, has, live} line sets the model and the
// auth answers pi's model registry gives: has for hasConfiguredAuth(model),
// live for getApiKeyAndHeaders(model) ({ok, hasKey, hasHeaders} or {ok:false,
// error}). Fixtures without one leave ctx.model unset.
const setModel = ({ model, has, live }) => {
  ctx.model = model
  ctx.modelRegistry = {
    hasConfiguredAuth: () => has,
    getApiKeyAndHeaders: async () =>
      live.ok ? { ok: true, ...(live.hasKey ? { apiKey: "k" } : {}), ...(live.hasHeaders ? { headers: { h: "v" } } : {}) } : live,
  }
}
const commands = []

// toEvent rebuilds the event object pi would pass from a recorded line.
const toEvent = (line) => {
  const { ev, ...rest } = line
  if (ev === "message_end") {
    const content = rest.text ? [{ type: "text", text: rest.text }] : []
    return { type: ev, message: { role: rest.role, content, stopReason: rest.stopReason, errorMessage: rest.errorMessage, usage: rest.usage } }
  }
  if (ev === "turn_end") return { type: ev, turnIndex: rest.turnIndex, outcome: rest.outcome, message: { stopReason: rest.stopReason } }
  if (ev === "tool_call") return { type: ev, toolCallId: rest.toolCallId ?? "call_x", toolName: rest.toolName, input: { ...rest.input } }
  return { type: ev, ...rest }
}

const lines = readFileSync(eventsPath, "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l))
for (const line of lines) {
  if (line.ev === "session_start") sessionId = line.id
  if (line.ev === "_model") {
    setModel(line)
    continue
  }
  const event = toEvent(line)
  for (const fn of handlers[line.ev] ?? []) await fn(event, ctx)
  if (line.ev === "tool_call" && event.toolName === "bash") commands.push(event.input.command)
}
process.stdout.write(JSON.stringify({ posts, commands }))
