// The band as drawn: Clawd, the sentence, five marks, hover cards and
// the unfolding row on desktop; nothing on the terminal or when switched off.
import { expect } from 'claude-code/testing'

import type { On } from 'claude-code'

import { BAND, HEADLINE, HOME, NOW_MS, START, quality, stub, type World, test } from './world.ts'

/** Sags the session's quality below the floor, so the row's clean-up buttons are called for. */
function sag(w: World): void {
  const key = Object.keys(w.files).find(k => k.includes('quality-cache-sess-1'))!
  w.files[key] = [1, quality(60, 0)]
}

const RED = '#d6453d' // clawd.ts LIGHT.bad

type Finder = { findAll: (q: { type: string; text?: string }) => Promise<{ text: string; props: Record<string, unknown> }[]> }

/** Text elements showing exactly `text` (the kit's string query matches a substring). */
async function exactly(ui: Finder, text: string) {
  return (await ui.findAll({ type: 'Text', text })).filter(t => t.text === text)
}

async function passesOn(mounting: Promise<unknown>): Promise<boolean> {
  try {
    const ui = await mounting as { find: (q: { key: string }) => Promise<unknown> }
    // Newer engines return an empty surface for a pass-on instead of rejecting.
    return (await ui.find({ key: 'band' })) === undefined
  } catch {
    return true
  }
}

// The tree under a found element: nested descriptions are `{ type, props?, children }`, the key inside the props.
type El = { type?: string; key?: string; props?: Record<string, unknown>; children?: unknown[] }
const propsOf = (n: El | undefined): Record<string, unknown> => n?.props ?? {}
const keyOf = (n: El): string => String(n.key ?? propsOf(n).key ?? '')
/** The string children of `n`, joined. */
const textOf = (n: El): string => (n.children ?? []).filter((c): c is string => typeof c === 'string').join('')
const isEl = (c: unknown): c is El => c !== null && typeof c === 'object' && 'type' in c
/** The element children of `n`: a conditional's empty string is not one. */
const kids = (n: El): El[] => (n.children ?? []).filter(isEl)
/** Every element under (and including) `root`, depth first. */
const walkAll = (root: unknown): El[] => (isEl(root) ? [root, ...(root.children ?? []).flatMap(c => walkAll(c))] : [])
const GREEN = '#2f9e55' // band.tsx tonesFor good

/** A quality cache with the model's rates, so the context mark can price the next call. */
function withRates(w: World): void {
  const key = Object.keys(w.files).find(k => k.includes('quality-cache-sess-1'))!
  const q = JSON.parse(w.files[key]![1])
  w.files[key] = [1, JSON.stringify({ ...q, turn_cost: { per_mtok: { input: 3, cache_read: 0.9, cache_write_5m: 3.75, cache_write_1h: 6, output: 15 }, calls_per_min: 0, last_call_ts: 0, avg_output: 2000, post_compact_ctx: 0 } })]
}

test('desktop draws Clawd and five marks; a calm band says nothing else', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })

  const svgs = await ui.findAll({ type: 'Svg' })
  expect(svgs.some(s => String(s.props.alt).startsWith('Clawd: ') && s.props.isInteractive !== true)).toBe(true)
  // Nothing to say: no title, no "All clear.", no sentence row.
  expect(await ui.find({ type: 'Text', text: 'Token Optimizer' })).toBeUndefined()
  expect(await ui.find({ type: 'Text', text: 'All clear.' })).toBeUndefined()
  expect(await ui.find({ key: 'sentence' })).toBeUndefined()

  for (const id of ['quality', 'context', 'cache', 'fiveHour', 'week']) {
    expect(await ui.find({ key: `mark-${id}` }), id).toBeDefined()
    const nodes = walkAll(await ui.find({ key: `mark-${id}` }))
    const image = propsOf(nodes.find(n => n.type === 'Svg' && Number(propsOf(n).width) > 16))
    const quota = id === 'fiveHour' || id === 'week'
    expect(image.width, id).toBe(id === 'quality' ? 42 : quota ? 88 : 96)
    if (id === 'quality') expect(String(image.source)).toContain('stroke-dasharray="66 100"')
    else expect(String(image.source).split('class="tf"').length - 1).toBe(quota ? 1 : 16)
  }
  const limits = await ui.find({ key: 'limits' })
  expect(limits?.props.flexDirection).toBe('column')
  expect(walkAll(limits).map(keyOf).filter(k => String(k).startsWith('mark-'))).toEqual(['mark-fiveHour', 'mark-week'])
  expect(await ui.find({ key: 'next-call' })).toBeUndefined()
  expect((await exactly(ui, '62%')).length).toBeGreaterThan(0)
  expect((await exactly(ui, '88')).length).toBeGreaterThan(0)
  expect((await exactly(ui, '60m')).length).toBeGreaterThan(0)

  // Every Svg names its state.
  for (const svg of svgs) {
    expect(typeof svg.props.alt === 'string' && (svg.props.alt as string).length > 0).toBe(true)
  }
  // Text is ink: nothing grey, nothing italic.
  for (const t of await ui.findAll({ type: 'Text' })) {
    expect(t.props.dimColor).toBeUndefined()
    expect(t.props.italic).toBeUndefined()
  }
})

test('the terminal draws nothing: its own status line is there', async ($, on) => {
  const w = stub(on)
  await $.session.start({ ...START, surface: 'terminal' })
  expect(await passesOn($.ui.mount({ ...BAND, surface: 'terminal' }))).toBe(true)
})

test('a survey holds the band', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  expect(await passesOn($.ui.mount({ ...BAND, props: { ...BAND.props, hasSurvey: true }, surface: 'desktop' }))).toBe(true)
})

test('TOKEN_OPTIMIZER_STATUS_BAR=0 hides the band on desktop', async ($, on) => {
  const w = stub(on, { env: { TOKEN_OPTIMIZER_STATUS_BAR: '0' } })
  await $.session.start(START)
  await w.clock.settle()
  expect(await passesOn($.ui.mount({ ...BAND, surface: 'desktop' }))).toBe(true)
})

test("the arrow under Clawd unfolds the row, points up while open, and folds it again", async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  const arrow = async () => (await ui.find({ key: 'details' }))?.props

  expect((await arrow())?.label).toBe('▾')
  expect(await ui.find({ key: 'row' })).toBeUndefined()

  await ui.press({ key: 'details' })
  expect((await arrow())?.label).toBe('▴')
  expect(await ui.find({ key: 'row' })).toBeDefined()
  expect((await exactly(ui, 'feat/band')).length).toBeGreaterThan(0)
  // Savings live on the title-row pill now; with no headline the row shows no savings line.
  expect(await ui.find({ type: 'Text', text: /^Saved / })).toBeUndefined()

  await ui.press({ key: 'details' })
  expect(await ui.find({ key: 'row' })).toBeUndefined()
  expect((await arrow())?.label).toBe('▾')
})

test('a cold cache draws the token count bold red, and Keep warm nowhere', async ($, on) => {
  const w = stub(on)
  w.status = { ...w.status, requestAgoS: 2 * 3600 }
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })

  const lose = (await exactly(ui, '620k tokens'))[0]
  expect(lose?.props.bold).toBe(true)
  expect(lose?.props.color).toBe(RED)
  // The band holds no button of its own: Clean up first lives in the cache card.
  expect(await ui.find({ key: 'action' })).toBeUndefined()
  expect((await ui.find({ key: 'card-cache-clean-first' }))?.props.label).toBe('Clean up first')
  const labels = (await ui.findAll({ type: 'Button' })).map(b => b.props.label)
  expect(labels.includes('Keep warm')).toBe(false)
  expect((await exactly(ui, 'cold')).length).toBeGreaterThan(0)
})

test('without savings the row shows the reason and every other fact, never a "Saved -- tokens" line', async ($, on) => {
  const w = stub(on)
  w.status = { ...w.status, savings: null, savings_state: 'unavailable', savings_reason: 'Savings database not found.' }
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await ui.press({ key: 'details' })

  // Only the 30-day total: "saved this session" stays off below 1K.
  // No figures to state: the reason stands alone, never a "Saved -- tokens" line.
  expect(await ui.find({ type: 'Text', text: /^Saved / })).toBeUndefined()
  expect((await exactly(ui, 'Savings database not found.')).length).toBeGreaterThan(0)
  expect((await exactly(ui, 'feat/band')).length).toBeGreaterThan(0)
  expect((await exactly(ui, '1h 0m')).length).toBeGreaterThan(0)
  expect(await ui.find({ type: 'Text', text: /12 tools/ })).toBeDefined()
  expect(await ui.find({ type: 'Text', text: /Checkpoint / })).toBeDefined()
})

test("the terminal's dark theme does not darken the desktop: pictures draw light and carry their own dark-mode rule", async ($, on) => {
  const w = stub(on, { theme: 'dark-daltonized' })
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  const svgs = await ui.findAll({ type: 'Svg' })
  const clawd = svgs.find(s => String(s.props.alt).startsWith('Clawd: '))
  expect(String(clawd?.props.source)).toContain('#d97757') // LIGHT.skin
  const quality = svgs.find(s => String(s.props.alt).startsWith('Quality'))
  expect(String(quality?.props.source)).toContain('prefers-color-scheme: dark')
})

test('a healthy session offers no row buttons: nothing is called for', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await ui.press({ key: 'details' })
  for (const id of ['clean', 'fresh', 'warm']) expect(await ui.find({ key: `row-${id}` }), id).toBeUndefined()
})

test('the unfolded row carries every card action that can run now, with no pointer needed', async ($, on) => {
  const w = stub(on)
  sag(w)
  w.status = { ...w.status, requestAgoS: 3600 - 120 } // two minutes of cache left
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  expect(await ui.find({ key: 'row-fresh' })).toBeUndefined()
  await ui.press({ key: 'details' })

  // The band holds no button of its own, so the row offers every one the moment calls for.
  expect(await ui.find({ key: 'action' })).toBeUndefined()
  expect((await ui.find({ key: 'row-clean' }))?.props.label).toBe('Clean up')
  expect((await ui.find({ key: 'row-fresh' }))?.props.label).toBe('Start fresh')
  expect((await ui.find({ key: 'row-warm' }))?.props.label).toBe('Keep warm')

  await ui.press({ key: 'row-fresh' })
  // Armed, the sentence above says what the next click does, and the same buttons ask for it.
  expect(await ui.find({ type: 'Text', text: /Start fresh clears this conversation/ })).toBeDefined()
  expect((await ui.find({ key: 'row-fresh' }))?.props.label).toBe('Click again to clear')
  expect((await ui.find({ key: 'card-quality-fresh' }))?.props.label).toBe('Click again to clear')
  await ui.press({ key: 'row-fresh' })
  await w.clock.settle()
  expect(w.runs.some(r => r.argv.includes('compact-capture'))).toBe(true)
})

test('the row offers Keep warm only while it can run: never on a cold cache', async ($, on) => {
  const w = stub(on)
  sag(w)
  w.status = { ...w.status, requestAgoS: 2 * 3600 }
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await ui.press({ key: 'details' })
  expect(await ui.find({ key: 'row-fresh' })).toBeDefined()
  expect(await ui.find({ key: 'row-warm' })).toBeUndefined()
})

test('a new pose fades in over the old one, which stays beneath until the fade is done', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  const clawds = async () => (await ui.findAll({ type: 'Svg' })).filter(s => String(s.props.alt).startsWith('Clawd: '))
  expect((await clawds()).length).toBe(1)

  await $.turn.start({ text: 'go', turnId: 't1' })
  const both = await clawds()
  expect(both.length).toBe(2)
  expect(String(both[1]!.props.source)).toContain('attributeName="opacity" from="0" to="1"')

  await w.clock.advance(1000)
  await w.clock.settle()
  expect((await clawds()).length).toBe(1)
})

test('watching, pointing at the band pops up no second Clawd: the desktop draws a hidden picture as a floating card (#367)', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await w.clock.advance(5000) // past the wake-up
  await w.clock.settle()
  const looks = (await ui.findAll({ type: 'Svg' })).filter(s => s.props.alt === 'Clawd: watching your pointer')
  expect(looks).toEqual([])
})

test('a compaction the band watched counts at once, before the transcript or Token Optimizer catch up', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await w.clock.settle()
  await $.session.compact({
    trigger: 'manual',
    messages: [{ role: 'user', text: 'Earlier work.', toolUses: [], handle: 'm-1' }],
  } as never)
  await ui.press({ key: 'details' })
  expect(await ui.find({ type: 'Text', text: /1×/ })).toBeDefined()
})

test('a refresh that comes back without the 5-hour limit keeps the mark', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await w.clock.settle()
  expect((await exactly(ui, '5 hours')).length).toBeGreaterThan(0)
  w.dropFiveHour = true
  await w.clock.advance(61_000) // the minute's quality refresh
  await w.clock.settle()
  expect((await exactly(ui, '5 hours')).length).toBeGreaterThan(0)
  expect((await exactly(ui, '40%')).length).toBeGreaterThan(0)
})

test('a new session with no Token Optimizer quality file yet still shows its time and tool calls', async ($, on) => {
  const w = stub(on)
  const key = Object.keys(w.files).find(k => k.includes('quality-cache-sess-1'))!
  delete w.files[key]
  on('tool.call', () => ({ result: { content: 'ok' } }) as never)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await w.clock.settle()
  for (let i = 0; i < 3; i++) {
    try {
      await $.tool.call({ tool: 'Read', input: { file_path: '/work/project/a.ts' } } as never)
    } catch {
      // The count is what is under test, not the tool.
    }
  }
  await ui.press({ key: 'details' })
  await w.clock.settle()
  expect((await exactly(ui, '1h 0m')).length).toBeGreaterThan(0)
  expect(await ui.find({ type: 'Text', text: /^3 tools$|3 tools/ })).toBeDefined()
  // Every mark keeps its word, at any width.
  for (const word of ['quality', 'context', 'cache', '5 hours', 'week']) expect((await exactly(ui, word)).length, word).toBeGreaterThan(0)
})

const turnEnd = { turnId: 't1', answer: '', durationMs: 1000, isAborted: false, reason: 'answer' } as never

test('tool calls are counted without a redraw per call; the count lands when the turn ends', async ($, on) => {
  const w = stub(on)
  const key = Object.keys(w.files).find(k => k.includes('quality-cache-sess-1'))!
  delete w.files[key]
  on('tool.call', () => ({ result: { content: 'ok' } }) as never)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await ui.press({ key: 'details' })
  await w.clock.settle()
  await $.turn.start({ text: 'go', turnId: 't1' })
  for (let i = 0; i < 4; i++) {
    try {
      await $.tool.call({ tool: 'Read', input: { file_path: '/work/project/a.ts' } } as never)
    } catch {
      // The count is under test, not the tool.
    }
  }
  // Mid-turn: nothing written yet (a write per call would restart Clawd each time).
  expect(await ui.find({ type: 'Text', text: /4 tools/ })).toBeUndefined()
  await $.turn.complete(turnEnd)
  await w.clock.settle()
  expect(await ui.find({ type: 'Text', text: /4 tools/ })).toBeDefined()
})

test("a compaction Token Optimizer has already counted is not counted again by the band", async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await w.clock.settle()
  // Token Optimizer's PostCompact refresh records it, and the band re-reads it, while the compaction is still settling.
  const key = Object.keys(w.files).find(k => k.includes('quality-cache-sess-1'))!
  w.duringCompact = async () => {
    w.files[key] = [2, quality(88, 1)]
    await w.clock.advance(61_000)
    await w.clock.settle()
  }
  await $.session.compact({ trigger: 'manual', messages: [{ role: 'user', text: 'Earlier work.', toolUses: [], handle: 'm-1' }] } as never)
  await w.clock.advance(6000)
  await w.clock.settle()
  await ui.press({ key: 'details' })
  await w.clock.settle()
  expect(await ui.find({ type: 'Text', text: /1×/ })).toBeDefined()
  expect(await ui.find({ type: 'Text', text: /2×/ })).toBeUndefined()
})

test('while savings are first measured the row draws nothing in their slot, never "Saved -- tokens" or "Measuring"', async ($, on) => {
  const w = stub(on)
  w.status = { ...w.status, savings: null, savings_state: 'loading', savings_reason: null }
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  await ui.press({ key: 'details' })
  await w.clock.settle()
  expect(await ui.find({ type: 'Text', text: /^Saved / })).toBeUndefined()
  const texts = (await ui.findAll({ type: 'Text' })).map(t => t.text)
  expect(texts.some(t => t.includes('Measuring'))).toBe(false)
  // The facts still stand on their own.
  expect((await exactly(ui, 'feat/band')).length).toBeGreaterThan(0)
})

test('a reduced window with unknown tokens never shows the old quality-cache fill', async ($, on) => {
  const w = stub(on, {
    env: { CLAUDE_CODE_AUTO_COMPACT_WINDOW: '480000' },
    context: { window: 1_000_000, percent: 18 },
  })
  const key = Object.keys(w.files).find(k => k.includes('quality-cache-sess-1'))!
  const q = JSON.parse(w.files[key]![1])
  w.files[key] = [1, JSON.stringify({ ...q, fill_pct: 18 })]
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  expect((await exactly(ui, '18%')).length).toBe(0)
  expect((await ui.findAll({ type: 'Svg' })).some(s => s.props.alt === 'Context fill not reported yet')).toBe(true)
})

test('a rejected session read still permits publication', async ($, on) => {
  const w = stub(on, { env: { CLAUDE_CODE_AUTO_COMPACT_WINDOW: '480000' }, rejectContextReadOnce: true,
    context: { window: 1_000_000, tokens: 191_100, percent: 18 } })
  await $.session.start(START)
  await w.clock.settle()
  const last = w.written.session!.at(-1) as { contextWindow: number; contextPercent: number }
  expect(last.contextWindow).toBe(480_000)
  expect(last.contextPercent).toBe(39.8125)
})

test('a delayed initial session read does not publish after another session starts', async ($, on) => {
  const w = stub(on)
  let release!: () => void
  let entered!: () => void
  const ready = new Promise<void>(resolve => { entered = resolve })
  const gate = new Promise<void>(resolve => { release = resolve })
  let first = true
  w.beforeContextRead = async () => {
    if (first) { first = false; entered(); await gate }
  }
  const oldStart = $.session.start(START)
  await ready
  w.sessionId = 'sess-2'
  const newStart = $.session.start(START)
  for (let i = 0; i < 8; i++) await w.clock.settle()
  release()
  await Promise.all([oldStart, newStart])
  await w.clock.settle()
  expect(w.written.session!.length).toBeGreaterThan(0)
  expect((w.written.session!.at(-1) as { sessionId: string }).sessionId).toBe('sess-2')
  expect(w.written.session!.every(s => (s as { sessionId: string }).sessionId === 'sess-2')).toBe(true)
})

const NARROW = { ...BAND, props: { ...BAND.props, bodyColumns: 50 }, surface: 'desktop' } as const

test('the full band, calm: one row, no sentence, no primary button, savings as green text, Dashboard last', async ($, on) => {
  const w = stub(on)
  w.status = { ...w.status, savings_headline: HEADLINE }
  await $.session.start(START)
  await w.clock.settle() // the status read runs just after the start
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })

  // One row under the band: no sentence row above it.
  const band = (await ui.find({ key: 'band' })) as unknown as El
  expect(kids(band).map(keyOf)).toEqual(['line'])
  expect(await ui.find({ key: 'sentence' })).toBeUndefined()
  expect(await ui.find({ type: 'Text', text: 'Token Optimizer' })).toBeUndefined()

  // The band's own action button is gone.
  const buttons = await ui.findAll({ type: 'Button' })
  expect(buttons.some(b => b.props.variant === 'primary')).toBe(false)
  expect(await ui.find({ key: 'action' })).toBeUndefined()

  // Clawd, small.
  const clawd = (await ui.findAll({ type: 'Svg' })).find(s => String(s.props.alt).startsWith('Clawd: '))
  expect(clawd?.props.width).toBe(24)
  expect(clawd?.props.height).toBe(19)

  // Savings: quiet green text, not a bordered box.
  const saved = (await exactly(ui, HEADLINE.display.short))[0]
  expect(saved?.props.color).toBe(GREEN)
  const boxes = await ui.findAll({ type: 'Box' })
  expect(boxes.some(b => b.props.borderColor === GREEN)).toBe(false)
  const line = walkAll(band).find(n => keyOf(n) === 'line')!
  // (The hover cards are outlined, but hidden until pointed at.)
  expect(walkAll(line).some(n => propsOf(n).borderStyle === 'round' && propsOf(n).display !== 'none')).toBe(false)

  // Dashboard ↗ ends the row.
  expect(buttons.at(-1)?.props.label).toBe('Dashboard ↗')
  expect(buttons.at(-1)?.props.key).toBe('dashboard')
})

test('Panel gives the next call a separate estimate and slim hides it', async ($, on) => {
  const w = stub(on)
  withRates(w)
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  const cost = walkAll(await ui.find({ key: 'next-call' }))
  expect(cost.filter(n => n.type === 'Text').map(n => textOf(n))).toEqual(['Next call', '≈ $0.59'])
  await ui.press({ key: 'size' })
  expect(await ui.find({ key: 'next-call' })).toBeUndefined()
  expect(await ui.find({ key: 'limits' })).toBeUndefined()
})

test('a cache about to drop puts the sentence above the marks, and still no primary button', async ($, on) => {
  const w = stub(on)
  w.status = { ...w.status, requestAgoS: 3600 - 120 } // two minutes of cache left
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })

  const band = (await ui.find({ key: 'band' })) as unknown as El
  expect(kids(band).map(keyOf)).toEqual(['sentence', 'line'])
  expect((await exactly(ui, 'Token Optimizer')).length).toBe(1)
  expect(await ui.find({ type: 'Text', text: /^Cache drops in/ })).toBeDefined()

  // The action is in the cache card, not on the band.
  expect((await ui.findAll({ type: 'Button' })).some(b => b.props.variant === 'primary')).toBe(false)
  expect(await ui.find({ key: 'action' })).toBeUndefined()
  expect((await ui.find({ key: 'card-cache-warm' }))?.props.label).toBe('Keep warm')
})

test('savings follow the sentence away: none beside a warning', async ($, on) => {
  const w = stub(on)
  w.status = { ...w.status, savings_headline: HEADLINE, requestAgoS: 3600 - 120 }
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  expect(await ui.find({ key: 'savings-pill' })).toBeUndefined()
})

test('a narrow window: the slim band is one row, and its dashboard link is just the arrow (RF4)', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(NARROW)
  await ui.press({ key: 'size' })

  const band = (await ui.find({ key: 'band' })) as unknown as El
  expect(kids(band).map(keyOf)).toEqual(['line'])
  const line = walkAll(band).find(n => keyOf(n) === 'line')!
  expect(propsOf(line).flexWrap).toBe('nowrap')
  expect((await ui.find({ key: 'dashboard' }))?.props.label).toBe('↗')
})

const WORDS = ['quality', 'context', 'cache', '5 hours', 'week']
const at = (columns: number) => ({ ...BAND, props: { ...BAND.props, bodyColumns: columns }, surface: 'desktop' }) as const

test('slim at 50 columns: one line that keeps ↗ and the lead; the words and the savings are gone, the marks clip (RF4)', async ($, on) => {
  const w = stub(on)
  w.status = { ...w.status, savings_headline: HEADLINE }
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(at(50))
  await ui.press({ key: 'size' })

  // What is drawn, not just its props: no mark word, no savings, the link still there.
  for (const word of WORDS) expect((await exactly(ui, word)).length, word).toBe(0)
  expect(await ui.find({ key: 'savings-pill' })).toBeUndefined()
  expect((await ui.find({ key: 'dashboard' }))?.props.label).toBe('↗')
  // Each mark keeps its picture and figure.
  for (const id of ['quality', 'context', 'cache', 'fiveHour', 'week']) expect(await ui.find({ key: `mark-${id}` }), id).toBeDefined()
  expect((await exactly(ui, '62%')).length).toBeGreaterThan(0)

  // Only the marks can give way: they sit in a shrinking, clipping box; the lead and the link never shrink.
  const band = (await ui.find({ key: 'band' })) as unknown as El
  const nodes = walkAll(band)
  const line = nodes.find(n => keyOf(n) === 'line')!
  expect(propsOf(line).flexWrap).toBe('nowrap')
  const holder = nodes.find(n => keyOf(n) === 'marks')!
  expect(propsOf(holder).flexShrink).toBe(1)
  expect(propsOf(holder).overflow).toBe('hidden')
  expect(propsOf(nodes.find(n => keyOf(n) === 'lead')).flexShrink).toBe(0)
  expect(propsOf(nodes.find(n => keyOf(n) === 'end')).flexShrink).toBe(0)
  // The line's direct children: the lead, the marks' holder, the end group.
  expect(kids(line).map(keyOf)).toEqual(['lead', 'marks', 'end'])
})

test('slim at 100 columns with savings: the mark words go first, the savings stay', async ($, on) => {
  const w = stub(on)
  w.status = { ...w.status, savings_headline: HEADLINE }
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(at(100))
  await ui.press({ key: 'size' })
  for (const word of WORDS) expect((await exactly(ui, word)).length, word).toBe(0)
  expect((await ui.find({ key: 'savings-pill' }))?.props.label).toBe(HEADLINE.display.short)
  expect(await ui.find({ key: 'marks' })).toBeUndefined()
  expect((await ui.find({ key: 'dashboard' }))?.props.label).toBe('↗')
})

test('slim at 120 columns, calm: every mark keeps its word and nothing clips', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(at(120))
  await ui.press({ key: 'size' })
  for (const word of WORDS) expect((await exactly(ui, word)).length, word).toBeGreaterThan(0)
  expect(await ui.find({ key: 'marks' })).toBeUndefined()
})

test('slim at 50 columns with a warning: only its icon stays beside the link', async ($, on) => {
  const w = stub(on, { fiveHourUsed: 95 })
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(at(50))
  await ui.press({ key: 'size' })
  // (The hover card says "used;", the sentence "used. Renews".)
  expect(await ui.find({ type: 'Text', text: /5-hour limit 95% used\. / })).toBeUndefined()
  // The icon's alt text is the sentence, so nothing is lost to a screen reader.
  expect((await ui.findAll({ type: 'Svg' })).some(s => String(s.props.alt).startsWith('5-hour limit 95% used. '))).toBe(true)
  expect((await ui.find({ key: 'dashboard' }))?.props.label).toBe('↗')
})

test('a narrow window: the full band wraps whole marks, none cut (RF4)', async ($, on) => {
  const w = stub(on)
  withRates(w)
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(NARROW)

  const band = (await ui.find({ key: 'band' })) as unknown as El
  const line = walkAll(band).find(n => keyOf(n) === 'line')!
  // The readings wrap among themselves; the line itself keeps the savings and the link on the first row.
  expect(propsOf(line).flexWrap).toBe('nowrap')
  const readings = kids(line).find(n => keyOf(n) === 'marks')!
  expect(propsOf(readings).flexWrap).toBe('wrap')
  expect(propsOf(readings).flexShrink).toBe(1)
  const end = kids(line).find(n => keyOf(n) === 'end')!
  expect(propsOf(end).flexShrink).toBe(0)
  for (const id of ['quality', 'context', 'cache', 'fiveHour', 'week']) {
    const mark = walkAll(band).find(n => keyOf(n) === `mark-${id}`)!
    // Never shrunk, so the line breaks between marks, not inside one.
    expect(propsOf(mark).flexShrink, id).toBe(0)
    // Whole: the picture, the figure and the word are all inside it.
    const inside = walkAll(mark)
    expect(inside.some(n => n.type === 'Svg'), id).toBe(true)
    expect(inside.filter(n => n.type === 'Text').length, id).toBeGreaterThanOrEqual(2)
  }
  // The price and the two quota rows each wrap as a unit.
  for (const key of ['next-call', 'limits']) expect((await ui.find({ key }))?.props.flexShrink).toBe(0)
  // Dashboard ↗ is its own whole item at the end.
  expect((await ui.find({ key: 'dashboard' }))?.props.label).toBe('Dashboard ↗')
})

// ---- notes under tool rows and tool groups ----

/** Token Optimizer's data folder for the world's one installed marketplace (stub's registry). */
const SNAP = `${HOME}/.claude/plugins/data/token-optimizer-alexgreensh-token-optimizer/data`
const notesPath = (sid = 'sess-1') => `${SNAP}/tool-notes/${sid}.jsonl`
const noteLine = (id: string, kind: string, tokens: number, original = '') => JSON.stringify({ tool_use_id: id, kind, tokens, original, ts: 1765800000.5 })

/** The engine's own row under the mod's hook, as in a session: its reference, nothing of ours. */
function engineRow(on: On, component: 'ToolUse' | 'ToolGroup'): void {
  if (component === 'ToolUse') on('ui.render', { component: 'ToolUse' }, async () => ({ type: 'engine', ref: 0 }) as never)
  else on('ui.render', { component: 'ToolGroup' }, async () => ({ type: 'engine', ref: 0 }) as never)
}

const toolRow = (id: string, over: Record<string, unknown> = {}) =>
  ({
    plugin: 'token-optimizer',
    component: 'ToolUse',
    surface: 'desktop',
    props: { tool_use_id: id, tool: 'Read', input: { file_path: '/work/project/a.ts' }, isRunning: false, isErrored: false, isInterrupted: false, ...over },
  }) as const

type GroupCall = { tool_use_id: string; tool: string; input: unknown; isRunning: boolean; isErrored: boolean; isInterrupted: boolean }

const toolGroup = (calls: GroupCall[], over: { isExpanded?: boolean } = {}) =>
  ({
    plugin: 'token-optimizer',
    component: 'ToolGroup',
    surface: 'desktop',
    props: { calls, isActive: false, isExpanded: over.isExpanded ?? false },
  }) as const

const call = (id: string): GroupCall => ({ tool_use_id: id, tool: 'Read', input: {}, isRunning: false, isErrored: false, isInterrupted: false })

type Tree = { type: string; props?: Record<string, unknown>; children?: Tree[] }

test('a tool row with a note draws the engine row and the note under it', async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolUse')
  w.files[notesPath()] = [1, [noteLine('toolu_other', 'reread', 100), noteLine('toolu_1', 'skeleton', 12_400)].join('\n') + '\n']
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(toolRow('toolu_1'))
  expect((await exactly(ui, '✂ structure only · 12.4k tokens kept out')).length).toBe(1)
  const root = (await ui.drawn()) as Tree
  expect(root.type).toBe('Box')
  // The row stays, first; the note follows it, dim.
  expect(root.children?.[0]?.type).toBe('engine')
  const text = (await ui.find({ type: 'Text', text: '✂ structure only · 12.4k tokens kept out' }))!
  expect(text.props.dimColor).toBe(true)
})

test('a Token Optimizer-denied Read (errored) reads fine: its note shows the same', async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolUse')
  w.files[notesPath()] = [1, noteLine('toolu_1', 'reread', 6_100) + '\n']
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(toolRow('toolu_1', { isErrored: true, output: 'Already read, unchanged.' }))
  expect((await exactly(ui, '↺ already read, unchanged · 6.1k tokens saved')).length).toBe(1)
})

test("another session's notes never show: a row whose id is not in this session's file draws unchanged (RF1)", async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolUse')
  w.files[notesPath('sess-2')] = [1, noteLine('toolu_1', 'skeleton', 12_400) + '\n']
  w.files[notesPath()] = [1, noteLine('toolu_mine', 'skeleton', 900) + '\n']
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(toolRow('toolu_1'))
  expect(((await ui.drawn()) as Tree).type).toBe('engine')
  expect(await ui.find({ type: 'Text', text: /tokens kept out/ })).toBeUndefined()
})

test('no notes file at all: the row draws unchanged (RF5)', async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolUse')
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(toolRow('toolu_1'))
  expect(((await ui.drawn()) as Tree).type).toBe('engine')
})

test('TOKEN_OPTIMIZER_STATUS_TOOL_NOTES=0 draws the rows as they were', async ($, on) => {
  const w = stub(on, { env: { TOKEN_OPTIMIZER_STATUS_TOOL_NOTES: '0' } })
  engineRow(on, 'ToolUse')
  engineRow(on, 'ToolGroup')
  w.files[notesPath()] = [1, noteLine('toolu_1', 'skeleton', 12_400) + '\n']
  await $.session.start(START)
  await w.clock.settle()
  expect(((await (await $.ui.mount(toolRow('toolu_1'))).drawn()) as Tree).type).toBe('engine')
  expect(((await (await $.ui.mount(toolGroup([call('toolu_1')]))).drawn()) as Tree).type).toBe('engine')
})

test('a note written after the first look shows once the file changes', async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolUse')
  w.files[notesPath()] = [1, noteLine('toolu_a', 'skeleton', 1_000) + '\n']
  await $.session.start(START)
  await w.clock.settle()
  expect(((await (await $.ui.mount(toolRow('toolu_b'))).drawn()) as Tree).type).toBe('engine')
  w.files[notesPath()] = [2, noteLine('toolu_a', 'skeleton', 1_000) + '\n' + noteLine('toolu_b', 'bash_compress', 45_000, 'k1') + '\n']
  await w.clock.advance(1_000)
  await w.clock.settle()
  const ui = await $.ui.mount(toolRow('toolu_b', { tool: 'Bash' }))
  expect((await exactly(ui, '⇣ output compressed · 45k tokens kept out · original kept')).length).toBe(1)
})

test('a note written within 300 ms of the row first drawing still shows when the finished row draws again', async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolUse')
  w.files[notesPath()] = [1, noteLine('toolu_a', 'skeleton', 1_000) + '\n']
  await $.session.start(START)
  await w.clock.settle()
  // First look: the row is there, its note is not yet.
  expect(((await (await $.ui.mount(toolRow('toolu_b'))).drawn()) as Tree).type).toBe('engine')
  // The hook writes it a moment later; the finished row draws again well inside the 300 ms cache.
  w.files[notesPath()] = [2, noteLine('toolu_a', 'skeleton', 1_000) + '\n' + noteLine('toolu_b', 'reread', 6_100) + '\n']
  await w.clock.advance(100)
  const ui = await $.ui.mount(toolRow('toolu_b'))
  expect((await exactly(ui, '↺ already read, unchanged · 6.1k tokens saved')).length).toBe(1)
})

test('a row that never draws again is redrawn when its note arrives after its last draw', async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolUse')
  engineRow(on, 'ToolGroup')
  await $.session.start(START)
  await w.clock.settle()
  const row = await $.ui.mount(toolRow('toolu_b', { tool: 'Bash' }))
  const group = await $.ui.mount(toolGroup([call('toolu_g1'), call('toolu_g2')]))
  expect(((await row.drawn()) as Tree).type).toBe('engine')
  expect(((await group.drawn()) as Tree).type).toBe('engine')
  // The file appears after both drew, and nothing draws them again by itself.
  w.files[notesPath()] = [1, [noteLine('toolu_b', 'bash_compress', 45_000, 'k1'), noteLine('toolu_g1', 'skeleton', 4_000)].join('\n') + '\n']
  await w.clock.advance(2_000)
  await w.clock.settle()
  expect((await exactly(row, '⇣ output compressed · 45k tokens kept out · original kept')).length).toBe(1)
  expect((await exactly(group, '✂ Token Optimizer: 1 of 2 trimmed · 4k tokens kept out')).length).toBe(1)
})

test('with no notes file, a burst of finished-row redraws does not search for it again (RF-final 3)', async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolUse')
  // Count how often the engine is asked about the notes file (each search stats it in every snapshot folder it may be in).
  let asked = 0
  w.files = new Proxy(w.files, {
    get(target, key) {
      if (typeof key === 'string' && key.endsWith('/tool-notes/sess-1.jsonl')) asked += 1
      return target[key as string]
    },
  })
  await $.session.start(START)
  await w.clock.settle()
  asked = 0
  await $.ui.mount(toolRow('toolu_b', { tool: 'Bash' }))
  const oneSearch = asked
  expect(oneSearch).toBeGreaterThan(0)
  // The same finished row draws again every 60 ms for a while (inside NOTES_FIND_MS, before the late look at 800 ms).
  for (let i = 0; i < 10; i++) {
    await w.clock.advance(60)
    await $.ui.mount(toolRow('toolu_b', { tool: 'Bash' }))
  }
  expect(asked).toBe(oneSearch)
  // The one late look still comes, and then no more until NOTES_FIND_MS has passed.
  await w.clock.advance(1_000)
  await w.clock.settle()
  expect(asked).toBe(oneSearch * 2)
  for (let i = 0; i < 10; i++) {
    await w.clock.advance(60)
    await $.ui.mount(toolRow('toolu_b', { tool: 'Bash' }))
  }
  expect(asked).toBe(oneSearch * 2)
})

test('a Read of 20k tokens or more with no note draws a warning with what each later call costs', async ($, on) => {
  const w = stub(on)
  withRates(w)
  engineRow(on, 'ToolUse')
  await $.session.start(START)
  await w.clock.settle()
  const output = { type: 'text', file: { filePath: '/work/project/big.json', content: 'x'.repeat(100_000), numLines: 900 } }
  const ui = await $.ui.mount(toolRow('toolu_big', { output }))
  expect((await exactly(ui, '⚠ 25k tokens entered context · each later call ≈ $0.02 more')).length).toBe(1)
  // A small Read, and a Read still running, draw nothing extra.
  expect(((await (await $.ui.mount(toolRow('toolu_small', { output: { file: { content: 'x'.repeat(4_000) } } }))).drawn()) as Tree).type).toBe('engine')
  expect(((await (await $.ui.mount(toolRow('toolu_run', { output, isRunning: true }))).drawn()) as Tree).type).toBe('engine')
})

test('a tool group draws its count line and, under it, how many of its calls were trimmed', async ($, on) => {
  const w = stub(on)
  engineRow(on, 'ToolGroup')
  w.files[notesPath()] = [1, [noteLine('toolu_1', 'skeleton', 12_000), noteLine('toolu_3', 'reread', 6_500)].join('\n') + '\n']
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(toolGroup([call('toolu_1'), call('toolu_2'), call('toolu_3')]))
  expect((await exactly(ui, '✂ Token Optimizer: 2 of 3 trimmed · 18.5k tokens kept out')).length).toBe(1)
  expect(((await ui.drawn()) as Tree).children?.[0]?.type).toBe('engine')
  // No trimmed call in the group, or the rows unfolded (each draws its own note): unchanged.
  expect(((await (await $.ui.mount(toolGroup([call('toolu_2')]))).drawn()) as Tree).type).toBe('engine')
  expect(((await (await $.ui.mount(toolGroup([call('toolu_1'), call('toolu_3')], { isExpanded: true }))).drawn()) as Tree).type).toBe('engine')
})

// ---- cost on subagent rows ----

const CAUTION = '#c98a1b' // band.tsx tonesFor caution

/** An agent as `$.agent.list()` and the AgentRow's props carry it. */
const agentInfo = (id: string, usd: number | undefined, over: Record<string, unknown> = {}) => ({
  id, description: 'look around', type: 'Explore', status: 'running', kind: 'local_agent', taskStatus: 'running',
  label: 'Searching the repo', startTime: NOW_MS, cwd: '/work/project', model: 'claude-opus-5-5', tokenCount: 0, tokenSamples: [], hasRow: true,
  ...(usd === undefined ? {} : { cost: { usd } }), ...over,
})

const agentRow = (info: ReturnType<typeof agentInfo>) =>
  ({ plugin: 'token-optimizer', component: 'AgentRow', surface: 'desktop', props: { ...info, rowIds: [info.id], isHidden: false } }) as never

/** The engine's own AgentRow beneath the mod, and the session's agents as `$.agent.list()` answers them (a live list: change it, the next ask sees it). */
function engineAgents(on: On, list: () => unknown[]): void {
  on('ui.render', { component: 'AgentRow' }, async () => ({ type: 'engine', ref: 0 }) as never)
  on('agent.list', () => ({ value: list() as never }))
}

test('an agent row with a cost draws the engine row, its model and the cost; a runaway one in caution colour', async ($, on) => {
  const w = stub(on, { sessionCost: 300 })
  const info = agentInfo('ag-1', 24.86)
  engineAgents(on, () => [info])
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(agentRow(info))
  const root = (await ui.drawn()) as Tree
  expect(root.children?.[0]?.type).toBe('engine')
  const cost = await ui.find({ type: 'Text', text: /\$24\.86/ })
  expect(cost).toBeDefined()
  expect((await ui.find({ type: 'Text', text: /opus/ }))?.props.color).toBe(CAUTION)
  const warn = await ui.find({ type: 'Text', text: /over \$10/ })
  expect(warn?.props.color).toBe(CAUTION)
})

test('a cheap agent row shows its model dim and its cost, with no warning', async ($, on) => {
  const w = stub(on, { sessionCost: 300 })
  const info = agentInfo('ag-1', 0.41, { model: 'claude-haiku-5-5' })
  engineAgents(on, () => [info])
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(agentRow(info))
  expect((await ui.find({ type: 'Text', text: /haiku/ }))?.props.dimColor).toBe(true)
  expect(await ui.find({ type: 'Text', text: /\$0\.41/ })).toBeDefined()
  expect(await ui.find({ type: 'Text', text: /over|more than/ })).toBeUndefined()
})

test('an agent dearer than the main session (the total less its agents) says so', async ($, on) => {
  // The session total holds the agents': 281 less the one agent's 161 leaves the main loop 120.
  const w = stub(on, { sessionCost: 281, env: { TOKEN_OPTIMIZER_STATUS_AGENT_WARN_USD: '500' } })
  const info = agentInfo('ag-1', 161)
  engineAgents(on, () => [info])
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(agentRow(info))
  expect(await ui.find({ type: 'Text', text: /\$161\.00/ })).toBeDefined()
  expect((await ui.find({ type: 'Text', text: /already costs more than the main session/ }))?.props.color).toBe(CAUTION)
})

test('an agent row with no cost yet draws the engine row alone, never $0.00 (RF3)', async ($, on) => {
  const w = stub(on)
  engineAgents(on, () => [])
  await $.session.start(START)
  await w.clock.settle()
  expect(((await (await $.ui.mount(agentRow(agentInfo('ag-1', undefined)))).drawn()) as Tree).type).toBe('engine')
  expect(((await (await $.ui.mount(agentRow(agentInfo('ag-2', 0)))).drawn()) as Tree).type).toBe('engine')
  const priced = agentInfo('ag-3', 5, { cost: { usd: 5, hasUnknownPrice: true } })
  expect(((await (await $.ui.mount(agentRow(priced))).drawn()) as Tree).type).toBe('engine')
})

test('TOKEN_OPTIMIZER_STATUS_AGENT_COST=0 draws the agent rows and Agent tool rows as they were', async ($, on) => {
  const w = stub(on, { env: { TOKEN_OPTIMIZER_STATUS_AGENT_COST: '0' } })
  const info = agentInfo('ag-1', 24.86)
  engineAgents(on, () => [info])
  engineRow(on, 'ToolUse')
  on('agent.spawn', () => ({ model: 'claude-opus-5-5', agentId: 'ag-1' }) as never)
  await $.session.start(START)
  await w.clock.settle()
  await $.agent.spawn({ tool_use_id: 'toolu_ag', prompt: 'look', description: 'look around' } as never)
  expect(((await (await $.ui.mount(agentRow(info))).drawn()) as Tree).type).toBe('engine')
  expect(((await (await $.ui.mount(toolRow('toolu_ag', { tool: 'Agent', isRunning: true }))).drawn()) as Tree).type).toBe('engine')
})

test('the Agent tool row of a spawned agent shows its model and cost, and follows the cost while it runs', async ($, on) => {
  const w = stub(on, { sessionCost: 300 })
  let usd = 0
  const list = () => [agentInfo('ag-1', usd === 0 ? undefined : usd)]
  engineAgents(on, list)
  engineRow(on, 'ToolUse')
  on('agent.spawn', () => ({ model: 'claude-opus-5-5', agentId: 'ag-1' }) as never)
  await $.session.start(START)
  await w.clock.settle()
  await $.agent.spawn({ tool_use_id: 'toolu_ag', prompt: 'look', description: 'look around' } as never)
  // Before its first priced request: no figure.
  const ui = await $.ui.mount(toolRow('toolu_ag', { tool: 'Agent', isRunning: true }))
  expect(((await ui.drawn()) as Tree).type).toBe('engine')
  usd = 0.41
  await w.clock.advance(6_000)
  await w.clock.settle()
  expect(await ui.find({ type: 'Text', text: 'opus · $0.41' })).toBeDefined()
  usd = 24.86
  await w.clock.advance(6_000)
  await w.clock.settle()
  const line = await ui.find({ type: 'Text', text: 'opus · $24.86 · over $10' })
  expect(line?.props.color).toBe(CAUTION)
  // The timer is what bumps the `agents` atom, once per refresh (the finished-row test relies on that).
  expect(w.written.agents?.length ?? 0).toBeGreaterThanOrEqual(2)
  // Still running: the line stays and a row the agent never spawned from draws nothing.
  expect(((await (await $.ui.mount(toolRow('toolu_other', { tool: 'Agent', isRunning: true }))).drawn()) as Tree).type).toBe('engine')
})

test('a finished Agent tool row keeps its cost line and stops being redrawn', async ($, on) => {
  const w = stub(on, { sessionCost: 300 })
  engineAgents(on, () => [agentInfo('ag-1', 0.41, { taskStatus: 'completed', status: 'idle' })])
  engineRow(on, 'ToolUse')
  on('agent.spawn', () => ({ model: 'claude-opus-5-5', agentId: 'ag-1' }) as never)
  await $.session.start(START)
  await w.clock.settle()
  await $.agent.spawn({ tool_use_id: 'toolu_ag', prompt: 'look', description: 'look around' } as never)
  const ui = await $.ui.mount(toolRow('toolu_ag', { tool: 'Agent', isRunning: false }))
  expect((await exactly(ui, 'opus · $0.41')).length).toBe(1)
  // The refresh timer bumps the `agents` atom; a row that is done must leave it alone.
  const before = w.written.agents?.length ?? 0
  await w.clock.advance(30_000)
  await w.clock.settle()
  expect(w.written.agents?.length ?? 0).toBe(before)
})

test('a narrow window wraps whole marks onto a second line, never a word inside a mark (#356)', async ($, on) => {
  const w = stub(on)
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount({ ...BAND, surface: 'desktop' })
  const boxes = (await ui.findAll({ type: 'Box' })) as unknown as { key?: string; props: Record<string, unknown> }[]
  const marks = boxes.filter(b => String(b.key ?? b.props.key ?? '').startsWith('mark-'))
  expect(marks.length).toBe(5)
  for (const m of marks) expect(m.props.flexShrink).toBe(0)
  const row = boxes.find(b => String(b.key ?? b.props.key ?? '') === 'marks')
  expect(row?.props.flexWrap).toBe('wrap')
})
