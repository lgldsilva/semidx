import { act, renderHook } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import type { SearchHit } from '../../api'
import { useHitSelection } from './useHitSelection'

const A: SearchHit = { path: 'a.go', start_line: 1, end_line: 2, score: 1, content: 'a' }
const B: SearchHit = { path: 'b.go', start_line: 3, end_line: 4, score: 0.9, content: 'b' }
const C: SearchHit = { ...B, path: 'c.go' }
// Stable arrays, like the `results` state the search page owns.
const ABC: SearchHit[] = [A, B, C]
const AB: SearchHit[] = [A, B]

describe('useHitSelection', () => {
  it('starts empty and keeps the selected hits in result order', () => {
    const { result } = renderHook(() => useHitSelection(ABC))
    expect(result.current.ids.size).toBe(0)
    expect(result.current.hits).toEqual([])
    act(() => result.current.toggle(2, true))
    act(() => result.current.toggle(0, true))
    expect(result.current.ids).toEqual(new Set([0, 2]))
    expect(result.current.hits).toEqual([A, C])
  })

  it('deselects, ignores indexes without a result, and clears on request', () => {
    const { result } = renderHook(() => useHitSelection(AB))
    act(() => result.current.toggle(1, true))
    act(() => result.current.toggle(7, true))
    act(() => result.current.toggle(-1, true))
    expect([...result.current.ids]).toEqual([1])
    act(() => result.current.toggle(1, false))
    expect(result.current.ids.size).toBe(0)
    act(() => result.current.toggle(0, true))
    act(() => result.current.clear())
    expect(result.current.ids.size).toBe(0)
    expect(result.current.hits).toEqual([])
  })

  it('drops the selection as soon as the results array changes', () => {
    const { result, rerender } = renderHook(({ results }) => useHitSelection(results), {
      initialProps: { results: [A, B] },
    })
    act(() => result.current.toggle(1, true))
    expect(result.current.hits).toEqual([B])
    rerender({ results: [A, B] })
    expect(result.current.ids.size).toBe(0)
    expect(result.current.hits).toEqual([])
    rerender({ results: [] })
    expect(result.current.ids.size).toBe(0)
  })

  it('keeps toggles issued in the same tick', () => {
    const { result } = renderHook(() => useHitSelection(AB))
    act(() => {
      result.current.toggle(0, true)
      result.current.toggle(1, true)
    })
    expect(result.current.ids).toEqual(new Set([0, 1]))
    expect(result.current.hits).toEqual([A, B])
  })
})
