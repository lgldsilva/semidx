import { useState } from 'react'
import type { SearchHit } from '../../api'

const NONE: ReadonlySet<number> = new Set()

type Selection = { results: readonly SearchHit[]; ids: ReadonlySet<number> }

/** Pass undefined while the displayed results no longer belong to the active search. */
export function useHitSelection(results: readonly SearchHit[] | undefined) {
  const [selection, setSelection] = useState<Selection | null>(null)
  // Returning to a previous array must not restore an old selection.
  if (selection && selection.results !== results) setSelection(null)
  const ids = selection && selection.results === results ? selection.ids : NONE

  function toggle(index: number, next: boolean) {
    if (!results || index < 0 || index >= results.length) return
    setSelection((prev) => {
      const ids = new Set(prev?.ids)
      if (next) ids.add(index)
      else ids.delete(index)
      return { results, ids }
    })
  }

  // Filtering keeps the display (rank) order whatever the click order was.
  const hits = results?.filter((_, index) => ids.has(index)) ?? []
  return { ids, hits, toggle, clear: () => setSelection(null) }
}
