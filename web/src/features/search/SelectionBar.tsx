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

/**
 * Copy controls for the selected search hits; nothing is rendered while the
 * selection is empty, so the stateful part below always starts from defaults.
 */
export function SelectionBar(props: SelectionBarProps) {
  if (props.hits.length === 0) return null
  return <ActiveSelectionBar {...props} />
}

/**
 * The preview is exactly what the clipboard receives, so nothing leaves the
 * browser unseen: references only until the user asks for snippets, and the
 * query only when they tick it.
 */
function ActiveSelectionBar({ hits, query, fallbackProject, onClear }: SelectionBarProps) {
  const [includeQuery, setIncludeQuery] = useState(false)
  const [format, setFormat] = useState<Format>('references')
  const [outcome, setOutcome] = useState<{ text: string; ok: boolean } | null>(null)

  function markdown(forFormat: Format) {
    return contextMarkdown(hits, {
      query: includeQuery ? query : undefined,
      includeContent: forFormat === 'snippets',
      fallbackProject,
    })
  }

  const text = markdown(format)
  // The verdict only stands for the text it was about; any change hides it.
  const verdict = outcome?.text === text ? outcome.ok : null

  async function copy(forFormat: Format) {
    const body = markdown(forFormat)
    setFormat(forFormat)
    setOutcome(null)
    let ok = false
    try {
      // Throws a TypeError when the API is missing (insecure context).
      await navigator.clipboard.writeText(body)
      ok = true
    } catch {
      ok = false
    }
    setOutcome({ text: body, ok })
  }

  const label = format === 'snippets' ? 'Preview (with snippets)' : 'Preview (references only)'
  const rows = Math.min(12, Math.max(3, text.split('\n').length))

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
          disabled={!query}
          onChange={(e) => setIncludeQuery(e.target.checked)}
        />
        <label htmlFor="selection-preview" className="mt-2 block text-xs text-muted">
          {label}
        </label>
        <textarea
          id="selection-preview"
          readOnly
          value={text}
          rows={rows}
          className="w-full rounded-md border border-border bg-code-bg px-3 py-2 font-mono text-xs text-code-fg focus-visible:border-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/30"
        />
        <div className="mt-2 flex flex-wrap items-center gap-2">
          <Button size="sm" onClick={() => void copy('references')}>
            Copy references
          </Button>
          <Button variant="secondary" size="sm" onClick={() => void copy('snippets')}>
            Copy with snippets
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
