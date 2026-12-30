import { useState } from 'react'
import { Link } from 'react-router-dom'
import type { SearchHit } from '../../api'
import { Badge } from '../../components/Badge'
import { Button } from '../../components/Button'
import { Card } from '../../components/Card'
import { Code, Snippet } from '../../components/Snippet'
import { cx } from '../../lib/cx'
import { hitLocation } from './contextMarkdown'

function fileHref(project: string, path: string, line?: number) {
  const q = new URLSearchParams({ tab: 'files', path })
  if (line) q.set('line', String(line))
  return `/projects/${encodeURIComponent(project)}?${q.toString()}`
}

function graphHref(project: string, path: string) {
  return `/projects/${encodeURIComponent(project)}?tab=graph&path=${encodeURIComponent(path)}`
}

function chatHref(project: string, hit: SearchHit) {
  const q = `Explain ${hit.path}:${hit.start_line} and who depends on it.`
  return `/projects/${encodeURIComponent(project)}?tab=chat&q=${encodeURIComponent(q)}`
}

/** Checkbox controller for copying hits; supplied by the search page. */
export interface HitSelection {
  /** Indexes of the selected results. */
  ids: ReadonlySet<number>
  onToggle: (index: number, next: boolean) => void
}

export function SearchHits({
  results,
  fallbackProject,
  selection,
  onPathCopied,
}: {
  results: SearchHit[]
  fallbackProject?: string
  /** When given, each hit gets a selection checkbox; without it nothing changes. */
  selection?: HitSelection
  onPathCopied?: () => void
}) {
  if (results.length === 0) return null
  return (
    <div>
      {results.map((hit, i) => {
        const project = hit.project || fallbackProject || ''
        return (
          <SearchHitCard
            key={`${hit.project || ''}-${hit.path}-${hit.start_line}-${i}`}
            hit={hit}
            project={project}
            rank={i + 1}
            index={i}
            selection={selection}
            onPathCopied={onPathCopied}
          />
        )
      })}
    </div>
  )
}

type SearchHitCardProps = Readonly<{
  hit: SearchHit
  project: string
  rank: number
  index: number
  selection?: HitSelection
  onPathCopied?: () => void
}>

/** Checkbox in front of a hit; absent (and nothing else changes) without a controller. */
function SelectHitCheckbox({
  selection,
  index,
  location,
  project,
}: {
  selection?: HitSelection
  index: number
  location: string
  project: string
}) {
  if (!selection) return null
  return (
    <input
      type="checkbox"
      className="mt-1 size-4 shrink-0 cursor-pointer accent-accent"
      checked={selection.ids.has(index)}
      onChange={(e) => selection.onToggle(index, e.target.checked)}
      aria-label={`Select ${location}${project ? ` (${project})` : ''} for copying`}
    />
  )
}

function SearchHitCard({ hit, project, rank, index, selection, onPathCopied }: SearchHitCardProps) {
  const [copied, setCopied] = useState('')
  const pathLabel = `${hit.path}:${hit.start_line}`
  const location = hitLocation(hit)

  function copyPath() {
    void navigator.clipboard.writeText(pathLabel).then(() => {
      onPathCopied?.()
      setCopied(pathLabel)
      window.setTimeout(() => setCopied((current) => (current === pathLabel ? '' : current)), 1600)
    })
  }

  return (
    <Card className={cx('my-3.5 border-l-4', hit.source === 'keyword' ? 'border-l-warning' : 'border-l-accent')}>
      <div className="flex justify-between gap-3 max-sm:flex-wrap">
        <div className="flex items-start gap-2.5">
          <SelectHitCheckbox selection={selection} index={index} location={location} project={project} />
          <div>
            {hit.project && (
              <span className="text-xs font-semibold tracking-[0.03em] text-accent uppercase">
                {hit.project}
              </span>
            )}
            {project ? (
              <Link to={fileHref(project, hit.path, hit.start_line)} className="block w-fit font-mono text-sm break-all text-accent hover:underline">
                {location}
              </Link>
            ) : (
              <Code className="block w-fit font-mono text-sm break-all">{location}</Code>
            )}
          </div>
        </div>
        <div className="flex flex-wrap items-start justify-end gap-1.5">
          {hit.source === 'graph' && <Badge tone="accent">graph{hit.graph_depth ? ` d=${hit.graph_depth}` : ''}</Badge>}
          {hit.source === 'keyword' && <Badge tone="warning">keyword</Badge>}
          {hit.stale && <Badge tone="danger" title="The file changed after indexing; read it again before editing.">stale</Badge>}
          {hit.confidence && hit.confidence !== 'AMBIGUOUS' && (
            <Badge tone="neutral">
              {hit.confidence}{hit.symbol ? ` ${hit.symbol}` : ''}
            </Badge>
          )}
          <Badge tone="neutral" className="font-mono font-semibold" title="Ordinal score; it is not a probability.">
            #{rank} · {hit.score.toFixed(3)}
          </Badge>
        </div>
      </div>
      <Snippet>{hit.content}</Snippet>
      {project && (
        <div className="mt-2 flex flex-wrap items-center gap-x-2.5 gap-y-1.5">
          <Link to={fileHref(project, hit.path, hit.start_line)} className="text-sm text-accent hover:underline">Open file</Link>
          <Link to={graphHref(project, hit.path)} className="text-sm text-accent hover:underline">View in graph</Link>
          <Link to={chatHref(project, hit)} className="text-sm text-accent hover:underline">Ask about this</Link>
          <Button variant="link" size="sm" onClick={copyPath}>
            {copied === pathLabel ? 'Copied' : 'Copy path'}
          </Button>
        </div>
      )}
    </Card>
  )
}
