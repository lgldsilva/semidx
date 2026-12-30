import { useState } from 'react'
import type { SearchHit } from '../../api'
import { Button } from '../../components/Button'
import { Card } from '../../components/Card'
import { Checkbox } from '../../components/Input'
import { cx } from '../../lib/cx'
import { contextMarkdown } from './contextMarkdown'

type Format = 'references' | 'snippets'

const COPY_FAILED =
  'Copy failed — the browser blocked the clipboard. Select the preview text and copy it manually.'

export interface SelectionBarProps {
  /** Selected hits, in result order. */
  hits: readonly SearchHit[]
  /** The search query; offered as an optional inclusion. */
  query: string
  /** Project for hits that carry none (single-project searches). */
  fallbackProject?: string
  onClear: () => void
}

/** A write can outlive the selection. Keep its lock while the controls are hidden. */
export function SelectionBar(props: SelectionBarProps) {
  const [pending, setPending] = useState(false)
  if (props.hits.length === 0) return null

  async function write(text: string) {
    setPending(true)
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      return false
    } finally {
      setPending(false)
    }
  }

  return <ActiveSelectionBar selection={props} pending={pending} write={write} />
}

interface ActiveSelectionProps {
  selection: SelectionBarProps
  pending: boolean
  write: (text: string) => Promise<boolean>
}

/**
 * The preview is exactly what the clipboard receives: the user picks the
 * format first, and Copy always writes the text on screen. References are the
 * default; snippets appear only on request, and the query only when ticked.
 */
function ActiveSelectionBar({ selection, pending, write }: ActiveSelectionProps) {
  const { hits, query, fallbackProject, onClear } = selection
  const [includeQuery, setIncludeQuery] = useState(false)
  const [format, setFormat] = useState<Format>('references')
  const [outcome, setOutcome] = useState<{ text: string; ok: boolean } | null>(null)

  const text = contextMarkdown(hits, {
    query: includeQuery ? query : undefined,
    includeContent: format === 'snippets',
    fallbackProject,
  })
  const verdict = outcome?.text === text ? outcome.ok : null

  async function copy() {
    setOutcome(null)
    const ok = await write(text)
    setOutcome({ text, ok })
  }

  const rows = Math.min(12, Math.max(3, text.split('\n').length))
  const radio = 'size-4 cursor-pointer accent-accent disabled:cursor-not-allowed'

  return (
    <section aria-label="Selected results" className="my-3.5">
      <Card>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="text-sm font-medium">{hits.length} selected</span>
          <Button variant="link" size="sm" onClick={onClear}>
            Clear selection
          </Button>
        </div>
        <Checkbox
          className="mt-2"
          label="Include query"
          checked={includeQuery}
          disabled={pending || !query}
          onChange={(e) => setIncludeQuery(e.target.checked)}
        />
        <fieldset className="mt-2 flex flex-wrap items-center gap-x-4 gap-y-1 border-0 p-0 text-sm font-normal">
          <legend className="p-0 text-xs text-muted">Format</legend>
          <label className="flex cursor-pointer items-center gap-2">
            <input
              type="radio"
              name="selection-format"
              className={radio}
              checked={format === 'references'}
              disabled={pending}
              onChange={() => setFormat('references')}
            />
            References
          </label>
          <label className="flex cursor-pointer items-center gap-2">
            <input
              type="radio"
              name="selection-format"
              className={radio}
              checked={format === 'snippets'}
              disabled={pending}
              onChange={() => setFormat('snippets')}
            />
            With snippets
          </label>
        </fieldset>
        <label htmlFor="selection-preview" className="mt-2 block text-xs text-muted">
          Preview
        </label>
        <textarea
          id="selection-preview"
          readOnly
          value={text}
          rows={rows}
          aria-label="Preview"
          className="w-full rounded-md border border-border bg-code-bg px-3 py-2 font-mono text-xs text-code-fg focus-visible:border-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/30"
        />
        <div className="mt-2 flex flex-wrap items-center gap-2">
          <Button size="sm" disabled={pending} onClick={() => void copy()}>
            {pending ? 'Copying…' : 'Copy'}
          </Button>
          <output
            className={cx('text-sm', verdict === true && 'text-success', verdict === false && 'text-danger')}
          >
            {verdict === true ? 'Copied' : verdict === false ? COPY_FAILED : ''}
          </output>
        </div>
      </Card>
    </section>
  )
}
