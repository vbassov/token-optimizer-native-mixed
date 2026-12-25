// Token Optimizer's files and the engine's usage, read into the band's shapes.
// Pure and forgiving: a half-written or foreign file reads as nothing
// rather than throwing, so one bad read never blanks the band.
import type { Limit, Quality, Savings, SavingsHeadline, SavingsHeadlineDisplay } from './contracts.ts'
import type { TurnRates } from './turncost.ts'

/** How fresh `tokopt status-bar`'s savings are. */
export type SavingsState = 'fresh' | 'stale' | 'loading' | 'unavailable'

/** The last measured cache-write lifetime on the main thread. */
export type CacheLifetime = '1h' | '5m'

/** `tokopt status-bar --json`, reduced to what the band uses. Epochs in seconds. */
export type StatusBar = {
  savings: Savings | null
  /** The shared savings headline; null on installs that predate it. */
  savingsHeadline: SavingsHeadline | null
  /** The since-install headline (`counted_headline.display`) the dashboard leads with; null on installs without it. */
  countedHeadline: SavingsHeadlineDisplay | null
  savingsState: SavingsState
  savingsAgeSeconds: number | null
  savingsComputedAt: number | null
  savingsRefreshFailed: boolean
  /** One short reason when savings is null. */
  savingsReason: string | null
  lastRequestEpoch: number | null
  cacheLifetime: CacheLifetime | null
  cacheModel?: string
  keepwarmNote?: string
  /** The user's own compact window (settings, /autocompact, env) as Token Optimizer resolved it; null when there is none. */
  compactWindow: number | null
  /** Claude Code's own 400K window, when nothing is set and the status command is sure it applies. */
  tunedWindow: number | null
  checkpointEpoch: number | null
  /** The earlier session's checkpoint Token Optimizer flagged as resumable for this one. */
  earlierCheckpoint: EarlierCheckpoint
  /** Compactions counted in the transcript; the quality cache can lag one. */
  compactions: number | null
  /**
   * The session's quality cache as status-bar found it; null when there is none,
   * undefined when the answer has no `quality` key (an older binary): the band
   * then keeps what it knew.
   */
  quality: Quality | null | undefined
}

export type EarlierCheckpoint = { epoch: number; about: string | null } | null

/** `$.session.usage()`, reduced to fill and limits. */
export type UsageView = {
  contextPercent: number | null
  contextTokens: number | null
  contextWindow: number | null
  contextWindowReduced?: boolean
  /** The model's own window, kept when a smaller auto-compact ceiling replaced it. */
  contextModelWindow?: number | null
  fiveHour: Limit | null
  /** When the live session began (ms), from the engine itself. */
  startedAtMs?: number | null
  week: Limit | null
}

/** One Token Optimizer install and the binary inside it. */
export type TokenOptimizerRoot = {
  /** The install folder: a plugin version folder, a checkout or a script install. */
  dir: string
  /** `tokopt/bin/tokopt.exe` inside it. The install's first hook downloads it, so it may not exist yet. */
  exe: string
}

export function tokenOptimizerRoot(dir: string): TokenOptimizerRoot {
  const clean = trimSlash(dir)
  return { dir: clean, exe: `${clean}/tokopt/bin/tokopt.exe` }
}

/** Days of savings bars. */
export const SAVINGS_DAYS = 30

/** Epochs this far past now are clock skew or milliseconds, not a real time. */
const FUTURE_SLACK_S = 300

/** The waste signals in a quality cache's breakdown, by the words the band shows. */
const DRAG_PHRASES: Readonly<Record<string, string>> = {
  bloated_results: 'bloated tool results',
  stale_reads: 'stale file reads',
  duplicates: 'repeated system reminders',
  reread_loops: 'files re-read in loops',
}

type Json = Record<string, unknown>

function toRecord(input: unknown): Json | null {
  let value = input

  if (typeof input === 'string') {
    try {
      value = JSON.parse(input)
    } catch {
      return null
    }
  }

  return value !== null && typeof value === 'object' && !Array.isArray(value) ? (value as Json) : null
}

function num(value: unknown): number | null {
  return typeof value === 'number' && Number.isFinite(value) ? value : null
}

function count(value: unknown): number | null {
  const n = num(value)

  return n === null ? null : Math.max(0, Math.floor(n))
}

function text(value: unknown): string | null {
  return typeof value === 'string' && value.trim() !== '' ? value.trim() : null
}

function epoch(value: unknown, nowEpoch: number): number | null {
  const n = num(value)

  return n !== null && n > 0 && n <= nowEpoch + FUTURE_SLACK_S ? n : null
}

/** Token Optimizer's `score_to_grade` bands, for a cache that left the grade out. */
function gradeFor(score: number): string {
  if (score >= 90) return 'S'
  if (score >= 80) return 'A'
  if (score >= 70) return 'B'
  if (score >= 55) return 'C'
  if (score >= 40) return 'D'

  return 'F'
}

/**
 * The signal pulling the score down. Newer caches carry `top_drag`, computed
 * upstream by weighted deficit across fill/waste — that is the true drag.
 * The waste-key scan stays as the fallback for caches written before
 * `top_drag` existed.
 */
function dragFrom(cache: Json): string | null {
  const upstream = text(toRecord(cache.top_drag)?.label)

  if (upstream) {
    return upstream
  }

  const signals = toRecord(cache.breakdown)

  if (!signals) {
    return null
  }

  let worst: { phrase: string; tokens: number } | null = null

  for (const [key, phrase] of Object.entries(DRAG_PHRASES)) {
    const tokens = num(toRecord(signals[key])?.estimated_waste_tokens) ?? 0

    if (tokens > 0 && (!worst || tokens > worst.tokens)) {
      worst = { phrase, tokens }
    }
  }

  return worst?.phrase ?? null
}

/**
 * A `quality-cache-<session>.json`, raw text or parsed: the `quality` object of
 * `tokopt status-bar`, which finds the right file (the band does no lookup of
 * its own). Resource health is the score when present (it is what Token
 * Optimizer headlines), else the legacy score; null when neither is a number.
 */
export function parseQualityCache(json: unknown, nowEpoch: number): Quality | null {
  const cache = toRecord(json)

  if (!cache) {
    return null
  }

  const health = num(cache.resource_health)
  const score = health ?? num(cache.score)

  if (score === null) {
    return null
  }

  const grade = (health !== null ? text(cache.resource_health_grade) : null) ?? text(cache.grade) ?? gradeFor(score)

  return {
    score,
    grade,
    drag: dragFrom(cache),
    toolCalls: count(cache.tool_calls),
    compactions: count(cache.compactions) ?? 0,
    recoveryStatus: text(cache.recovery_status),
    checkpointEpoch: epoch(cache.last_checkpoint_epoch, nowEpoch),
    sessionStartEpoch: epoch(cache.session_start_ts, nowEpoch),
    fillPct: (() => {
      const f = num(cache.fill_pct)
      return f !== null && f >= 0 && f <= 100 ? f : null
    })(),
    turnRates: parseTurnRates(cache.turn_cost),
  }
}

/** The quality cache's `turn_cost`: null unless every rate is a positive number. */
export function parseTurnRates(value: unknown): TurnRates | null {
  const tc = toRecord(value)
  const per = tc ? toRecord(tc.per_mtok) : null
  if (!tc || !per) {
    return null
  }
  const rate = (v: unknown) => {
    const n = num(v)
    return n !== null && n > 0 ? n : null
  }
  const input = rate(per.input), cacheRead = rate(per.cache_read), cacheWrite5m = rate(per.cache_write_5m)
  const cacheWrite1h = rate(per.cache_write_1h), output = rate(per.output)
  if (input === null || cacheRead === null || cacheWrite5m === null || cacheWrite1h === null || output === null) {
    return null
  }
  const nonNeg = (v: unknown) => Math.max(0, num(v) ?? 0)
  return {
    input,
    cacheRead,
    cacheWrite5m,
    cacheWrite1h,
    output,
    callsPerMin: nonNeg(tc.calls_per_min),
    lastCallTs: nonNeg(tc.last_call_ts),
    avgOutput: nonNeg(tc.avg_output),
    postCompactCtx: nonNeg(tc.post_compact_ctx),
  }
}

function dailyTokens(daily: unknown): number[] {
  const days = Array.isArray(daily) ? daily.slice(-SAVINGS_DAYS) : []
  const tokens = days.map(entry => Math.max(0, num(toRecord(entry)?.tokens) ?? 0))

  return [...Array<number>(SAVINGS_DAYS - tokens.length).fill(0), ...tokens]
}

function parseSavings(value: unknown): Savings | null {
  const savings = toRecord(value)

  if (!savings) {
    return null
  }

  return {
    sessionTokens: count(savings.session_tokens),
    last30Tokens: count(savings.total_30d_tokens),
    daily: dailyTokens(savings.daily),
  }
}

const HEADLINE_KINDS = ['week', '30d', 'tokens', 'since'] as const

/** A headline's `display`: null when it is not an object or has neither text. */
function parseDisplay(value: unknown): SavingsHeadlineDisplay | null {
  const display = toRecord(value)

  if (!display) {
    return null
  }

  const short = text(display.short) ?? ''
  const long = text(display.long) ?? ''
  const kind = HEADLINE_KINDS.find(k => k === display.kind) ?? null

  return short !== '' || long !== '' ? { kind, short, long, url: text(display.url) } : null
}

/**
 * `savings_headline` from `tokopt status-bar`: absent or malformed reads
 * as null (no pill), a `display` with neither text reads as no display. The
 * numbers are kept for completeness; the band shows only `display`.
 */
export function parseSavingsHeadline(value: unknown): SavingsHeadline | null {
  const headline = toRecord(value)

  if (!headline) {
    return null
  }

  return {
    usd30d: num(headline.usd_30d),
    usdWeek: num(headline.usd_week),
    tokens30d: count(headline.tokens_30d),
    display: parseDisplay(headline.display),
  }
}

/**
 * `counted_headline` from `tokopt status-bar`, reduced to its `display`: the
 * since-install figure the dashboard and the status line lead with. Absent,
 * malformed or text-less reads as null, and the band falls back to the 30-day one.
 */
export function parseCountedHeadline(value: unknown): SavingsHeadlineDisplay | null {
  return parseDisplay(toRecord(value)?.display)
}

const STATES: readonly SavingsState[] = ['fresh', 'stale', 'loading', 'unavailable']

/** `tokopt status-bar --json` stdout, raw text or parsed; null when it is not a JSON object. */
export function parseStatusBar(json: unknown, nowEpoch: number = Date.now() / 1000): StatusBar | null {
  const out = toRecord(json)

  if (!out) {
    return null
  }

  const state = STATES.find(s => s === out.savings_state) ?? 'unavailable'
  const lifetime = out.cache_lifetime === '1h' || out.cache_lifetime === '5m' ? out.cache_lifetime : null
  const lastRequest = num(out.last_request_epoch)
  const checkpoint = num(out.last_checkpoint_epoch)

  return {
    savings: parseSavings(out.savings),
    savingsHeadline: parseSavingsHeadline(toRecord(out.savings)?.savings_headline ?? out.savings_headline),
    // Top level first, like tokopt writes it; the nested copy is the report's shape.
    countedHeadline: parseCountedHeadline(out.counted_headline ?? toRecord(out.savings)?.counted_headline),
    savingsState: state,
    savingsAgeSeconds: num(out.savings_age_s),
    savingsComputedAt: num(toRecord(out.savings)?.computed_at),
    savingsRefreshFailed: out.savings_refresh_failed === true,
    savingsReason: text(out.savings_reason),
    lastRequestEpoch: lastRequest !== null && lastRequest > 0 ? lastRequest : null,
    cacheLifetime: lifetime,
    ...(text(out.cache_model) ? { cacheModel: text(out.cache_model)! } : {}),
    ...(text(toRecord(out.savings)?.keepwarm_note) ? { keepwarmNote: text(toRecord(out.savings)?.keepwarm_note)! } : {}),
    compactWindow: (() => {
      const n = num(toRecord(out.compactWindow)?.tokens)
      return n !== null && n > 0 ? Math.floor(n) : null
    })(),
    tunedWindow: resolvedWindow(num(toRecord(out.compactWindow)?.tuned)),
    checkpointEpoch: checkpoint !== null && checkpoint > 0 ? checkpoint : null,
    earlierCheckpoint: parseEarlier(out.earlier_checkpoint),
    compactions: (() => {
      const n = num(out.compactions)
      return n !== null && n >= 0 ? Math.floor(n) : null
    })(),
    quality: 'quality' in out ? parseQualityCache(out.quality, nowEpoch) : undefined,
  }
}

function parseEarlier(value: unknown): EarlierCheckpoint {
  const rec = toRecord(value)
  const at = rec ? num(rec.epoch) : null
  return rec && at !== null && at > 0 ? { epoch: at, about: text(rec.about) } : null
}

function limit(limits: unknown, kind: string): Limit | null {
  if (!Array.isArray(limits)) {
    return null
  }

  const found = limits.map(toRecord).find(entry => entry?.kind === kind)
  const percentUsed = num(found?.percentUsed)

  return found && percentUsed !== null ? { percentUsed, resetsAt: text(found.resetsAt) } : null
}

const HOST_SCI = /^[+-]?(\d+(\.\d*)?|\.\d+)[eE][+-]?\d+$/
const HOST_GROUPED = /^[+-]?\d{1,3}([_,\u00A0\u202F ])\d{3}(?:\1\d{3})*$/

/** Claude Code's env integer parse (Dd/FOo): scientific notation and thousand separators, then a decimal prefix. */
function hostParseInt(raw: string): number {
  const text = raw.trim()
  if (text.length <= 32) {
    if (HOST_SCI.test(text)) {
      const n = Number(text)
      return Number.isInteger(n) ? n : Number.NaN
    }
    if (HOST_GROUPED.test(text)) return Number.parseInt(text.replace(/[_,\u00A0\u202F ]/g, ''), 10)
  }
  return Number.parseInt(text, 10)
}

/**
 * Match Claude Code's CLAUDE_CODE_AUTO_COMPACT_WINDOW handling: an invalid value (NaN or <= 0) is IGNORED
 * (null), a valid one is capped at 1M and floored at 100K. Shared vectors: tests/fixtures/compact_window_env_vectors.json.
 */
function compactWindow(value: unknown): number | null {
  if (typeof value !== 'string' || value.trim() === '') return null
  // "400k" and "1M" count since Claude Code 2.1.304; on an older one the status command's smaller reading wins.
  const suffixed = /^\+?(\d+(?:\.\d+)?)([km])$/i.exec(value.trim())
  const window = suffixed ? Math.floor(Number(suffixed[1]) * (suffixed[2]!.toLowerCase() === 'k' ? 1_000 : 1_000_000)) : hostParseInt(value)
  return Number.isNaN(window) || window <= 0 ? null : Math.max(100_000, Math.min(1_000_000, window))
}

/** Token Optimizer's own resolved window (settings or /autocompact): a number, within the same bounds. */
function resolvedWindow(value: number | null | undefined): number | null {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.max(100_000, Math.min(1_000_000, Math.floor(value))) : null
}

/** The smaller of the raw env override and the resolved window; null when neither applies. */
export function smallerCompactWindow(env: unknown, resolved?: number | null): number | null {
  const all = [compactWindow(env), resolvedWindow(resolved)].filter((n): n is number => n !== null)
  return all.length > 0 ? Math.min(...all) : null
}

/**
 * `$.session.usage()`'s `{ context, rateLimits }`; anything missing reads as null.
 * A smaller auto-compaction ceiling (the raw env value, or the window Token Optimizer resolved
 * from settings) changes both the window and its fill. With neither, Claude Code's own window
 * (`tuned`) counts, but never for a session already past it: that one does not compact there.
 */
export function parseUsage(usage: unknown, autoCompactWindow?: unknown, resolved?: number | null, tuned?: number | null): UsageView {
  const all = toRecord(usage)
  const context = toRecord(all?.context)
  const tokens = num(context?.tokens)
  const reportedWindow = num(context?.window)
  const window = reportedWindow !== null && reportedWindow > 0 ? reportedWindow : null
  const ceiling = smallerCompactWindow(autoCompactWindow, resolved) ?? (tuned != null && tokens !== null && tokens <= tuned ? tuned : null)
  const reduced = window !== null && ceiling !== null && ceiling < window
  const effectiveWindow = reduced ? ceiling : window
  const calculated = reduced && ceiling !== null && tokens !== null && tokens >= 0 ? (tokens / ceiling) * 100 : null
  const percent = reduced
    ? num(calculated)
    : num(context?.percent) ?? (tokens !== null && reportedWindow ? (tokens / reportedWindow) * 100 : null)

  return {
    contextPercent: percent,
    contextTokens: tokens,
    contextWindow: effectiveWindow,
    ...(reduced ? { contextWindowReduced: true, contextModelWindow: window } : {}),
    fiveHour: limit(all?.rateLimits, 'five_hour'),
    week: limit(all?.rateLimits, 'seven_day'),
    startedAtMs: (() => {
      const at = num(all?.startedAt)
      return at !== null && at > 0 ? at : null
    })(),
  }
}

function trimSlash(path: string): string {
  return path.replace(/[\\/]+$/, '')
}

/**
 * Where to look for the binary, in order: every `token-optimizer@<market>`
 * install in `~/.claude/plugins/installed_plugins.json`, newest first, then
 * the script install `~/.claude/token-optimizer`. The caller picks among them.
 * `claudeDir`: the Claude folder (CLAUDE_CONFIG_DIR, else ~/.claude).
 */
export function resolveTokenOptimizerRoot(installedPluginsJson: unknown, claudeDir: string): TokenOptimizerRoot[] {
  const plugins = toRecord(toRecord(installedPluginsJson)?.plugins)
  const installs: { path: string; updated: number }[] = []

  for (const [id, entries] of Object.entries(plugins ?? {})) {
    if (!id.startsWith('token-optimizer@') || !Array.isArray(entries)) {
      continue
    }

    for (const entry of entries) {
      const record = toRecord(entry)
      const path = text(record?.installPath)

      if (path) {
        const updated = Date.parse(text(record?.lastUpdated) ?? '')
        installs.push({ path: trimSlash(path), updated: Number.isNaN(updated) ? 0 : updated })
      }
    }
  }

  const roots = installs.sort((a, b) => b.updated - a.updated).map(({ path }) => tokenOptimizerRoot(path))

  if (claudeDir) {
    roots.push(tokenOptimizerRoot(`${trimSlash(claudeDir)}/token-optimizer`))
  }

  return roots.filter((root, i) => roots.findIndex(other => other.dir === root.dir) === i)
}
