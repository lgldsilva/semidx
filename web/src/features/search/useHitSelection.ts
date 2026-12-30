import { useState } from 'react'
import type { SearchHit } from '../../api'

const NONE: ReadonlySet<number> = new Set()

type Selection = { forResults: readonly SearchHit[]; ids: ReadonlySet<number> }

/**
 * Checkbox selection over the current search results, in memory only.
 *
 * The selection belongs to the results array it was made on: a new array
 * (new query, project or response) drops it during render, with no effect.
 * Callers must pass a stable array across renders (e.g. state), as the search
 * page does; an inline literal would reset the selection on every render.
 */
export function useHitSelection(results: readonly SearchHit[]) {
  const [state, setState] = useState<Selection>({ forResults: results, ids: NONE })
  const ids = state.forResults === results ? state.ids : NONE

  function toggle(index: number, next: boolean) {
    if (index < 0 || index >= results.length) return
    setState((prev) => {
      const base = prev.forResults === results ? prev.ids : NONE
      const ids = new Set(base)
      if (next) ids.add(index)
      else ids.delete(index)
      return { forResults: results, ids }
    })
  }

  function clear() {
    if (ids.size > 0) setState({ forResults: results, ids: NONE })
  }

  // Filtering keeps the display (rank) order whatever the click order was.
  const hits = results.filter((_, index) => ids.has(index))

  return { ids, hits, toggle, clear }
}
