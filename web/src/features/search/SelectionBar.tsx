import { useEffect, useState } from 'react'
import type { SearchHit } from '../../api'
import { Button } from '../../components/Button'
import { Card } from '../../components/Card'
import { Checkbox } from '../../components/Input'
import { cx } from '../../lib/cx'
import { contextMarkdown } from './contextMarkdown'

type Format = 'references' | 'snippets'

const COPIED_MS = 1600
const COPY_FAILED = 'Copy failed — the browser blocked the clipboard.'

export interface SelectionBarProps {
  /** Selected hits, in result order. */
  hits: readonly SearchHit[]
  /** The search query; offered as an optional inclusion. */
  query: string
  /** Project for hits that carry none (single-project searches). */
  fallbackProject?: string
  /** The submitted search owns any failure, even when no hits remain selected. */
  request?: object
  /** Incremented when a result path replaces the clipboard contents. */
  pathCopies?: number
  onClear: () => void
}

/** A write can outlive the selection. Keep its lock while the controls are hidden. */
export function SelectionBar(props: SelectionBarProps) {
  const [state, setState] = useState<'idle' | 'pending' | { failedFor?: object }>('idle')
  const failed = typeof state === 'object' && state.failedFor === props.request
  if (props.hits.length === 0) {
    return failed ? <output className="text-sm text-danger">{COPY_FAILED}</output> : null
  }

  async function write(text: string) {
    setState('pending')
    try {
      await navigator.clipboard.writeText(text)
      setState('idle')
      return true
    } catch {
      setState({ failedFor: props.request })
      return false
    }
  }

  return <ActiveSelectionBar selection={props} pending={state === 'pending'} failed={failed} write={write} />
}

interface ActiveSelectionProps {
  selection: SelectionBarProps
  pending: boolean
  failed: boolean
  write: (text: string) => Promise<boolean>
}

function useCopyConfirmation(text: string, pathCopies: number | undefined) {
  const [copied, setCopied] = useState<{ text: string; pathCopies?: number } | null>(null)
  // Discard the confirmation permanently, even if the user restores the same preview.
  if (copied && (copied.text !== text || copied.pathCopies !== pathCopies)) setCopied(null)
  useEffect(() => {
    if (!copied) return
    const timer = window.setTimeout(() => setCopied(null), COPIED_MS)
    return () => window.clearTimeout(timer)
  }, [copied])
  return { copied, setCopied }
}

/**
 * The preview is exactly what the clipboard receives: the user picks the
 * format first, and Copy always writes the text on screen. References are the
 * default; snippets appear only on request, and the query only when ticked.
 */
function ActiveSelectionBar({ selection, pending, failed, write }: ActiveSelectionProps) {
  const { hits, query, fallbackProject, pathCopies, onClear } = selection
  const [includeQuery, setIncludeQuery] = useState(false)
  const [format, setFormat] = useState<Format>('references')

  const text = contextMarkdown(hits, {
    query: includeQuery ? query : undefined,
    includeContent: format === 'snippets',
    fallbackProject,
  })
  const { copied, setCopied } = useCopyConfirmation(text, pathCopies)

  async function copy() {
    setCopied(null)
    if (await write(text)) setCopied({ text, pathCopies })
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
          <output className={cx('text-sm', copied && 'text-success', failed && 'text-danger')}>
            {copied && 'Copied'}
            {failed && `${COPY_FAILED} Select the preview text and copy it manually.`}
          </output>
        </div>
      </Card>
    </section>
  )
}
