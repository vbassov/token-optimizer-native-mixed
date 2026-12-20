import type { Elements } from 'claude-code'
import { dashboardStatus } from './actions.ts'
import { LIGHT, type Palette } from './clawd.ts'
import type { Snapshot } from './contracts.ts'
import { savingsRetryNote, type FormatOptions } from './format.ts'
import { ICON_ALT, iconSvg, type IconName } from './icons.ts'
import { QUALITY_FLOOR, isCalm, sentence, type ActionId, type Run, type Sentence } from './ladder.ts'
import { cards, marks, row, savingsText, type Card, type Mark, type MarkTone } from './marks.ts'
import { slimFit, slimSide } from './size.ts'

export type Desktop = Elements['desktop']
type Tones = { good: string; caution: string; bad: string; cold: string; ink: string; track: string; card: string; line: string }

/** The design page's tone colours (light; each picture follows dark mode itself, see DARK_STYLE). */
export function tonesFor(p: Palette): Tones {
  return { good: '#2f9e55', caution: '#c98a1b', bad: p.bad, cold: p.cold, ink: p.ink, track: '#d9d6cd', card: p.card, line: '#e2dfd6' }
}

// ---- drawing ----

const ring = (p: number, color: string, track: string, cold: boolean): string => {
  const c = 2 * Math.PI * 7
  const bg = cold ? `stroke="${color}" stroke-dasharray="2.2 2.2"` : `class="t" stroke="${track}"`
  return (
    `<circle cx="10" cy="10" r="7" fill="none" stroke-width="3.2" ${bg}/>` +
    (p > 0 ? `<circle cx="10" cy="10" r="7" fill="none" stroke-width="3.2" stroke="${color}" stroke-linecap="round" stroke-dasharray="${((c * p) / 100).toFixed(1)} ${c.toFixed(1)}" transform="rotate(-90 10 10)"/>` : '')
  )
}

/**
 * The desktop gives the band no light/dark signal (the config's theme is the
 * terminal's), so the marks and icons follow the app's own appearance through their
 * colour-scheme query; the drawn colours are the light ones, the fallback.
 * Classes: k = ink stroke, kf = ink fill, t = track stroke, tf = track fill.
 */
const DARK_STYLE = '<style>@media (prefers-color-scheme: dark){.k{stroke:#f3f1ea}.kf{fill:#f3f1ea}.t{stroke:#4b4a46}.tf{fill:#4b4a46}.jade{color:#6acfb0}.blue{color:#9ebffe}.bad{color:#ff987e}.caution{color:#f3b76b}}</style>'

function themed(svg: string, rootClass?: string): string {
  const open = svg.indexOf('>') + 1
  const head = rootClass ? svg.slice(0, open - 1).replace('<svg ', `<svg class="${rootClass}" `) + '>' : svg.slice(0, open)
  return head + DARK_STYLE + svg.slice(open)
}

const esc = (v: string): string => v.replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;').replace(/>/g, '&gt;')

// Keep each meter identifiable when slimFit drops its label. The clock counts
// down, while the two quota rings fill as usage rises.
function meter(mark: Mark, color: string, t: Tones): string {
  const p = mark.ringPercent ?? 0
  if (mark.id === 'context') {
    return [0, 1, 2, 3].map(i => {
      const y = 15 - i * 4
      const width = Math.min(1, Math.max(0, p / 25 - i)) * 16
      return `<rect class="tf" x="2" y="${y}" width="16" height="3" rx="1" fill="${t.track}"/>` +
        (width ? `<rect x="2" y="${y}" width="${width.toFixed(2)}" height="3" rx="1" fill="${color}"/>` : '')
    }).join('')
  }
  const face = ring(p, color, t.track, mark.tone === 'cold')
  if (mark.id === 'cache') {
    const hands = mark.tone === 'cold' ? 'M7 7l6 6m0-6-6 6' : 'M10 6.5V10l2.5 1.5'
    return face + `<path class="k" d="${hands}" stroke="${t.ink}" stroke-width="1.5" stroke-linecap="round" fill="none"/>`
  }
  return face + `<text class="kf" x="10" y="13" text-anchor="middle" font-family="sans-serif" font-size="8" font-weight="700" fill="${t.ink}">${mark.id === 'fiveHour' ? '5h' : 'W'}</text>`
}

function markSvg(mark: Mark, t: Tones): string {
  const normal = { quality: '#147758', context: '#128579', cache: '#128579', fiveHour: '#718098', week: '#718098' }
  const color = mark.tone === 'good' ? normal[mark.id] : toneColor(mark.tone, t)
  const right =
    mark.badge !== undefined
      ? `<rect x="1" y="1" width="18" height="18" rx="5"${mark.tone === 'none' ? ' class="tf"' : ''} fill="${mark.tone === 'none' ? t.track : color}"/>` +
        `<text x="10" y="14" text-anchor="middle" font-family="system-ui, sans-serif" font-size="11.5" font-weight="700" fill="${t.card}">${esc(mark.badge)}</text>`
      : meter(mark, color, t)
  return themed(`<svg xmlns="http://www.w3.org/2000/svg" width="20" height="20" viewBox="0 0 20 20" role="img" aria-label="${esc(mark.alt)}"><title>${esc(mark.alt)}</title>${right}</svg>`)
}

function toneColor(tone: MarkTone, t: Tones): string {
  return tone === 'none' ? t.track : t[tone]
}

/** `inCard`: a loss keeps its bold but takes the card's own text colour, since the app paints the card's fill. */
function runsOf(D: Desktop, runs: Run[], t: Tones, inCard = false) {
  const { Text } = D
  return runs.map(r => (r.lose ? <Text bold color={inCard ? undefined : t.bad}>{r.text}</Text> : r.strong ? <Text bold>{r.text}</Text> : r.text))
}

function icon(D: Desktop, name: IconName, color: string, alt?: string) {
  const { Svg } = D
  const label = alt ?? ICON_ALT[name]
  const svg = iconSvg(name, color, { alt: label })
  return <Svg source={color === LIGHT.ink ? themed(svg, 'k') : svg} alt={label} width={16} height={16} />
}

export type Model = {
  snap: Snapshot
  tones: Tones
  sheetOpen: boolean
  /** The marks' hover cards; off, the marks are plain (the engine has no hover delay, so this is the only way to quiet them). */
  hoverCards?: boolean
  /** The green savings text at the right end of the band; TOKEN_OPTIMIZER_STATUS_BAR_SAVINGS=0 hides it. */
  showSavingsChip?: boolean
  savingsReason: string | null
  keepwarmNote: string | null
  savingsComputedAt: number | null
  savingsRefreshFailed: boolean
  /** Keep warm can run now (the one guard): only then does the row offer it. */
  canWarm: boolean
  /** Clawd's pictures, bottom first: the previous pose stays beneath a new one while it fades in. */
  clawd: ClawdLayer[]
  /** The band's `bodyColumns`: what the slim line fits is decided from it. Unknown means no limit. */
  columns?: number
}

export type ClawdLayer = { key: string; source: string; alt: string }
export type Handlers = { act: (id: ActionId) => void; dashboard: () => void; details: () => void; size: () => void }

/** The savings as quiet green text, the shared headline's own words; a press opens the dashboard like `Dashboard ↗` does. */
function savingsLink(D: Desktop, text: string, t: Tones, on: Handlers) {
  const { Box, Button, Text } = D
  return (
    // Shrinkable, so in a narrow window the words wrap instead of running off the edge (#356).
    <Box flexShrink={1}>
      <Button key="savings-pill" plain label={text} onPress={() => on.dashboard()}>
        <Text wrap="wrap" color={t.good}>{text}</Text>
      </Button>
    </Box>
  )
}

/** The sentence row, drawn above the band only when something needs attention (see `isCalm`). */
function sentenceRow(D: Desktop, say: Sentence, t: Tones) {
  const { Box, Text } = D
  return (
    <Box key="sentence" flexDirection="row" flexWrap="wrap" alignItems="center" columnGap={1} rowGap={1}>
      <Text bold>Token Optimizer</Text>
      {icon(D, say.icon, toneColor(say.tone, t))}
      <Text wrap="wrap">{runsOf(D, say.runs, t)}</Text>
    </Box>
  )
}

type Kid = ReturnType<typeof sentenceRow> | ''

type Line = {
  /** Clawd and the buttons beside him. */
  lead: Kid
  markList: Mark[]
  cardList: Card[]
  /** The savings text, right of the marks. */
  savings: string | null
  /** What stands in front of the savings and the dashboard link at the far right (the slim band's sentence stand-in, its progress). */
  tail: Kid[]
  /** The slim band: one line that never wraps, no price after the context word, the link is just its arrow. */
  slim: boolean
  /** The word after each mark's figure; the slim band drops them first when the line is too wide. */
  labels: boolean
  /** The marks do not fit even stripped: they shrink and clip inside their own container, never the lead or the link. */
  clip: boolean
}

/** The full panel uses a 270-degree dial, segmented session meters and continuous quota bars. */
function panelGraphic(mark: Mark, t: Tones, width: number, height: number): string {
  const limit = mark.id === 'fiveHour' || mark.id === 'week'
  const tone = mark.tone === 'good' ? (limit ? 'blue' : 'jade') : mark.tone
  const color = tone === 'blue' ? '#46669d' : tone === 'jade' ? '#14795f' : toneColor(tone, t)
  const wrap = (body: string) => themed(
    `<svg xmlns="http://www.w3.org/2000/svg" width="${width}" height="${height}" viewBox="0 0 ${width} ${height}" color="${color}"><title>${esc(mark.alt)}</title>${body}</svg>`,
    tone,
  )
  if (mark.id === 'quality') {
    const score = Math.min(100, Math.max(0, Number(mark.value) || 0))
    const arc = '<circle cx="21" cy="21" r="17" pathLength="100" fill="none" stroke-width="4" stroke-linecap="round" transform="rotate(135 21 21)"'
    return wrap(
      `${arc} class="t" stroke="${t.track}" stroke-dasharray="75 100"/>` +
      (score ? `${arc} stroke="currentColor" stroke-dasharray="${score * 0.75} 100"/>` : '') +
      `<text x="21" y="27" text-anchor="middle" font-family="sans-serif" font-size="16" font-weight="700" fill="currentColor">${esc(mark.badge ?? '--')}</text>`,
    )
  }
  const fraction = (mark.ringPercent ?? 0) / 100
  const count = limit ? 1 : 16
  const step = width / count
  const bar = limit ? step : step - 2
  let body = ''
  for (let i = 0; i < count; i++) {
    const filled = Math.max(0, Math.min(1, fraction * count - i))
    const rect = `<rect x="${i * step}" y="0" height="${height}" rx="${limit ? 2 : 1}"`
    body += `${rect} class="tf" width="${bar}" fill="${t.track}"/>`
    if (filled) body += `${rect} width="${(filled * bar).toFixed(2)}" fill="currentColor"/>`
  }
  return wrap(body)
}

function panelReading(D: Desktop, mark: Mark, t: Tones) {
  const { Box, Text, Svg } = D
  const picture = (width: number, height: number) => (
    <Svg source={panelGraphic(mark, t, width, height)} alt={mark.alt} width={width} height={height} />
  )
  const value = <Text bold>{mark.value}</Text>
  if (mark.id === 'quality') {
    return (
      <Box flexDirection="row" alignItems="center" columnGap={1}>
        {picture(42, 42)}
        <Box flexDirection="column"><Text>{mark.label}</Text>{value}</Box>
      </Box>
    )
  }
  if (mark.id === 'fiveHour' || mark.id === 'week') {
    return (
      <Box flexDirection="row" alignItems="center" columnGap={1}>
        <Box width={7}><Text>{mark.label}</Text></Box>
        {picture(88, 5)}
        <Box width={4} alignItems="flex-end" flexDirection="column">{value}</Box>
      </Box>
    )
  }
  return (
    <Box flexDirection="column">
      <Box flexDirection="row" columnGap={1} alignItems="center">
        {icon(D, mark.id === 'context' ? 'layers' : mark.tone === 'cold' ? 'cold' : 'clock', t.ink)}
        <Text>{mark.label}</Text>
        {value}
      </Box>
      {picture(96, 7)}
    </Box>
  )
}

/**
 * The band's one line: Clawd, the marks with their hover cards, then the savings text and the dashboard
 * link pushed to the right edge. Every item is a whole one: in a narrow window the line breaks between
 * items, never inside a mark (#356), and the slim band never breaks at all. A mark's card opens over the
 * line above it while pointed at.
 */
function bandLine(D: Desktop, l: Line, t: Tones, on: Handlers) {
  const { Box, Text, Svg, Button } = D
  const markBoxes: Kid[] = []
  const limits: Kid[] = []
  for (const mark of l.markList) {
    const limit = mark.id === 'fiveHour' || mark.id === 'week'
    const card = l.cardList.find(c => c.id === mark.id)
    const singleRow = l.slim || limit
    const target = limit && !l.slim ? limits : markBoxes
    target.push(
      <Box key={`mark-${mark.id}`} position="relative" flexDirection="row" alignItems="center" columnGap={1} flexShrink={0}>
        {l.slim ? (
          <Box flexDirection="row" columnGap={1} alignItems="center">
            <Svg source={markSvg(mark, t)} alt={mark.alt} width={20} height={20} />
            {l.labels ? <Text>{mark.label}</Text> : ''}
            <Text bold>{mark.value}</Text>
          </Box>
        ) : panelReading(D, mark, t)}
        {card ? cardBox(D, card, t, on, singleRow) : ''}
      </Box>,
    )
  }
  const price = l.markList.find(m => m.id === 'context')?.nextCall
  if (!l.slim && price) {
    markBoxes.push(
      <Box key="next-call" flexDirection="column" flexShrink={0}>
        <Text>Next call</Text>
        <Text bold>{price}</Text>
      </Box>,
    )
  }
  if (limits.length) markBoxes.push(<Box key="limits" flexDirection="column" flexShrink={0}>{limits}</Box>)
  return (
    <Box key="line" flexDirection="row" flexWrap="nowrap" alignItems="center" columnGap={l.slim ? 2 : 3} rowGap={1}>
      {l.lead}
      {l.clip ? (
        // Last resort of a very narrow slim line: the marks give way (and clip, hover cards with them), the lead and the link do not.
        <Box key="marks" flexDirection="row" alignItems="center" columnGap={2} flexShrink={1} overflow="hidden">
          {markBoxes}
        </Box>
      ) : l.slim ? (
        markBoxes
      ) : (
        // The full panel wraps its readings among themselves, whole ones only (#356), so the savings and
        // the dashboard link keep their place at the right of the first row instead of dropping below.
        <Box key="marks" flexDirection="row" flexWrap="wrap" alignItems="center" columnGap={3} rowGap={1} flexShrink={1} minWidth={0}>
          {markBoxes}
        </Box>
      )}
      <Box key="end" flexDirection={l.slim ? 'row' : 'column'} alignItems={l.slim ? 'center' : 'flex-end'} columnGap={2} flexGrow={1} flexShrink={0} justifyContent="flex-end">
        {l.tail}
        {l.savings !== null ? savingsLink(D, l.savings, t, on) : ''}
        <Button key="dashboard" plain label={l.slim ? '↗' : 'Dashboard ↗'} onPress={() => on.dashboard()} />
      </Box>
    </Box>
  )
}

function cardBox(D: Desktop, card: Card, t: Tones, on: Handlers, singleRow: boolean) {
  const { Box, Text, Button } = D
  const side = card.id === 'quality' || card.id === 'context' ? { left: 0 } : { right: 0 }
  return (
    <Box
      position="absolute"
      bottom={singleRow ? 1 : 2}
      {...side}
      display="none"
      hover={{ display: 'flex' }}
      flexDirection="column"
      width={44}
      paddingX={1}
      borderStyle="round"
    >
      {/* The desktop draws a hover card as its own floating surface in the app's theme, so the words keep the app's text colour: a fixed fill or fixed ink came out white on white, then dark on dark (#367). */}
      <Text bold>{card.title}</Text>
      <Text wrap="wrap">
        <Text bold>What it means: </Text>
        {runsOf(D, card.means, t, true)}
      </Text>
      <Text wrap="wrap">
        <Text bold>What to do: </Text>
        {runsOf(D, card.todo, t, true)}
      </Text>
      {card.actions.length > 0 ? (
        <Box flexDirection="row" columnGap={1} marginTop={1}>
          {card.actions.map(a => (
            <Button key={`card-${card.id}-${a.id}`} label={a.label} onPress={() => on.act(a.id)} />
          ))}
        </Box>
      ) : (
        ''
      )}
    </Box>
  )
}

/** The unfolded row, shared by both sizes: the facts and any card action the moment calls for. Savings live on the title-row chip; behind the arrow only an unavailable reason remains. */
function detailRow(D: Desktop, m: Model, on: Handlers, timeOpts: FormatOptions) {
  const { Box, Text, Button } = D
  const { snap, tones: t } = m
  const cardList = cards(snap, timeOpts)
  const detail = row(snap)
  // A card action joins the row only when the moment calls for it (quality sagging, the cache
  // about to drop). The band itself holds no button, so nothing is offered twice.
  const q = snap.quality
  const sagging = q !== null && (q.score < QUALITY_FLOOR || q.recoveryStatus === 'needs_attention')
  const rowActions = [
    ...(sagging ? cardList.find(c => c.id === 'quality')?.actions ?? [] : []),
    ...(m.canWarm && snap.cache.state === 'warning' ? [{ id: 'warm' as const, label: 'Keep warm' }] : []),
  ]

  const savingsNote =
    detail.savings.state === 'unavailable' || (snap.savingsLoading && !snap.savings) ? (
      <Box flexDirection="row" alignItems="center" columnGap={1}>
        {icon(D, 'saved', t.ink)}
        <Text>{m.savingsReason ?? (snap.savingsLoading ? 'Still counting savings.' : detail.savings.reason) ?? 'Savings appear once Token Optimizer has measured some.'}</Text>
      </Box>
    ) : savingsRetryNote(m.savingsRefreshFailed, m.savingsComputedAt, snap.now) ? <Text>{savingsRetryNote(m.savingsRefreshFailed, m.savingsComputedAt, snap.now)}</Text> : ''

  return (
    <Box key="row" flexDirection="row" flexWrap="wrap" alignItems="center" justifyContent="space-between" columnGap={2} rowGap={1}>
      <Box flexDirection="row" flexWrap="wrap" alignItems="center" columnGap={2} rowGap={1}>
        {detail.facts.map(f => (
          <Box flexDirection="row" alignItems="center" columnGap={1}>
            {icon(D, f.icon, t.ink)}
            <Text>{runsOf(D, f.runs, t)}</Text>
          </Box>
        ))}
        {rowActions.length > 0 ? (
          <Box flexDirection="row" alignItems="center" columnGap={1}>
            {rowActions.map(a => (
              <Button key={`row-${a.id}`} label={a.label} onPress={() => on.act(a.id)} />
            ))}
          </Box>
        ) : (
          ''
        )}
      </Box>
      <Box flexDirection="row" flexWrap="wrap" alignItems="center" columnGap={2} rowGap={1}>{savingsNote}{m.keepwarmNote ? <Text>{m.keepwarmNote}</Text> : ''}</Box>
    </Box>
  )
}

/** Clawd (24 x 19, both sizes) with the arrow that opens the unfolded row and the size toggle beside him. */
function leadBox(D: Desktop, m: Model, on: Handlers, slim: boolean) {
  const { Box, Button, Svg } = D
  return (
    <Box key="lead" flexDirection="row" alignItems="center" columnGap={1} flexShrink={0}>
      {/* Box sizes count text cells on desktop, so the bottom picture sizes the stack and the new one sits over it.
          Only a Button can be pressed, and its label is text, so the arrow beside him opens the row. */}
      {/* No hover on this Box: the desktop rebuilds a hover box's pictures on every redraw (Clawd blanked once a second). */}
      <Box position="relative">
        {m.clawd.map((c, i) => (
          <Box key={c.key} {...(i === 0 ? {} : { position: 'absolute' as const, top: 0, left: 0 })}>
            {/* Not isInteractive: the desktop reloads an interactive picture on every redraw (a blank frame); a plain one keeps its animation. */}
            <Svg source={c.source} alt={c.alt} width={24} height={19} />
          </Box>
        ))}
      </Box>
      <Box flexDirection="row" columnGap={1}>
        {/* A native button, not a bare glyph: its frame says "press me". */}
        <Button key="details" label={m.sheetOpen ? '▴' : '▾'} onPress={() => on.details()} />
        <Button key="size" label={slim ? '+' : '–'} onPress={() => on.size()} />
      </Box>
    </Box>
  )
}

/**
 * The full band: one line (Clawd, ▾, –, the marks, savings, Dashboard ↗), with the sentence row
 * above it only when something needs attention. No button of its own: every action lives in
 * the hover card of its mark (and the unfolded row when the moment calls for it).
 */
export function drawBand(D: Desktop, m: Model, on: Handlers, timeOpts: FormatOptions) {
  const { Box } = D
  const { snap, tones: t } = m
  const say = sentence(snap, timeOpts)
  return (
    // Keyed: the whole band is one hover zone (the desktop reveals within a keyed Box,
    // not across separate hover groups), so a pointer anywhere on it reveals a mark's card.
    <Box key="band" flexDirection="column" paddingX={1} rowGap={1}>
      {isCalm(say, snap) ? '' : sentenceRow(D, say, t)}
      {bandLine(
        D,
        {
          lead: leadBox(D, m, on, false),
          markList: marks(snap, timeOpts),
          cardList: m.hoverCards === false ? [] : cards(snap, timeOpts),
          savings: m.showSavingsChip === false ? null : savingsText(snap, say, 'full'),
          tail: [],
          slim: false,
          labels: true,
          clip: false,
        },
        t,
        on,
      )}
      {m.sheetOpen ? detailRow(D, m, on, timeOpts) : ''}
    </Box>
  )
}

/** The slim band: truly one line, plus the unfolded row when open. What the sentence has to say stands at the right: an icon (the marks' cards hold the buttons), or its words when it has no button. */
export function drawSlim(D: Desktop, m: Model, on: Handlers, timeOpts: FormatOptions) {
  const { Box, Text } = D
  const { snap, tones: t } = m
  const say = sentence(snap, timeOpts)
  const side = slimSide(say)
  const wantSavings = side.kind === 'none' && m.showSavingsChip !== false ? savingsText(snap, say, 'slim') : null
  const status = snap.busy === 'warming' ? 'Keeping the cache warm.' : dashboardStatus(snap.busy, snap.note)
  const markList = marks(snap, timeOpts)
  const words = say.runs.map(r => r.text).join('')
  // One line at any width (RF4): what does not fit goes, the link and the lead never.
  const fit = slimFit({
    columns: m.columns,
    marks: markList,
    savings: wantSavings,
    sentence: side.kind === 'warn' ? words : null,
    sentenceIcon: side.kind === 'action',
    status,
  })
  const savings = fit.savings ? wantSavings : null
  const tail: Kid[] = [
    side.kind === 'action' || (side.kind === 'warn' && !fit.sentence) ? (
      <Box key="slim-sentence" flexShrink={0}>{icon(D, side.icon, toneColor(side.tone, t), words)}</Box>
    ) : side.kind === 'warn' ? (
      <Box key="slim-sentence" flexDirection="row" alignItems="center" columnGap={1} flexShrink={0}>
        {icon(D, side.icon, toneColor(side.tone, t))}
        <Text>{runsOf(D, side.runs, t)}</Text>
      </Box>
    ) : (
      ''
    ),
    status !== null ? (
      <Box key="dashboard-status" flexShrink={0}>
        <Text>{status}</Text>
      </Box>
    ) : (
      ''
    ),
  ]
  return (
    // Keyed like the full band: the same one hover zone for the marks' cards.
    <Box key="band" flexDirection="column" paddingX={1} rowGap={1}>
      {bandLine(D, { lead: leadBox(D, m, on, true), markList, cardList: m.hoverCards === false ? [] : cards(snap, timeOpts), savings, tail, slim: true, labels: fit.labels, clip: fit.clip }, t, on)}
      {m.sheetOpen ? detailRow(D, m, on, timeOpts) : ''}
    </Box>
  )
}
