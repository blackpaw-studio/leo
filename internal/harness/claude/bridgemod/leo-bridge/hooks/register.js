// leo-bridge: runs inside Claude Code. It streams commands from the leo daemon
// (`leo bridge --agent <key> --launch <launch>`, one JSON command per stdout
// line), executes them in order, and reports acks and turn events back via
// `leo bridge report --agent <key> --launch <launch>` with the JSON report on
// stdin. It never decides policy. <key> is $LEO_BRIDGE_AGENT, the name leo
// routes by; <launch> is $LEO_BRIDGE_LAUNCH, the token leo minted for this
// claude process, so the daemon can refuse a process that is no longer the
// key's current one.
//
// Mods API rules this file follows: every `$.ns.method` call is spelled in
// full, event names are string literals, and `$` is only passed to top-level
// functions of this file. Module state resets on hot reload.

import {
  ACKED_KEY_PREFIX,
  ackedFromStore,
  ackReport,
  ACTIVITY_MIN_INTERVAL_MS,
  appendAcked,
  BACKOFF_INITIAL_MS,
  BACKOFF_RESET_AFTER_MS,
  capField,
  describeExit,
  DISPATCH_KEY_PREFIX,
  errorText,
  eventId,
  eventReport,
  forkConsultAnswer,
  helloReport,
  inflightIds,
  isAckedEntryStale,
  isFinalSessionEnd,
  nextBackoff,
  parseCommand,
  REPORT_RETRY_DELAYS_MS,
  reportText,
  splitLines,
  REJECTED_REPORT_EXIT_CODE,
  STEER_MIN_VERSION,
  steerSubmitArgs,
  supportsSteer,
  STALE_LAUNCH_EXIT_CODE,
  questionSummary,
  toolActivity,
  touchedEntry,
  turnTokens,
  usageReport,
  withAcked,
  withInflight,
} from './protocol.js'
import {
  AGENT_DENY_TEXT,
  cancelRequest,
  FALLBACK_DISPATCH_FAILED,
  FALLBACK_NO_STATE,
  FALLBACK_STREAM_DOWN,
  isAgentHidden,
  isFailedCall,
  isPolicyRefusal,
  bandChrome,
  bandHeader,
  isRunning,
  lingerEnd,
  parseStateLine,
  rosterRows,
  shownDispatches,
  STATE_WAIT_MS,
  statusLine,
  trackTerminal,
} from './roster.js'

const REPORT_TIMEOUT_MS = 15_000
const SESSION_END_WAIT_MS = 1000
const COMPACT_ATTEMPTS = 5
// How long a failed compact waits before its next try: briefly while the
// mod knows no turn runs, else until the running turn ends (bounded, in
// case the failure was something else).
const COMPACT_RETRY_MS = 250
const COMPACT_TURN_WAIT_MS = 60_000
const ROSTER_TICK_MS = 1000
const TOAST_MS = 5000
const GUARD_FAILED = 'delegation guard failed, allowing: '

// Ops whose engine call queues the work: the engine runs it even if this
// module is hot-reloaded before the call returns.
const HANDED_OFF_OPS = ['deliver', 'clear', 'steer']

// Ops that run at once, off the in-order command chain: an interrupt must
// reach a turn that queued commands wait behind, and a steer is meant for the
// turn running now, not the one after the queue.
const UNCHAINED_OPS = ['interrupt', 'steer']

// How many microtask yields a steer's submit gets to reject before it is
// acked: an engine that refuses wait:false does so at the call, though a
// rejection can take many promise hops to arrive. Microtasks only: a timer
// would leave the ack waiting on a clock the mod does not own.
const STEER_REJECT_TICKS = 2000

// Bridge identity, read from the environment at session.start; null = disabled.
let config = null
let isStarted = false
// Set once the daemon refuses this launch for good (a successor holds the
// key, or no daemon adopted this session): the mod neither reconnects nor
// reports until a reload resets it.
let isDormant = false

// The main loop's running turn id, or null when idle, and who waits for the
// turn to end. isTurnKnown is false until this module sees a turn start or
// end: a module loaded by a hot reload mid-turn cannot tell that turn runs.
let runningTurn = null
let isTurnKnown = false
let idleWaiters = []

// The effort last reported (see the turn.step hook), so only a change is sent.
let reportedEffort = null

// Whether a deliver's $.prompt.submit is in flight (it resolves once its
// turn starts), and the interrupts waiting for the turn it starts.
let isSubmitting = false
let turnStartWaiters = []

// The submits whose turn has not started yet, in the order they were made
// (the order the engine runs them in). A deliver of this mod is { stamp }: the
// command id and origin its turn is reported under. The engine raises no
// prompt.submit hook for the plugin's own $.prompt.submit (verified on
// 2.1.294), so every submit the hook does see is somebody else's: { origin,
// queuedOver }, the kind of origin it came from and, for a prompt typed over
// a running turn, that turn's id until the prompt enters the session at the
// turn's next step (folded: no turn of its own) or the turn completes (it
// runs as a turn of its own, next). Each entry has an id that survives the
// entry being replaced, so what made it can forget it. See takeTurnOwner.
// A steer is an entry like a deliver's ({ stamp, queuedOver, steer }): queued
// over the running turn until that turn's next step folds it in, or the turn
// completes and releases it to run as the next turn.
let pendingSubmits = []
let lastSubmitId = 0
const MAX_OBSERVED_SUBMITS = 32

// The steer command ids folded into each turn at one of its steps, kept
// until that turn's complete reports them.
let foldedSteers = []

// Serial chains: reports keep per-process order; commands run one at a time;
// store entry rewrites never interleave (an interrupt settles off the
// command chain).
let reportChain = Promise.resolve()
let commandChain = Promise.resolve()
let storeChain = Promise.resolve()

// Ids queued or executing (guards redelivery while in flight) and the
// persisted list of ids already acked ok (null until loaded from $.store).
let pendingIds = new Set()
let ackedIds = null

// One log line per failure streak, so a down daemon doesn't flood the transcript.
let isStreamFailing = false
let isReportFailing = false

// The session id the last hello carried (null until the first hello).
let helloSessionId = null

// The daemon's latest state snapshot and when it arrived, or null before
// the first; why delegation is not enforced (a FALLBACK_* reason) or null;
// the status line last set; the redraw ticker.
let roster = null
let stateChain = Promise.resolve()
let fallback = null
// Bumped when a stream opens and when it ends: a snapshot clears the
// fallback only while the stream it came from is still the one up.
let streamEpoch = 0
let shownStatus = undefined
let ticker = null
// When each terminal dispatch was first seen terminal; null until the first
// snapshot after a (re)load.
let terminalSeen = null

// Observe state: the home directory tool summaries abbreviate; the main
// loop's running tool calls, oldest first ({ activity }); the activity
// waiting to be sent (latest wins), whether a send is scheduled, and when
// and what was last sent; the attention kind awaiting the person, or null.
let home = ''
let mainCalls = []
let pendingActivity = null
let isActivityScheduled = false
let activitySentAt = -Infinity
let activitySentBody = null
let activityChain = Promise.resolve()
let attention = null

function isBridging() {
  return config !== null && !isDormant
}

function ackedKey() {
  return ACKED_KEY_PREFIX + config.agent
}

// launch names this claude process (leo sets it per launch): the daemon
// takes a stream or report only from the key's current launch, and what an
// earlier load of the mod handed the engine is this process's only while
// it matches. Null (bridge disabled) unless all three are set.
async function readConfig($) {
  const bin = await $.env.get('LEO_BRIDGE_BIN')
  const agent = await $.env.get('LEO_BRIDGE_AGENT')
  const launch = await $.env.get('LEO_BRIDGE_LAUNCH')
  if (!bin || !agent || !launch) return null
  return { bin, agent, launch }
}

// `leo bridge` argv naming this process's key and launch; sub is a
// subcommand ('report') or none for the stream.
function bridgeArgv(...sub) {
  return [config.bin, 'bridge', ...sub, '--agent', config.agent, '--launch', config.launch]
}

// ---- reports -------------------------------------------------------------

// Sends one report, retrying with backoff while the daemon does not take it
// (down, restarting). Retrying is safe — acks are idempotent and events are
// state, not counters — and it happens inside the report chain, so later
// reports wait behind it and per-process order holds. The JSON goes on stdin:
// a prompt or answer can be far larger than argv allows.
async function sendReport($, report) {
  const argv = bridgeArgv('report')
  const body = JSON.stringify(report)
  for (let attempt = 0; ; attempt++) {
    const { why, isRejected } = await attemptReport($, argv, body)
    if (why === null) {
      isReportFailing = false
      return
    }
    if (isRejected) {
      // Refused for good: retrying would only hold up the reports behind it.
      $.ui.log('report rejected, dropped: ' + why)
      return
    }
    if (attempt >= REPORT_RETRY_DELAYS_MS.length) {
      reportFailed($, why)
      return
    }
    await $.clock.sleep(REPORT_RETRY_DELAYS_MS[attempt])
  }
}

// One report attempt: null on success, else why it failed.
async function tryReport($, argv, body) {
  return (await attemptReport($, argv, body)).why
}

// One report attempt: why is null on success, else why it failed;
// isRejected when the daemon refused the report for good.
async function attemptReport($, argv, body) {
  try {
    const result = await $.process.run(argv, { timeoutMs: REPORT_TIMEOUT_MS, stdin: body })
    if (result.exitCode === 0) return { why: null, isRejected: false }
    const why = 'exit ' + result.exitCode + ': ' + result.stderr.trim()
    return { why, isRejected: result.exitCode === REJECTED_REPORT_EXIT_CODE }
  } catch (err) {
    return { why: errorText(err), isRejected: false }
  }
}

function reportFailed($, why) {
  if (isReportFailing) return
  isReportFailing = true
  $.ui.log('report failed: ' + why)
}

// Queues a report behind earlier ones. `build` may be async (e.g. reads usage);
// the returned promise settles once this report has been sent or has failed.
function enqueueReport($, build) {
  const sent = reportChain.then(() => buildAndSend($, build))
  reportChain = sent
  return sent
}

async function buildAndSend($, build) {
  try {
    const report = await build()
    if (report !== null) await sendReport($, report)
  } catch (err) {
    reportFailed($, errorText(err))
  }
}

// The turn id a report names its turn by; undefined when the engine gave none.
function turnIdField(turnId) {
  return typeof turnId === 'string' && turnId !== '' ? turnId : undefined
}

// Only keys with a value: a report never carries an explicit undefined.
function defined(fields) {
  return Object.fromEntries(Object.entries(fields).filter(([, v]) => v !== undefined))
}

// The host's session usage with the /context summary breakdown; a host that
// cannot produce the summary still has the plain usage.
async function readSessionUsage($) {
  try {
    return await $.session.usage({ breakdown: 'summary' })
  } catch {
    return await $.session.usage()
  }
}

// The final assistant message is what a dispatch returns as its result.
// Usage is a nice-to-have: a turn.complete without it still ends the turn
// in the daemon, which a lost turn.complete would leave stuck busy.
// tokens is the turn's own usage (TurnUsage) as the engine reported it;
// pending is the background work its Stop hook left in flight, if any.
async function turnCompleteReport($, e, tokens, folded) {
  const fields = {
    event_id: eventId('turn.complete', e.turnId),
    turn_id: turnIdField(e.turnId),
    folded: folded.length > 0 ? folded : undefined,
    message: reportText(e.answer),
    reason: e.isAborted === true ? 'aborted' : undefined,
    tokens: turnTokens(tokens),
  }
  try {
    // The summary breakdown is an estimate from the host's own /context
    // accounting: no token-count API calls.
    const [usage, model] = await Promise.all([
      readSessionUsage($),
      // The model id is a nice-to-have within a nice-to-have.
      $.session.model().catch(() => undefined),
    ])
    return eventReport('turn.complete', defined({ ...fields, usage: usageReport(usage, model) }))
  } catch (err) {
    $.ui.log('reading session usage failed: ' + errorText(err))
    return eventReport('turn.complete', defined(fields))
  }
}

async function sendHello($) {
  const sessionId = await $.session.id()
  const version = await $.session.version()
  helloSessionId = sessionId
  // The daemon's observed effort dies with its launch state: say it again.
  reportedEffort = null
  return helloReport(sessionId, version.version, isTurnKnown ? runningTurn !== null : undefined)
}

// Re-says hello when the session id moved since the last one (a /clear or
// resume keeps the process but starts a new session); null sends nothing.
async function helloIfSessionChanged($) {
  if (helloSessionId === null) return null
  const sessionId = await $.session.id()
  if (sessionId === helloSessionId) return null
  return sendHello($)
}

// ---- turn state ----------------------------------------------------------

function markRunning(turnId) {
  runningTurn = turnId
  isTurnKnown = true
  settleTurnStartWaiters(turnId)
}

function markIdle() {
  runningTurn = null
  isTurnKnown = true
  const waiters = idleWaiters
  idleWaiters = []
  waiters.forEach((resolve) => resolve())
}

function waitForIdle() {
  if (runningTurn === null) return Promise.resolve()
  return nextTurnEnd()
}

// Resolves at the next main-loop turn.complete, whatever the mod knows now.
function nextTurnEnd() {
  return new Promise((resolve) => {
    idleWaiters = [...idleWaiters, resolve]
  })
}

// Resolves with the id of the next main-loop turn to start, or null if the
// submit in flight settles without starting one.
function nextTurnStart() {
  return new Promise((resolve) => {
    turnStartWaiters = [...turnStartWaiters, resolve]
  })
}

function settleTurnStartWaiters(turnId) {
  const waiters = turnStartWaiters
  turnStartWaiters = []
  waiters.forEach((resolve) => resolve(turnId))
}

// Notes a deliver until its turn starts; the returned function forgets it
// (its turn started, or it was dropped or failed).
function trackSubmit(stamp) {
  const id = ++lastSubmitId
  pendingSubmits = [...pendingSubmits, { id, stamp }]
  return () => forgetSubmit(id)
}

function forgetSubmit(id) {
  pendingSubmits = pendingSubmits.filter((p) => p.id !== id)
}

// Everything pending belongs to the session that ends or starts (a /clear, a
// resume): none of it has a turn to come in the next. That includes a deliver
// in flight, cancelled here: its submit settling later forgets an entry that
// is already gone, and its turn, should it still run, goes unstamped for the
// daemon's armed-binding fallback to place.
function forgetAllSubmits() {
  pendingSubmits = []
  foldedSteers = []
}

// An origin kind the daemon accepts as a report's origin, or undefined.
function originKind(origin) {
  const kind = origin?.kind
  return typeof kind === 'string' && /^[A-Za-z0-9._-]{1,32}$/.test(kind) ? kind : undefined
}

// Notes a submit someone else made; the engine raises prompt.submit before
// that submit's turn.start. The oldest are dropped past the cap: nothing
// starts a turn for every submit (a refusal below the hook, say).
function noteObservedSubmit(e) {
  const entry = { id: ++lastSubmitId, origin: originKind(e.origin), queuedOver: turnIdField(e.turnId) }
  const observed = pendingSubmits.filter((p) => p.stamp === undefined)
  const dropped = observed.length >= MAX_OBSERVED_SUBMITS ? observed[0] : undefined
  pendingSubmits = [...pendingSubmits.filter((p) => p !== dropped), entry]
  return entry.id
}

// The turn a step begins is the one prompts typed over it enter: they have
// folded into it and start no turn of their own.
function foldQueuedInto(turnId) {
  const steers = pendingSubmits.filter((p) => p.steer === true && p.queuedOver !== undefined && p.queuedOver === turnId)
  if (steers.length > 0) {
    foldedSteers = [...foldedSteers, ...steers.map((p) => ({ turnId, commandId: p.stamp.commandId }))]
  }
  pendingSubmits = pendingSubmits.filter((p) => p.queuedOver === undefined || p.queuedOver !== turnId)
}

// The steer ids that folded into turnId, taken (and forgotten) for its
// turn.complete report.
function takeFoldedSteers(turnId) {
  const mine = foldedSteers.filter((f) => f.turnId === turnId)
  foldedSteers = foldedSteers.filter((f) => f.turnId !== turnId)
  return mine.map((f) => f.commandId)
}

// Prompts typed over a turn that completed without folding them run next, as
// turns of their own.
function releaseQueuedAfter(turnId) {
  pendingSubmits = pendingSubmits.map((p) => (p.queuedOver !== undefined && p.queuedOver === turnId ? { ...p, queuedOver: undefined } : p))
}

// The submit this turn.start is the turn of: the oldest one that is ready to
// run (not typed over a turn still running), or undefined for a turn nothing
// submitted (a continuation). The engine runs submits in the order they were
// made, so the order alone says whose a turn is, whatever words it carries:
// a deliver's stamp is its own, and a person's or a wake's origin is theirs.
// An unobserved turn while a deliver waits is the deliver's, since the
// deliver is the only submit the hook never sees.
function takeTurnOwner() {
  const owner = pendingSubmits.find((p) => p.queuedOver === undefined)
  if (owner) forgetSubmit(owner.id)
  return owner
}

// ---- commands ------------------------------------------------------------

async function loadAcked($) {
  if (ackedIds !== null) return ackedIds
  try {
    const stored = ackedFromStore(await $.store.get(ackedKey()))
    // A concurrent remember may have set it while we awaited; keep the newer.
    if (ackedIds === null) ackedIds = stored
  } catch (err) {
    $.ui.log('reading acked ids failed: ' + errorText(err))
    if (ackedIds === null) ackedIds = []
  }
  return ackedIds
}

// Rewrites this key's store entry with change(entry as stored, now), one
// rewrite at a time. Every write reads the entry first, so a late write from
// a module a hot reload replaced changes only what it means to.
function updateEntry($, change) {
  const written = storeChain.then(() => rewriteEntry($, change))
  storeChain = written
  return written
}

async function rewriteEntry($, change) {
  try {
    const key = ackedKey()
    const now = await $.clock.now()
    await $.store.set(key, change(await $.store.get(key), now))
  } catch (err) {
    $.ui.log('saving acked ids failed: ' + errorText(err))
  }
}

// Records, before its engine call, that command id is being handed to the
// engine by this launch.
async function markHandedOff($, id) {
  await updateEntry($, (entry, now) => withInflight(entry, config.launch, id, true, now))
}

// Restamps this process's entry: it is alive, whatever another's prune
// makes of its age.
function touchEntry($) {
  return updateEntry($, touchedEntry)
}

// Whether an earlier load of the mod in this process handed command id to
// the engine and never settled it: a hot reload caught it in flight.
async function wasHandedOff($, id) {
  try {
    return inflightIds(await $.store.get(ackedKey()), config.launch).includes(id)
  } catch (err) {
    $.ui.log('reading acked ids failed: ' + errorText(err))
    return false
  }
}

// Records how command settled in one write: acked if ok, and no longer in
// flight. One write, so a reload never finds it neither acked nor in flight.
async function settleCommand($, command, ok) {
  const isHandedOff = HANDED_OFF_OPS.includes(command.op)
  if (ok) ackedIds = appendAcked(ackedIds ?? [], command.id)
  if (!ok && !isHandedOff) return
  await updateEntry($, (entry, now) => {
    const acked = ok ? withAcked(entry, command.id, now) : entry
    return isHandedOff ? withInflight(acked, config.launch, command.id, false, now) : acked
  })
}

// Deletes other processes' acked entries left unwritten past
// ACKED_MAX_AGE_MS. This process's own entry stays, however old: it is in
// use.
async function pruneAcked($) {
  try {
    const now = await $.clock.now()
    const own = ackedKey()
    const keys = (await $.store.keys()).filter((key) => key.startsWith(ACKED_KEY_PREFIX) && key !== own)
    for (const key of keys) {
      if (isAckedEntryStale(await $.store.get(key), now)) await $.store.delete(key)
    }
  } catch (err) {
    $.ui.log('pruning acked ids failed: ' + errorText(err))
  }
}

// A dispatch's claude never comes back once its session ends for good, so
// its acked entry goes with it; an agent's is kept for its next resume. The
// delete waits its turn on the store chain, so a rewrite still landing (the
// last turn's restamp) cannot bring the entry back.
function forgetDispatchAcked($, reason) {
  if (!config.agent.startsWith(DISPATCH_KEY_PREFIX) || !isFinalSessionEnd(reason)) return Promise.resolve()
  const deleted = storeChain.then(() => deleteEntry($))
  storeChain = deleted
  return deleted
}

async function deleteEntry($) {
  try {
    await $.store.delete(ackedKey())
  } catch (err) {
    $.ui.log('deleting acked ids failed: ' + errorText(err))
  }
}

async function runDeliver($, command) {
  const args = command.asUser ? { text: command.text, asUser: true } : { text: command.text }
  await markHandedOff($, command.id)
  isSubmitting = true
  const untrack = trackSubmit({ commandId: command.id, origin: 'plugin' })
  try {
    const result = await $.prompt.submit(args)
    if (result && typeof result.drop === 'string') {
      settleTurnStartWaiters(null)
      return { ok: false, error: result.drop }
    }
    return { ok: true }
  } catch (err) {
    settleTurnStartWaiters(null)
    throw err
  } finally {
    untrack()
    isSubmitting = false
  }
}

// A steer enters the running turn: $.prompt.submit({ wait: false }) lets the
// prompt in after the tool calls under way, where a deliver's submit waits for
// idle. The command acks once the submit has been *called*: its promise
// settles only when the prompt enters the session, which can be the end of a
// tool call (minutes) away, so that settling is not the ack. A call the
// engine refuses at once (a claude without wait:false) acks as unsupported;
// one that fails or is dropped after the ack is reported as steer.drop. The
// entry stays tracked after a normal settle: a drained steer's submit
// resolves just before its turn.start, which must still find the stamp (the
// fold or that turn.start takes it).
async function runSteer($, command) {
  const version = (await $.session.version()).version
  if (!supportsSteer(version)) {
    return { ok: false, error: `unsupported: steering needs Claude Code ${STEER_MIN_VERSION} or newer (running ${version})` }
  }
  await markHandedOff($, command.id)
  const id = ++lastSubmitId
  pendingSubmits = [
    ...pendingSubmits,
    { id, stamp: { commandId: command.id, origin: 'plugin' }, queuedOver: turnIdField(runningTurn), steer: true },
  ]
  let outcome = null
  let isAcked = false
  const settle = (next) => {
    outcome = next
    if (next.why !== null) forgetSubmit(id)
    // Past the ack, a failure can only be reported as an event.
    if (next.why !== null && isAcked) reportSteerDrop($, command, next.why)
  }
  try {
    Promise.resolve($.prompt.submit(steerSubmitArgs(command.text))).then(
      (result) => settle({ why: result && typeof result.drop === 'string' ? result.drop : null, isRejected: false }),
      (err) => settle({ why: errorText(err), isRejected: true }),
    )
  } catch (err) {
    forgetSubmit(id)
    return { ok: false, error: 'unsupported: ' + errorText(err) }
  }
  for (let tick = 0; tick < STEER_REJECT_TICKS && outcome === null; tick++) await Promise.resolve()
  if (outcome !== null && outcome.why !== null) {
    return { ok: false, error: outcome.isRejected ? 'unsupported: ' + outcome.why : outcome.why }
  }
  isAcked = true
  return { ok: true }
}

// Tells the daemon an acked steer's submit was dropped or failed.
function reportSteerDrop($, command, why) {
  if (!isBridging()) return
  const fields = { event_id: eventId('steer.drop', command.id), command_id: command.id, message: reportText(why) }
  enqueueReport($, () => eventReport('steer.drop', defined(fields)))
}

async function runCompact($, command) {
  const args = command.instructions === undefined ? undefined : { instructions: command.instructions }
  let lastError = null
  for (let attempt = 0; attempt < COMPACT_ATTEMPTS; attempt++) {
    await waitForIdle()
    try {
      // The engine skips the caller's own session.compact hook, so this
      // compaction's phases are reported here.
      const result = await observeCompact($, 'manual', () => $.session.compact(args))
      if (result && typeof result.skip === 'string') return { ok: false, error: result.skip }
      return { ok: true }
    } catch (err) {
      lastError = err
      await waitBeforeCompactRetry($)
    }
  }
  return { ok: false, error: errorText(lastError) }
}

// compact rejects while a turn runs. One may have started between the idle
// check and the call (a just-delivered prompt), or be running unseen (this
// module was loaded by a hot reload mid-turn): either way the retry waits
// for that turn to end, not a fixed beat.
async function waitBeforeCompactRetry($) {
  const isIdle = isTurnKnown && runningTurn === null
  await Promise.race([nextTurnEnd(), $.clock.sleep(isIdle ? COMPACT_RETRY_MS : COMPACT_TURN_WAIT_MS)])
}

// A clear took only if the session it ran in ended: the id moves on. A hook
// may answer /clear in its place, and then nothing was cleared.
async function runClear($, command) {
  // Verified live on v2.1.289: a mod's command.run reaches the built-in
  // /clear (context wiped, session.end reason 'clear', the pump survives).
  await waitForIdle()
  const before = await $.session.id()
  await markHandedOff($, command.id)
  const result = await $.command.run({ command: 'clear', args: '' })
  if ((await $.session.id()) !== before) return { ok: true }
  const said = result && typeof result.text === 'string' ? result.text.trim() : ''
  return { ok: false, error: '/clear left the session as it was' + (said ? ': ' + said : '') }
}

// An interrupt aborts the running turn. One that lands while a submit is in
// flight with no turn running yet aborts the turn that submit starts, once
// it starts (or acks if the submit is dropped and starts none).
async function runInterrupt($) {
  const turnId = runningTurn ?? (isSubmitting ? await nextTurnStart() : null)
  if (turnId === null) return { ok: true }
  try {
    await $.turn.abort({ turnId })
    return { ok: true }
  } catch (err) {
    // The turn may have ended on its own between our read and the abort.
    if (runningTurn !== turnId) return { ok: true }
    return { ok: false, error: errorText(err) }
  }
}

async function execute($, command) {
  try {
    if (command.op === 'deliver') return await runDeliver($, command)
    if (command.op === 'compact') return await runCompact($, command)
    if (command.op === 'clear') return await runClear($, command)
    if (command.op === 'interrupt') return await runInterrupt($)
    if (command.op === 'steer') return await runSteer($, command)
    return { ok: false, error: 'unknown op: ' + command.op }
  } catch (err) {
    return { ok: false, error: errorText(err) }
  }
}

async function handleCommand($, command) {
  const acked = await loadAcked($)
  if (acked.includes(command.id)) {
    enqueueReport($, () => ackReport(command.id, true))
    return
  }
  if (HANDED_OFF_OPS.includes(command.op) && (await wasHandedOff($, command.id))) {
    // The engine still holds it and runs it: running it again would run it
    // twice. It counts as accepted now.
    await settleCommand($, command, true)
    enqueueReport($, () => ackReport(command.id, true))
    return
  }
  const result = await execute($, command)
  await settleCommand($, command, result.ok)
  enqueueReport($, () => ackReport(command.id, result.ok, result.error))
}

// deliver/compact/clear run strictly in order on commandChain; interrupt and
// steer run at once (see UNCHAINED_OPS).
function enqueueCommand($, command) {
  if (pendingIds.has(command.id)) return
  pendingIds = new Set([...pendingIds, command.id])
  const run = () => handleCommand($, command)
  const started = UNCHAINED_OPS.includes(command.op) ? run() : commandChain.then(run)
  const finished = started
    .catch((err) => $.ui.log('command ' + command.id + ' failed: ' + errorText(err)))
    .then(() => {
      pendingIds = new Set([...pendingIds].filter((id) => id !== command.id))
    })
  if (!UNCHAINED_OPS.includes(command.op)) commandChain = finished
}

function receiveLine($, line, epoch) {
  const state = parseStateLine(line)
  if (state !== null) {
    stateChain = stateChain.then(() => applyState($, state, epoch))
    return
  }
  const parsed = parseCommand(line)
  if (parsed.kind === 'garbage') {
    $.ui.log('skipped a bad command line: ' + parsed.error)
    return
  }
  if (parsed.kind === 'invalid') {
    if (pendingIds.has(parsed.id)) return
    enqueueReport($, () => ackReport(parsed.id, false, parsed.error))
    return
  }
  enqueueCommand($, parsed.command)
}

// ---- the stream pump -----------------------------------------------------

// Resolves with why the stream ended, and whether the daemon refused this
// launch for good.
async function runStream($) {
  const argv = bridgeArgv()
  const epoch = ++streamEpoch
  const stream = $.process.spawn({ argv })
  await enqueueReport($, () => sendHello($))
  let carry = ''
  let stderr = ''
  for await (const chunk of stream) {
    if (chunk.stream !== 'stdout') {
      stderr = (stderr + chunk.text).slice(-2000)
      continue
    }
    const split = splitLines(carry, chunk.text)
    carry = split.carry
    split.lines.forEach((line) => receiveLine($, line, epoch))
  }
  // A partial last line is dropped: the daemon redelivers anything unacked.
  const result = await stream.result
  return { why: describeExit(result, stderr), isStale: result?.code === STALE_LAUNCH_EXIT_CODE }
}

function streamEnded($, why) {
  if (isStreamFailing) return
  isStreamFailing = true
  $.ui.log('bridge stream ended' + (why ? ': ' + why : '') + '; reconnecting')
}

async function pump($) {
  let backoff = BACKOFF_INITIAL_MS
  for (;;) {
    const startedAt = await $.clock.now()
    let why = ''
    try {
      const ended = await runStream($)
      if (ended.isStale) return goDormant($)
      why = ended.why
    } catch (err) {
      why = errorText(err)
    }
    const lived = (await $.clock.now()) - startedAt
    if (lived > BACKOFF_RESET_AFTER_MS) isStreamFailing = false
    streamEnded($, why)
    streamDown($)
    const plan = nextBackoff(backoff, lived)
    await $.clock.sleep(plan.waitMs)
    backoff = plan.next
  }
}

function goDormant($) {
  isDormant = true
  streamDown($)
  $.ui.log('this claude is no longer ' + config.agent + "'s current leo launch; the bridge stays off until the mod reloads")
}

// ---- delegation and roster -----------------------------------------------

function streamDown($) {
  streamEpoch++
  setFallback($, FALLBACK_STREAM_DOWN)
}

// A snapshot replaces the last whole, and clears any fallback: leo answers.
// One applied after its stream ended (it waited behind an earlier one) is
// still the latest word on the roster, but says nothing of leo being up.
async function applyState($, state, epoch) {
  try {
    const now = await $.clock.now()
    roster = { state, receivedAt: now }
    terminalSeen = trackTerminal(terminalSeen, state.dispatches, now)
    if (epoch === streamEpoch) fallback = null
    refreshRoster($, now)
  } catch (err) {
    $.ui.log('applying leo state failed: ' + errorText(err))
  }
}

function setFallback($, why) {
  fallback = why
  refreshStatus($)
}

function clearDispatchFallback($) {
  if (fallback === FALLBACK_DISPATCH_FAILED) setFallback($, null)
}

function noStateYet($) {
  if (roster === null && fallback === null) setFallback($, FALLBACK_NO_STATE)
}

function refreshStatus($) {
  const text = statusLine(roster === null ? null : roster.state, fallback)
  if (text === shownStatus) return
  shownStatus = text
  $.ui.status(text)
}

// Redraws the band now, and every second while a dispatch runs (its
// elapsed time counts between snapshots) or an ended one lingers (it
// leaves the band when its time is up).
function refreshRoster($, now) {
  refreshStatus($)
  $.ui.invalidate('ui.render')
  if (isBandTicking(now)) {
    if (ticker === null) ticker = $.clock.every(ROSTER_TICK_MS, () => rosterTick($))
  } else stopTicker()
}

async function rosterTick($) {
  $.ui.invalidate('ui.render')
  if (!isBandTicking(await $.clock.now())) stopTicker()
}

function isBandTicking(now) {
  return roster !== null && (isRunning(roster.state.dispatches) || now < lingerEnd(terminalSeen))
}

function stopTicker() {
  if (ticker === null) return
  ticker.cancel()
  ticker = null
}

function isFallback() {
  return fallback !== null
}

function bandDispatches(now) {
  return roster === null ? [] : shownDispatches(roster.state.dispatches, terminalSeen, now)
}

// A gap and a dim header set the band apart from the spinner above it, then
// one row per dispatch, Cancel beside the live ones. Rows come first: a band
// too short for all of it drops the gap, then the header.
function drawRoster($, e, dispatches, now) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const rows = rosterRows(dispatches, roster.receivedAt, now).map((row) => {
    const parts = row.segments.map((s) => (s.color || s.dimColor ? h(Text, { color: s.color, dimColor: s.dimColor }, s.text) : s.text))
    const text = h(Text, { wrap: 'truncate-end' }, ...parts)
    if (!row.isLive) return h(Box, { flexDirection: 'row' }, text)
    const d = dispatches.find((x) => x.id === row.id)
    const cancel = h(Button, { key: 'cancel-' + d.id, label: 'Cancel', onPress: () => cancelDispatch($, d) })
    return h(Box, { flexDirection: 'row', columnGap: 2 }, text, cancel)
  })
  const chrome = bandChrome(rows.length, e.props.maxRows)
  const gap = chrome.hasGap ? [h(Text, null, ' ')] : []
  const header = chrome.hasHeader ? [h(Text, { dimColor: true, wrap: 'truncate-end' }, bandHeader(e.props.bodyColumns))] : []
  return h(Box, { flexDirection: 'column' }, ...gap, ...header, ...rows)
}

// One try, not the retrying report chain: the person is waiting on it.
async function cancelDispatch($, d) {
  const label = d.name || d.role || d.id
  const why = isBridging() ? await tryReport($, bridgeArgv('report'), JSON.stringify(cancelRequest(d.id))) : 'leo bridge is off'
  $.ui.toast(why === null ? 'leo: canceling ' + label : 'leo: cancel failed for ' + label + ': ' + why, { timeoutMs: TOAST_MS })
}

// The delegation guards fail open, on purpose: a broken guard lets the
// call through, as leo being down does, instead of blocking every native
// agent. next is replay-safe here: a guard that had called it gets that
// answer back, nothing beneath running twice. A re-entry ran no guard and
// may make no $ calls, so it passes without a log.
function guardFailed($, e, next) {
  if (next.error.kind !== 're-entry') $.ui.log(GUARD_FAILED + (next.error.message ?? next.error.kind))
  return next(e)
}

// ---- fork consult --------------------------------------------------------

// Asks the session's own model the consult's prompt over this conversation
// (same model, no tools, the transcript served from the prompt cache).
async function forkConsult($, e) {
  const prompt = typeof e.prompt === 'string' ? e.prompt : ''
  if (prompt.trim() === '') return { deny: 'fork consult needs a prompt' }
  try {
    const [fork, model] = await Promise.all([$.model.fork({ prompt }), $.session.model()])
    return forkConsultAnswer(fork, model)
  } catch (err) {
    return { deny: 'fork consult failed: ' + errorText(err) }
  }
}

// ---- observe reports -----------------------------------------------------

// What the main loop is doing: its most recently started tool call still
// running, or nothing.
function currentActivity() {
  const last = mainCalls[mainCalls.length - 1]
  return last === undefined ? {} : last.activity
}

// Activity is latest-wins: the report waiting to be sent is replaced, at
// most one goes out per ACTIVITY_MIN_INTERVAL_MS, and a failed one is not
// retried (the next change says more than a stale retry would).
function reportActivity($) {
  if (!isBridging()) return
  pendingActivity = currentActivity()
  if (isActivityScheduled) return
  isActivityScheduled = true
  activityChain = activityChain.then(() => flushActivity($))
}

async function flushActivity($) {
  try {
    const wait = activitySentAt + ACTIVITY_MIN_INTERVAL_MS - (await $.clock.now())
    if (wait > 0) await $.clock.sleep(wait)
    isActivityScheduled = false
    const body = JSON.stringify(eventReport('activity', pendingActivity))
    pendingActivity = null
    if (body === activitySentBody) return
    activitySentAt = await $.clock.now()
    activitySentBody = body
    const why = await tryReport($, bridgeArgv('report'), body)
    if (why === null) return
    activitySentBody = null
    reportFailed($, why)
  } catch (err) {
    isActivityScheduled = false
    reportFailed($, errorText(err))
  }
}

// Observing fails open, as the delegation guards do: a broken observe
// hook passes the event on rather than blocking a tool call or compaction.
function observeFailed($, e, next) {
  if (next.error.kind !== 're-entry') $.ui.log('observe hook failed: ' + (next.error.message ?? next.error.kind))
  return next(e)
}

// fields: { kind, tool?, summary? }.
function raiseAttention($, fields) {
  if (!isBridging()) return
  attention = fields.kind
  enqueueReport($, () => eventReport('attention', { state: 'needs_input', ...fields }))
}

function clearAttention($) {
  if (attention === null || !isBridging()) return
  attention = null
  enqueueReport($, () => eventReport('attention', { state: 'cleared' }))
}

function reportCompact($, phase, trigger, error) {
  enqueueReport($, () => eventReport('compact', defined({ phase, trigger, error: capField(error) })))
}

// Runs a compaction, reporting it started and how it ended: a skip (a
// hook's veto) or a throw is a failure.
async function observeCompact($, trigger, run) {
  reportCompact($, 'started', trigger)
  try {
    const result = await run()
    if (result && typeof result.skip === 'string') reportCompact($, 'failed', trigger, result.skip)
    else reportCompact($, 'completed', trigger)
    return result
  } catch (err) {
    reportCompact($, 'failed', trigger, errorText(err))
    throw err
  }
}

// ---- hooks ---------------------------------------------------------------

async function onSessionStart($) {
  if (isStarted) return
  isStarted = true
  config = await readConfig($)
  if (config === null) {
    $.ui.log('LEO_BRIDGE_BIN, LEO_BRIDGE_AGENT or LEO_BRIDGE_LAUNCH is unset; bridge disabled')
    return
  }
  home = (await $.env.get('HOME')) ?? ''
  touchEntry($)
  $.clock.after(0, () => pruneAcked($))
  $.clock.after(0, () => pump($))
  $.clock.after(STATE_WAIT_MS, () => noStateYet($))
}

export function register(on) {
  on('session.start', async ($, e, next) => {
    forgetAllSubmits()
    await onSessionStart($)
    return next(e)
  })

  // Watches the prompts others submit (the plugin's own raise no hook here),
  // to tell whose turn each turn.start is.
  on('prompt.submit', async ($, e, next) => {
    const id = noteObservedSubmit(e)
    try {
      const result = await next(e)
      if (result && typeof result.drop === 'string') forgetSubmit(id)
      return result
    } catch (err) {
      forgetSubmit(id)
      throw err
    }
  }).catch(observeFailed)

  on('turn.start', async ($, e, next) => {
    // Defensive: per the v2.1.289 typings only the main loop raises
    // turn.start, but a subagent's must never pass for the main loop's.
    if (e.agentId) return next(e)
    markRunning(e.turnId)
    const owner = takeTurnOwner()
    if (isBridging()) {
      enqueueReport($, () => helloIfSessionChanged($))
      const fields = {
        event_id: eventId('turn.start', e.turnId),
        turn_id: turnIdField(e.turnId),
        prompt: reportText(e.text),
        command_id: owner?.stamp?.commandId,
        origin: owner?.stamp?.origin ?? owner?.origin,
      }
      enqueueReport($, () => eventReport('turn.start', defined(fields)))
    }
    return next(e)
  })

  on('turn.complete', async ($, e, next) => {
    if (e.agentId) return next(e)
    markIdle()
    const folded = takeFoldedSteers(e.turnId)
    releaseQueuedAfter(e.turnId)
    if (!isBridging()) return next(e)
    clearAttention($)
    // The report is queued now, so it keeps its place among this process's
    // reports, and is built once next(e) says what the turn cost.
    let settleUsage = () => {}
    const settled = new Promise((resolve) => {
      settleUsage = (usage) => {
        resolve(usage)
      }
    })
    enqueueReport($, async () => {
      return turnCompleteReport($, e, await settled, folded)
    })
    touchEntry($)
    try {
      const result = await next(e)
      settleUsage(result?.usage ?? e.usage)
      return result
    } catch (err) {
      settleUsage(e.usage)
      throw err
    }
  })

  // The effort each main-loop step asks for, reported when it changes.
  on('turn.step', async function* ($, e, next) {
    if (!e.agentId) foldQueuedInto(e.turnId)
    if (!e.agentId && isBridging() && typeof e.effort === 'string' && e.effort !== reportedEffort) {
      reportedEffort = e.effort
      const level = e.effort
      enqueueReport($, () => eventReport('effort', { level }))
    }
    return yield* next(e)
  })

  // A fork consult is answered here, in the session, and never reaches the
  // leo daemon (whose handler refuses one): see forkConsult.
  on('tool.call', { tool: 'mcp__leo__leo_consult' }, async ($, e, next) => {
    if (e.fork !== true) return next(e)
    if (e.agentId) return { deny: 'fork consult is only available on the main conversation; use leo_consult with a template here' }
    return forkConsult($, e)
  })

  on('session.end', async ($, e, next) => {
    forgetAllSubmits()
    // A dormant process leaves the acked entry alone: a successor under the
    // same key may be using it.
    if (isBridging()) {
      // session.end hooks share a 1.5 s budget: wait briefly, then move on.
      const fields = { event_id: eventId('session.end', e.sessionId), reason: e.reason }
      const sent = enqueueReport($, () => eventReport('session.end', defined(fields)))
      const forgotten = forgetDispatchAcked($, e.reason)
      await Promise.race([Promise.all([sent, forgotten]), $.clock.sleep(SESSION_END_WAIT_MS)])
    }
    return next(e)
  })

  on('agent.offer', async ($, e, next) => {
    if (isAgentHidden(roster?.state, isFallback(), e.agent, false)) return { isOffered: false }
    return next(e)
  }).catch(guardFailed)

  on('tool.call', { tool: 'Agent' }, async ($, e, next) => {
    if (isAgentHidden(roster?.state, isFallback(), e.subagent_type ?? '', true)) return { deny: AGENT_DENY_TEXT }
    return next(e)
  }).catch(guardFailed)

  // LEO_DISPATCH_TOOL, spelled out: a matcher takes literals.
  on('tool.call', { tool: 'mcp__leo__leo_dispatch' }, async ($, e, next) => {
    const result = await next(e)
    // A policy refusal is the daemon answering, not leo being unavailable:
    // it leaves native-agent enforcement as it was.
    if (isPolicyRefusal(result)) return result
    if (isFailedCall(result)) setFallback($, FALLBACK_DISPATCH_FAILED)
    else clearDispatchFallback($)
    return result
  }).catch(guardFailed)

  // Main-loop tool activity, and an AskUserQuestion awaiting the person.
  // Registered after the delegation guards so their .catch, not this one's,
  // answers a guard that throws.
  on('tool.call', async ($, e, next) => {
    if (e.agentId || !isBridging()) return next(e)
    const call = { activity: toolActivity(e.tool, e, home) }
    const isQuestion = e.tool === 'AskUserQuestion'
    mainCalls = [...mainCalls, call]
    reportActivity($)
    if (isQuestion) raiseAttention($, defined({ kind: 'question', tool: e.tool, summary: questionSummary(e.questions) }))
    try {
      return await next(e)
    } finally {
      mainCalls = mainCalls.filter((c) => c !== call)
      reportActivity($)
      if (isQuestion) clearAttention($)
    }
  }).catch(observeFailed)

  on('ui.render', { component: 'AbovePrompt' }, async ($, e, next) => {
    if (e.props.hasSurvey) return next(e)
    const now = await $.clock.now()
    const dispatches = bandDispatches(now)
    if (dispatches.length === 0) return next(e)
    return drawRoster($, e, dispatches, now)
  })
}
