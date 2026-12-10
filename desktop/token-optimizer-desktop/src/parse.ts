// Token Optimizer's files and the engine's usage, read into the band's shapes.
// Pure and forgiving: a half-written or foreign file reads as nothing
// rather than throwing, so one bad read never blanks the band.
import type { Limit, Quality, Savings, SavingsHeadline } from './contracts.ts'

/** How fresh `tokopt status-bar`'s savings are. */
export type SavingsState = 'fresh' | 'stale' | 'loading' | 'unavailable'

/** The last measured cache-write lifetime on the main thread. */
export type CacheLifetime = '1h' | '5m'

/** `tokopt status-bar --json`, reduced to what the band uses. Epochs in seconds. */
export type StatusBar = {
  savings: Savings | null
  /** The shared savings headline; null on installs that predate it. */
  savingsHeadline: SavingsHeadline | null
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
  checkpointEpoch: number | null
  /** The earlier session's checkpoint Token Optimizer flagged as resumable for this one. */
  earlierCheckpoint: EarlierCheckpoint
  /** Compactions counted in the transcript; the quality cache can lag one. */
  compactions: number | null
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
  /** `native/bin/tokopt.exe` inside it. The install's first hook downloads it, so it may not exist yet. */
  exe: string
}

export function tokenOptimizerRoot(dir: string): TokenOptimizerRoot {
  const clean = trimSlash(dir)
  return { dir: clean, exe: `${clean}/native/bin/tokopt.exe` }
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

const SHA256_K = [
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]

/** SHA-256 of a string's UTF-8 bytes, as hex. The engine offers no crypto. */
function sha256Hex(input: string): string {
  const bytes: number[] = []
  for (const ch of input) {
    const c = ch.codePointAt(0)!
    if (c < 0x80) bytes.push(c)
    else if (c < 0x800) bytes.push(0xc0 | (c >> 6), 0x80 | (c & 63))
    else if (c < 0x10000) bytes.push(0xe0 | (c >> 12), 0x80 | ((c >> 6) & 63), 0x80 | (c & 63))
    else bytes.push(0xf0 | (c >> 18), 0x80 | ((c >> 12) & 63), 0x80 | ((c >> 6) & 63), 0x80 | (c & 63))
  }
  const bits = bytes.length * 8
  bytes.push(0x80)
  while (bytes.length % 64 !== 56) bytes.push(0)
  for (let i = 7; i >= 0; i--) bytes.push(i >= 4 ? Math.floor(bits / 2 ** (8 * i)) & 0xff : (bits >>> (8 * i)) & 0xff)

  let h = [0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19]
  const w: number[] = []
  const at = (list: readonly number[], i: number) => list[i] ?? 0
  const rotr = (x: number, n: number) => (x >>> n) | (x << (32 - n))
  for (let off = 0; off < bytes.length; off += 64) {
    for (let i = 0; i < 16; i++) {
      const j = off + i * 4
      w[i] = (at(bytes, j) << 24) | (at(bytes, j + 1) << 16) | (at(bytes, j + 2) << 8) | at(bytes, j + 3)
    }
    for (let i = 16; i < 64; i++) {
      const x = at(w, i - 15)
      const y = at(w, i - 2)
      const s0 = rotr(x, 7) ^ rotr(x, 18) ^ (x >>> 3)
      const s1 = rotr(y, 17) ^ rotr(y, 19) ^ (y >>> 10)
      w[i] = (at(w, i - 16) + s0 + at(w, i - 7) + s1) | 0
    }
    let [a, b, c, d, e, f, g, k] = h.map(v => v | 0) as [number, number, number, number, number, number, number, number]
    for (let i = 0; i < 64; i++) {
      const t1 = (k + (rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25)) + ((e & f) ^ (~e & g)) + at(SHA256_K, i) + at(w, i)) | 0
      const t2 = ((rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22)) + ((a & b) ^ (a & c) ^ (b & c))) | 0
      k = g; g = f; f = e; e = (d + t1) | 0; d = c; c = b; b = a; a = (t1 + t2) | 0
    }
    const add = [a, b, c, d, e, f, g, k]
    h = h.map((v, i) => (v + at(add, i)) | 0)
  }
  return h.map(x => (x >>> 0).toString(16).padStart(8, '0')).join('')
}

/**
 * The `transcript_hash` Token Optimizer stores in a quality cache (Go
 * ptQTranscriptHash): separators as "/", ASCII letters lower-cased (Windows
 * paths compare without case), SHA-256, the first 32 hex digits.
 */
export function transcriptHash(path: string): string {
  return sha256Hex(path.replace(/\\/g, '/').replace(/[A-Z]/g, c => c.toLowerCase())).slice(0, 32)
}

/**
 * A `quality-cache-<session>.json`, raw text or parsed. Resource health is the
 * score when present (it is what Token Optimizer headlines), else the legacy
 * score; null when neither is a number. With `transcriptHash`, a cache that
 * does not carry that hash (another transcript of the same name) is null too.
 */
export function parseQualityCache(json: unknown, nowEpoch: number, transcriptHash?: string): Quality | null {
  const cache = toRecord(json)

  if (!cache || (transcriptHash !== undefined && cache.transcript_hash !== transcriptHash)) {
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

const HEADLINE_KINDS = ['week', '30d', 'tokens'] as const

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

  const display = toRecord(headline.display)
  const short = display ? text(display.short) ?? '' : ''
  const long = display ? text(display.long) ?? '' : ''
  const kind = HEADLINE_KINDS.find(k => k === display?.kind) ?? null

  return {
    usd30d: num(headline.usd_30d),
    usdWeek: num(headline.usd_week),
    tokens30d: count(headline.tokens_30d),
    display: display && (short !== '' || long !== '') ? { kind, short, long, url: text(display.url) } : null,
  }
}

const STATES: readonly SavingsState[] = ['fresh', 'stale', 'loading', 'unavailable']

/** `tokopt status-bar --json` stdout, raw text or parsed; null when it is not a JSON object. */
export function parseStatusBar(json: unknown): StatusBar | null {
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
    checkpointEpoch: checkpoint !== null && checkpoint > 0 ? checkpoint : null,
    earlierCheckpoint: parseEarlier(out.earlier_checkpoint),
    compactions: (() => {
      const n = num(out.compactions)
      return n !== null && n >= 0 ? Math.floor(n) : null
    })(),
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
  const window = hostParseInt(value)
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
 * from settings) changes both the window and its fill.
 */
export function parseUsage(usage: unknown, autoCompactWindow?: unknown, resolved?: number | null): UsageView {
  const all = toRecord(usage)
  const context = toRecord(all?.context)
  const tokens = num(context?.tokens)
  const reportedWindow = num(context?.window)
  const window = reportedWindow !== null && reportedWindow > 0 ? reportedWindow : null
  const ceiling = smallerCompactWindow(autoCompactWindow, resolved)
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
