import { expect, test } from 'claude-code/testing'
import { acks, events, Feed, setup, start } from './harness.ts'

// A steer enters the running turn: $.prompt.submit({ text, wait: false }).
// The harness stubs prompt.submit at the hook boundary (claude-code/testing
// does not model the engine's queue, nor tell a plugin's wait:false submit
// from its default: both reach the hook as wait:false), so each test scripts
// what the engine would do (settle the promise at a tool boundary, at drain,
// or with a drop) and tells a steer from a deliver by its text. That the
// argument is wait:false is pinned by steerSubmitArgs in protocol.test.ts.
const STEER_VERSION = '2.1.340'
const DELIVER_TEXT = 'next task'
const steer = (id: string, text: string) => ({ id, op: 'steer', text })
const deliver = (id: string, text: string) => ({ id, op: 'deliver', text })
const complete = ($: any, turnId: string, isAborted = false) =>
  $.turn.complete({ turnId, answer: 'x', durationMs: 5, isAborted, reason: isAborted ? 'aborted' : 'answer' })
const starts = (h: ReturnType<typeof setup>) => events(h).filter((r) => r.name === 'turn.start')
const completes = (h: ReturnType<typeof setup>) => events(h).filter((r) => r.name === 'turn.complete')

function answerSteps(on: any) {
  on('turn.step', async function* (_$: any, e: any) {
    return { turnId: e.turnId, index: e.index, answer: '', toolUses: [], stopReason: 'end_turn', usage: null }
  })
}

async function step($: any, turnId: string, index: number) {
  for await (const _ of $.turn.step({ turnId, index, model: 'claude-opus-5-5', messageCount: 1 })) {
    // drain
  }
}

// An engine whose steer submit stays pending until the test settles it.
function pendingSteers() {
  const settlers: Array<{ resolve: (v: unknown) => void; reject: (e: unknown) => void }> = []
  return {
    submit: (e: any) => {
      if (e.text === DELIVER_TEXT) return { text: e.text }
      return new Promise((resolve, reject) => settlers.push({ resolve, reject }))
    },
    settlers,
  }
}

test('steer: submits wait:false and acks before the promise settles', async ($, on) => {
  const feed = new Feed()
  const eng = pendingSteers()
  const h = setup(on, { feeds: [feed], version: STEER_VERSION, submit: eng.submit })
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  feed.line(steer('s1', 'also say BANANA'))
  await h.settle()
  expect(h.submits).toHaveLength(1)
  expect(h.submits[0]).toMatchObject({ text: 'also say BANANA', wait: false, origin: { kind: 'plugin' } })
  expect(eng.settlers).toHaveLength(1) // the promise is still pending
  expect(acks(h)).toEqual([{ type: 'ack', id: 's1', ok: true }])
})

test('steer: folded at turn.step is listed in turn.complete folded', async ($, on) => {
  const feed = new Feed()
  const eng = pendingSteers()
  const h = setup(on, { feeds: [feed], version: STEER_VERSION, submit: eng.submit })
  answerSteps(on)
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  await step($, 't1', 0)
  feed.line(steer('s1', 'also say BANANA'))
  await h.settle()
  await step($, 't1', 1) // the steer enters the turn at this step
  eng.settlers[0]!.resolve({ text: 'also say BANANA' })
  await complete($, 't1')
  await h.settle()
  expect(completes(h)[0]).toMatchObject({ turn_id: 't1', folded: ['s1'] })
  expect(starts(h).map((r) => r.command_id)).toEqual([undefined]) // no turn of its own
})

test('steer: a turn that folded nothing reports no folded key', async ($, on) => {
  const h = setup(on, { version: STEER_VERSION })
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  await complete($, 't1')
  await h.settle()
  expect(completes(h)[0]).not.toHaveProperty('folded')
})

test('steer: drained turn.start carries its command_id', async ($, on) => {
  const feed = new Feed()
  const eng = pendingSteers()
  const h = setup(on, { feeds: [feed], version: STEER_VERSION, submit: eng.submit })
  await start($, h)
  await $.turn.start({ text: 'essay', turnId: 't1' })
  feed.line(steer('s1', 'end with KUMQUAT'))
  await h.settle()
  await complete($, 't1') // ends before any tool boundary: the steer was not folded
  eng.settlers[0]!.resolve({ text: 'end with KUMQUAT' })
  await $.turn.start({ text: 'end with KUMQUAT', turnId: 't2' })
  await complete($, 't2')
  await h.settle()
  expect(starts(h).map((r) => [r.turn_id, r.command_id, r.origin])).toEqual([
    ['t1', undefined, undefined],
    ['t2', 's1', 'plugin'],
  ])
  expect(completes(h)[0]).not.toHaveProperty('folded')
})

test('steer: drop after ack sends steer.drop', async ($, on) => {
  const feed = new Feed()
  const eng = pendingSteers()
  const h = setup(on, { feeds: [feed], version: STEER_VERSION, submit: eng.submit })
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  feed.line(steer('s1', 'also say BANANA'))
  await h.settle()
  eng.settlers[0]!.resolve({ drop: 'the prompt was removed from the queue before it ran' })
  await h.settle()
  expect(acks(h)).toEqual([{ type: 'ack', id: 's1', ok: true }])
  expect(events(h).filter((r) => r.name === 'steer.drop')).toEqual([
    {
      type: 'event',
      name: 'steer.drop',
      event_id: 'steer.drop:s1',
      command_id: 's1',
      message: 'the prompt was removed from the queue before it ran',
    },
  ])
  // A dropped steer is forgotten: it must not claim the next turn.
  await complete($, 't1', true)
  await $.turn.start({ text: 'next', turnId: 't2' })
  await h.settle()
  expect(starts(h)[1]).not.toHaveProperty('command_id')
})

test('steer: rejection after ack sends steer.drop with the error', async ($, on) => {
  const feed = new Feed()
  const eng = pendingSteers()
  const h = setup(on, { feeds: [feed], version: STEER_VERSION, submit: eng.submit })
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  feed.line(steer('s1', 'x'))
  await h.settle()
  eng.settlers[0]!.reject(new Error('session closed'))
  await h.settle()
  expect(acks(h)[0]).toMatchObject({ ok: true })
  // The harness cannot model a rejecting engine (a throwing hook is skipped and
  // the call fails with the harness's own error), so only that one is reported.
  const drop = events(h).find((r) => r.name === 'steer.drop')
  expect(drop).toMatchObject({ command_id: 's1' })
  expect(String(drop!.message).length).toBeGreaterThan(0)
})

test('steer: rejected wait:false acks unsupported', async ($, on) => {
  const feed = new Feed()
  const h = setup(on, {
    feeds: [feed],
    version: STEER_VERSION,
    submit: (e) => {
      if (e.text !== DELIVER_TEXT) throw new Error('unknown option: wait')
      return { text: e.text }
    },
  })
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  feed.line(steer('s1', 'x'))
  await h.settle()
  expect(acks(h)).toHaveLength(1)
  expect(acks(h)[0]).toMatchObject({ id: 's1', ok: false })
  expect(String(acks(h)[0]!.error)).toMatch(/^unsupported: /)
  expect(events(h).filter((r) => r.name === 'steer.drop')).toEqual([])
})

test('steer: a claude older than the verified version is refused as unsupported without submitting', async ($, on) => {
  const feed = new Feed()
  const h = setup(on, { feeds: [feed], version: '2.1.339' })
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  feed.line(steer('s1', 'x'))
  await h.settle()
  expect(h.submits).toEqual([])
  expect(acks(h)[0]).toMatchObject({ id: 's1', ok: false })
  expect(String(acks(h)[0]!.error)).toMatch(/^unsupported: .*2\.1\.340/)
})

test('steer: does not wait behind a queued deliver', async ($, on) => {
  const feed = new Feed()
  let releaseDeliver: (() => void) | null = null
  const h = setup(on, {
    feeds: [feed],
    version: STEER_VERSION,
    submit: async (e) => {
      if (e.text !== DELIVER_TEXT) return new Promise(() => {})
      await new Promise<void>((r) => (releaseDeliver = r)) // a deliver waits for idle
      return { text: e.text }
    },
  })
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  feed.line(deliver('d1', DELIVER_TEXT))
  await h.settle()
  feed.line(steer('s1', 'also say BANANA'))
  await h.settle()
  expect(acks(h)).toEqual([{ type: 'ack', id: 's1', ok: true }]) // d1 is still waiting
  await complete($, 't1')
  releaseDeliver!()
  await h.settle()
  expect(acks(h).map((a) => a.id)).toEqual(['s1', 'd1'])
})

test('steer: a repeated steer id is re-acked without submitting again', async ($, on) => {
  const feed = new Feed()
  const eng = pendingSteers()
  const h = setup(on, { feeds: [feed], version: STEER_VERSION, submit: eng.submit })
  await start($, h)
  await $.turn.start({ text: 'work', turnId: 't1' })
  feed.line(steer('s1', 'x'))
  await h.settle()
  feed.line(steer('s1', 'x'))
  await h.settle()
  expect(h.submits).toHaveLength(1)
  expect(acks(h)).toEqual([
    { type: 'ack', id: 's1', ok: true },
    { type: 'ack', id: 's1', ok: true },
  ])
})
