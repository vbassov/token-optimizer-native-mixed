// The band's two sizes, and what the slim line's right end earns. Pure.
import type { IconName } from './icons.ts'
import type { Action, Run, Sentence, Tone } from './ladder.ts'

export type BandSize = 'slim' | 'full'

/** The env default: 'slim' slims, anything else (or unset) is the full band. */
export function envSize(value: string | undefined): BandSize {
  return (value ?? '').trim().toLowerCase() === 'slim' ? 'slim' : 'full'
}

/** A stored choice: only the two real sizes count; anything else is nothing stored. */
export function storedSize(value: unknown): BandSize | null {
  return value === 'slim' || value === 'full' ? value : null
}

/** The slim line's right end: an icon for a sentence that asks for something (its button lives on a mark's card), its text when it warns, or nothing. */
export type SlimSide =
  | { kind: 'action'; icon: IconName; tone: Tone; action: Action }
  | { kind: 'warn'; icon: IconName; tone: Tone; runs: Run[] }
  | { kind: 'none' }

/** What the slim line keeps at a given width (RF4): it is one line that never wraps, and its `↗` link always shows. */
export type SlimFit = {
  /** The word after each mark's figure. */
  labels: boolean
  /** The green savings text. */
  savings: boolean
  /** A warning sentence's words beside its icon; off, the icon alone (its alt text says it). */
  sentence: boolean
  /** Even stripped, the marks do not fit: they go in a container that shrinks and clips, the lead and the link never do. */
  clip: boolean
}

export type SlimFitInput = {
  /** The band's `bodyColumns`; unknown means no limit. */
  columns: number | undefined
  marks: { value: string; label: string }[]
  savings: string | null
  /** The words of a warning sentence with no button (an icon always stands before them); null when there is none. */
  sentence: string | null
  /** Whether an icon stands for a sentence that has a button, with no words. */
  sentenceIcon: boolean
  /** The dashboard progress text beside the link; null when none. */
  status: string | null
}

// Cell estimates for the slim line: Clawd with the arrow and size buttons, a mark's picture, the link, a gap.
const LEAD_CELLS = 11
const ICON_CELLS = 3
const LINK_CELLS = 3
const GAP_CELLS = 2
const FRAME_CELLS = 2

/**
 * What to take off the slim line, in order, until it fits `bodyColumns`: the mark words (the figure and the
 * picture stay), then the savings text, then a warning's words (its icon stays), and last the marks themselves
 * clip. `↗` and the lead are never touched.
 */
export function slimFit(i: SlimFitInput): SlimFit {
  const avail = i.columns === undefined ? Infinity : i.columns - FRAME_CELLS
  const width = (labels: boolean, savings: boolean, sentence: boolean): number => {
    const marks = i.marks.reduce((n, m) => n + ICON_CELLS + 1 + m.value.length + (labels ? 1 + m.label.length : 0), 0)
    const hasSentence = i.sentence !== null || i.sentenceIcon
    const items = 1 + i.marks.length + (savings && i.savings !== null ? 1 : 0) + (hasSentence ? 1 : 0) + (i.status !== null ? 1 : 0) + 1
    return (
      LEAD_CELLS + marks + LINK_CELLS +
      (savings && i.savings !== null ? i.savings.length : 0) +
      (hasSentence ? ICON_CELLS + (sentence && i.sentence !== null ? 1 + i.sentence.length : 0) : 0) +
      (i.status !== null ? i.status.length : 0) +
      GAP_CELLS * (items - 1)
    )
  }
  const steps: [boolean, boolean, boolean][] = [
    [true, true, true],
    [false, true, true],
    [false, false, true],
    [false, false, false],
  ]
  for (const [labels, savings, sentence] of steps) {
    if (width(labels, savings, sentence) <= avail) return { labels, savings, sentence, clip: false }
  }
  return { labels: false, savings: false, sentence: false, clip: true }
}

export function slimSide(say: Sentence): SlimSide {
  // The sentence's own button first: it is the one thing worth a press.
  if (say.action !== null) return { kind: 'action', icon: say.icon, tone: say.tone, action: say.action }
  // No button but not calm: the sentence itself. Only a good tone is calm here.
  if (say.tone !== 'good') return { kind: 'warn', icon: say.icon, tone: say.tone, runs: say.runs }
  return { kind: 'none' }
}
