// Which built-in tools wait behind ToolSearch in a conversation. Pure: hooks/tool-loading.ts is the engine side.
//
// The flush worker (tokopt/internal/hooks/misc/tool_loading_windows.go) writes tool-loading.json:
// the tools this person carried in every request and hardly ever called.
//
// Invariants:
//   - a tool is only moved behind ToolSearch, never removed, and never one in KEEP
//   - a conversation keeps the tools it began with: its receipt says which were moved, and one
//     that already has an answer and no receipt is left alone (another tool list would rewrite
//     its whole prompt cache)
//   - anything unreadable leaves Claude Code's own tool list

/** Tools that stay in front whatever the policy says (tlKeep in the Go file). */
export const KEEP: ReadonlySet<string> = new Set(['Bash', 'Read', 'Edit', 'Write', 'Skill', 'ToolSearch', 'ReadNotifications', 'StructuredOutput'])
export const POLICY_FILE = 'tool-loading.json'
export const RECEIPT_DIR = 'tool-loading-receipts'
/** Older evidence no longer speaks for the person. */
export const POLICY_MAX_AGE_S = 45 * 86_400
export const MAX_TOOLS = 400

const TOOL_NAME = /^[A-Za-z][A-Za-z0-9_-]{0,199}$/

function parse(raw: string): Record<string, unknown> | null {
  try {
    const data: unknown = JSON.parse(raw)
    return typeof data === 'object' && data !== null && (data as { v?: unknown }).v === 1 ? data as Record<string, unknown> : null
  } catch {
    return null
  }
}

function toolNames(value: unknown): string[] | null {
  if (!Array.isArray(value) || value.length > MAX_TOOLS) return null
  if (!value.every((name): name is string => typeof name === 'string' && TOOL_NAME.test(name))) return null
  return value.filter(name => !KEEP.has(name) && !name.startsWith('mcp__'))
}

/** The tools a policy file moves; empty for anything malformed, stale or from the future. */
export function parsePolicy(raw: string, nowS: number): string[] {
  const data = parse(raw)
  const built = data?.built_at
  if (typeof built !== 'number' || !Number.isFinite(built) || nowS - built > POLICY_MAX_AGE_S || built - nowS > 86_400) return []
  return toolNames(data?.tools) ?? []
}

export const receipt = (tools: readonly string[]): string => JSON.stringify({ v: 1, tools })

/** The tools moved when this conversation began, or null when the file does not say. */
export function parseReceipt(raw: string): string[] | null {
  return toolNames(parse(raw)?.tools)
}

const ANNOUNCES = /deferred tools are now available via ToolSearch/

/**
 * The announcement with `names` added to its list. Claude Code builds the first list of a
 * conversation before it asks where each tool goes, so moved tools are missing from it and
 * would be named only one request later. Unknown wording comes back unchanged.
 */
export function announce(text: string, names: readonly string[]): string {
  const lines = text.split('\n')
  const head = lines.findIndex(line => ANNOUNCES.test(line))
  if (head < 0) return text
  let end = head + 1
  while (end < lines.length && lines[end] !== '' && !lines[end]!.startsWith('<')) end += 1
  const listed = new Set(lines.slice(head + 1, end).map(line => line.split(':', 1)[0]))
  const missing = [...new Set(names)].filter(name => !listed.has(name)).sort()
  return missing.length ? [...lines.slice(0, end), ...missing, ...lines.slice(end)].join('\n') : text
}
