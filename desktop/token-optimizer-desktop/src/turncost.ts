// What the next API call costs, and whether compacting now is cheaper than
// carrying on. Pure. The terminal status line (skills/token-optimizer/scripts/
// statusline.js, turnCostSegment) holds a copy of this arithmetic because it
// cannot import TypeScript: keep the two in step.
//
// Inputs: the session model's rates and recent rhythm from Token Optimizer's
// quality cache (`turn_cost`, written by the hooks from their incremental
// transcript reads), plus the live context size and the prompt-cache state.

/** The quality cache's `turn_cost` block, parsed. Rates are USD per million tokens. */
export type TurnRates = {
  input: number
  cacheRead: number
  cacheWrite5m: number
  cacheWrite1h: number
  output: number
  /** Main-thread calls per minute over the last half hour of activity; 0 when unknown. */
  callsPerMin: number
  /** When the last call happened (epoch seconds), 0 when unknown. */
  lastCallTs: number
  /** Average output tokens of the recent calls. */
  avgOutput: number
  /** Context right after this session's last compaction; 0 when none seen. */
  postCompactCtx: number
}

/** How far ahead the compaction advice looks. */
export const HORIZON_MIN = 15
/** The rhythm is stale once the last call is this old: no advice. */
const IDLE_S = 10 * 60
/** No advice below this context: the saving is too small to be worth a summary. */
const ADVICE_FROM_CTX = 150_000
/** Compacting must beat carrying on by this share, so the hint does not flicker. */
const MARGIN = 0.2

/** The context after a compaction: the session's last measured one, else a tenth of now (at least 30k). */
export function postCompactEstimate(ctx: number, r: TurnRates): number {
  return r.postCompactCtx > 0 ? r.postCompactCtx : Math.max(30_000, Math.round(ctx * 0.1))
}

/**
 * The next call: the context read from the cache when it is warm, written to it
 * when cold (at the rate of the cache's lifetime), plus the recent output.
 */
export function nextCallUsd(ctx: number, warm: boolean, lifetimeS: number, r: TurnRates): number {
  const inRate = warm ? r.cacheRead : lifetimeS >= 3600 ? r.cacheWrite1h : r.cacheWrite5m
  return (ctx * inRate + r.avgOutput * r.output) / 1e6
}

/**
 * Dollars compacting now saves over the next HORIZON_MIN minutes at the
 * session's recent rhythm, or null when it does not (or cannot be judged).
 * Carrying on: every call re-reads today's context. Compacting: one call that
 * reads it and writes a summary, a cache write of the smaller context, then
 * every call reads the smaller one.
 */
export function compactSavingUsd(ctx: number, nowS: number, r: TurnRates): number | null {
  if (ctx < ADVICE_FROM_CTX || r.callsPerMin <= 0 || r.lastCallTs <= 0 || nowS - r.lastCallTs > IDLE_S) return null
  const calls = r.callsPerMin * HORIZON_MIN
  if (calls < 2) return null
  const post = postCompactEstimate(ctx, r)
  if (post >= ctx) return null
  const summary = Math.min(20_000, post)
  const carryOn = (calls * ctx * r.cacheRead) / 1e6
  const compact = (ctx * r.cacheRead + summary * r.output + post * r.cacheWrite5m + calls * post * r.cacheRead) / 1e6
  return compact < carryOn * (1 - MARGIN) ? carryOn - compact : null
}

/** 650k, 1.2M, 42k. */
export function ctxLabel(tokens: number): string {
  if (tokens >= 1e6) return `${(tokens / 1e6).toFixed(tokens >= 1e7 ? 0 : 1)}M`
  return `${Math.round(tokens / 1000)}k`
}

/** $0.33, $1.2, $12. */
export function usdLabel(usd: number): string {
  if (usd < 1) return `$${usd.toFixed(2)}`
  if (usd < 10) return `$${usd.toFixed(1)}`
  return `$${Math.round(usd)}`
}
