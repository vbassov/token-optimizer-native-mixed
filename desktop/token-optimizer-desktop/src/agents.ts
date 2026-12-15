// What a subagent costs, said on its row, and when to warn that one has run
// away. Pure. The figures are the engine's own estimate (`AgentInfo.cost`,
// `$.session.usage().cost`), not the bill.

/** A subagent costing more than this (USD) is flagged; TOKEN_OPTIMIZER_STATUS_AGENT_WARN_USD changes it. */
export const AGENT_WARN_USD = 10

/** What the row knows of one agent. `usd` is null (or 0) until its first priced request. */
export type AgentCost = { model: string | null; usd: number | null; unknownPrice: boolean }

export type AgentWords = { model: string | null; cost: string | null; warn: string | null }

/** 'claude-opus-5-5' -> 'opus'. An id with no family in it is kept as it is; nothing is null. */
export function shortModel(id: string | undefined): string | null {
  const text = (id ?? '').trim()
  if (text === '') return null
  return /(opus|sonnet|haiku)/i.exec(text)?.[1]?.toLowerCase() ?? text
}

/**
 * The words for one agent's row. A cost that is unknown (null, 0 before the
 * first request, NaN, or priced at another model's rates) is no figure and no
 * warning, never "$0.00". The warning is the ceiling first, then "more than the
 * main session" (`mainUsd`: null or 0 when not known, which compares nothing).
 */
export function agentLine(a: AgentCost, mainUsd: number | null, ceilingUsd: number): AgentWords {
  const usd = a.usd
  if (usd === null || a.unknownPrice || !Number.isFinite(usd) || usd <= 0) return { model: a.model, cost: null, warn: null }
  let warn: string | null = null
  if (usd > ceilingUsd) warn = `over $${ceilingUsd}`
  else if (mainUsd !== null && Number.isFinite(mainUsd) && mainUsd > 0 && usd > mainUsd) warn = 'already costs more than the main session'
  // Under half a cent `toFixed(2)` would say "$0.00": a priced agent is never shown as free.
  return { model: a.model, cost: usd < 0.005 ? 'under $0.01' : `$${usd.toFixed(2)}`, warn }
}

/**
 * The main loop's own cost: the session's total (which holds its agents', so
 * says `AgentInfo.cost`) less what each agent cost. Null when the total is not
 * known; never below zero.
 */
export function mainCost(sessionUsd: number | null | undefined, agentUsd: readonly (number | null | undefined)[]): number | null {
  if (typeof sessionUsd !== 'number' || !Number.isFinite(sessionUsd)) return null
  let agents = 0
  for (const usd of agentUsd) if (typeof usd === 'number' && Number.isFinite(usd) && usd > 0) agents += usd
  return Math.max(0, sessionUsd - agents)
}

/** TOKEN_OPTIMIZER_STATUS_AGENT_WARN_USD: a positive number, else the default. */
export function warnCeiling(value: string | undefined): number {
  const n = Number((value ?? '').trim())
  return (value ?? '').trim() !== '' && Number.isFinite(n) && n > 0 ? n : AGENT_WARN_USD
}
