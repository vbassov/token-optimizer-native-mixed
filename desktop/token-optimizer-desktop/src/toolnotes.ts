// Notes under tool rows: what Token Optimizer did to a tool call, said in one
// dim line under its row. Pure.
//
// The hooks (tokopt, Go) append one JSON line per changed call to
// `<snapshot dir>/tool-notes/<safe session id>.jsonl` (tokopt/internal/quality/
// toolnotes.go); the mod matches a line to a row by `tool_use_id`. The names on
// disk are snake_case, the ones here camelCase.
import type { ToolNote, ToolNoteKind } from './contracts.ts'
import { usdLabel } from './turncost.ts'

export type { ToolNote, ToolNoteKind } from './contracts.ts'

/** A result this big (tokens) earns a warning line under its Read row. */
export const BIG_READ_TOKENS = 20_000

const KINDS: readonly string[] = ['skeleton', 'reread', 'delta', 'bash_compress']

/** Result blocks whose strings are encoded bytes, not text. */
const NON_TEXT: readonly string[] = ['image', 'pdf', 'document']

const isRecord = (v: unknown): v is Record<string, unknown> => v !== null && typeof v === 'object' && !Array.isArray(v)

/**
 * The notes of one file, by tool_use_id. The last line for an id wins; a line
 * that is torn (a write cut off), not JSON or not a note is skipped.
 */
export function parseToolNotes(text: string): Map<string, ToolNote> {
  const notes = new Map<string, ToolNote>()
  for (const raw of text.split('\n')) {
    const line = raw.trim()
    if (line === '') continue
    let value: unknown
    try {
      value = JSON.parse(line)
    } catch {
      continue
    }
    if (!isRecord(value)) continue
    const id = value.tool_use_id
    const kind = value.kind
    if (typeof id !== 'string' || id === '' || typeof kind !== 'string' || !KINDS.includes(kind)) continue
    const tokens = value.tokens
    const ts = value.ts
    notes.set(id, {
      toolUseId: id,
      kind: kind as ToolNoteKind,
      tokens: typeof tokens === 'number' && Number.isFinite(tokens) && tokens > 0 ? tokens : 0,
      original: typeof value.original === 'string' ? value.original : '',
      ts: typeof ts === 'number' && Number.isFinite(ts) ? ts : 0,
    })
  }
  return notes
}

/** 850, 12.4k, 45k, 1.5M. */
export function figure(n: number): string {
  const trim = (s: string) => s.replace(/\.0$/, '')
  if (n < 1000) return String(Math.round(n))
  if (n < 999_950) return `${trim((n / 1000).toFixed(1))}k`
  return `${trim((n / 1e6).toFixed(1))}M`
}

/** One row's note: what was done, and what it kept out of context when that is known. */
export function noteLine(n: ToolNote): string {
  const has = n.tokens > 0
  switch (n.kind) {
    case 'skeleton':
      return `✂ structure only${has ? ` · ${figure(n.tokens)} tokens kept out` : ''}`
    case 'reread':
      return `↺ already read, unchanged${has ? ` · ${figure(n.tokens)} tokens saved` : ''}`
    case 'delta':
      return `Δ only what changed${has ? ` · ${figure(n.tokens)} tokens saved` : ''}`
    case 'bash_compress':
      return `⇣ output compressed${has ? ` · ${figure(n.tokens)} tokens kept out` : ''}${n.original !== '' ? ' · original kept' : ''}`
  }
}

/** A tool group's line: how many of its calls were trimmed. Null when none were. */
export function groupLine(notes: readonly ToolNote[], total: number): string | null {
  if (notes.length === 0) return null
  const kept = notes.reduce((sum, n) => sum + n.tokens, 0)
  return `✂ Token Optimizer: ${notes.length} of ${Math.max(total, notes.length)} trimmed${kept > 0 ? ` · ${figure(kept)} tokens kept out` : ''}`
}

/**
 * The warning under a Read that put a lot into context: its size, and what each
 * later call pays to carry it (at the cache-read rate, USD per million tokens).
 * Null under BIG_READ_TOKENS. The cost is left out when the rate is unknown or
 * the sum is under half a cent.
 */
export function bigReadLine(tokens: number, perMtokCacheRead: number): string | null {
  if (!Number.isFinite(tokens) || tokens < BIG_READ_TOKENS) return null
  const usd = Number.isFinite(perMtokCacheRead) && perMtokCacheRead > 0 ? (tokens * perMtokCacheRead) / 1e6 : 0
  return `⚠ ${figure(tokens)} tokens entered context${usd >= 0.005 ? ` · each later call ≈ ${usdLabel(usd)} more` : ''}`
}

/**
 * Tokens a tool result carries, as a quarter of its text: a Read's file
 * content when it has one, else every string in the result (a few levels deep).
 * Only text counts: the base64 of an image or PDF Read (`file.base64`, an
 * `image` / `pdf` / `document` block) is no text, so such a result adds nothing.
 */
export function outputTokens(output: unknown): number {
  if (isRecord(output) && isRecord(output.file) && typeof output.file.content === 'string') return Math.round(output.file.content.length / 4)
  let chars = 0
  let seen = 0
  const walk = (v: unknown, depth: number): void => {
    if (++seen > 200) return
    if (typeof v === 'string') chars += v.length
    else if (depth < 4 && Array.isArray(v)) for (const item of v) walk(item, depth + 1)
    else if (depth < 4 && isRecord(v)) {
      if (typeof v.type === 'string' && NON_TEXT.includes(v.type)) return
      for (const [key, item] of Object.entries(v)) if (key !== 'base64' && key !== 'type') walk(item, depth + 1)
    }
  }
  walk(output, 0)
  return Math.round(chars / 4)
}

/** The notes file's name: the session id as Token Optimizer files it (`toolNotesSafeID`: [a-zA-Z0-9_-], else "unknown"). */
export function toolNotesFileName(sessionId: string): string {
  const safe = sessionId.replace(/[^a-zA-Z0-9_-]/g, '')
  return `${safe === '' ? 'unknown' : safe}.jsonl`
}

const trimSlash = (path: string): string => path.replace(/[\\/]+$/, '')
const isAbsolute = (path: string): boolean => path.startsWith('/') || /^[A-Za-z]:[\\/]/.test(path)

/**
 * Where Token Optimizer's snapshot folder may be, most certain first (as
 * `platform.SnapshotDir` resolves it): TOKEN_OPTIMIZER_SNAPSHOT_DIR, the data
 * folder of TOKEN_OPTIMIZER_PLUGIN_DATA, the data folder of each installed
 * `token-optimizer@<marketplace>` under `<claude>/plugins/data`, then the script
 * install's `<claude>/_backups/token-optimizer`. The caller takes the first
 * that holds the notes file.
 */
export function snapshotDirs(args: { claudeDir: string; registry: string; snapshotEnv?: string; pluginDataEnv?: string }): string[] {
  const out: string[] = []
  const add = (dir: string) => {
    if (dir !== '' && !out.includes(dir)) out.push(dir)
  }
  const snapshot = trimSlash((args.snapshotEnv ?? '').trim())
  if (isAbsolute(snapshot)) add(snapshot)
  const pluginData = trimSlash((args.pluginDataEnv ?? '').trim())
  if (isAbsolute(pluginData)) add(`${pluginData}/data`)
  const claude = trimSlash(args.claudeDir)
  if (claude !== '') {
    let plugins: unknown
    try {
      plugins = (JSON.parse(args.registry) as { plugins?: unknown } | null)?.plugins
    } catch {
      plugins = null
    }
    const names = isRecord(plugins)
      ? Object.keys(plugins).filter(id => id.startsWith('token-optimizer@')).map(id => id.slice('token-optimizer@'.length)).filter(m => /^[A-Za-z0-9._-]+$/.test(m)).sort()
      : []
    for (const mkt of names) add(`${claude}/plugins/data/token-optimizer-${mkt}/data`)
    add(`${claude}/_backups/token-optimizer`)
  }
  return out
}
