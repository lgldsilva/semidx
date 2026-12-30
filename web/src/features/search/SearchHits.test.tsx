import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { describe, expect, it, vi } from 'vitest'
import { SearchHits } from './SearchHits'

describe('SearchHits', () => {
  it('links a hit to the file, graph, and chat surfaces', () => {
    render(
      <MemoryRouter>
        <SearchHits
          fallbackProject="demo"
          results={[
            {
              path: 'internal/auth/token.go',
              start_line: 12,
              end_line: 40,
              score: 0.82,
              content: 'func Validate()',
              source: 'graph',
              graph_depth: 2,
              stale: true,
              confidence: 'EXTRACTED',
              symbol: 'Validate',
            },
          ]}
        />
      </MemoryRouter>,
    )
    expect(screen.getByText(/internal\/auth\/token.go:12-40/)).toBeInTheDocument()
    expect(screen.getByText('graph d=2')).toBeInTheDocument()
    expect(screen.getByText('stale')).toBeInTheDocument()
    expect(screen.getByText(/EXTRACTED Validate/)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Open file' })).toHaveAttribute(
      'href',
      '/projects/demo?tab=files&path=internal%2Fauth%2Ftoken.go&line=12',
    )
    expect(screen.getByRole('link', { name: 'View in graph' })).toHaveAttribute(
      'href',
      '/projects/demo?tab=graph&path=internal%2Fauth%2Ftoken.go',
    )
    expect(screen.getByRole('link', { name: 'Ask about this' })).toHaveAttribute(
      'href',
      expect.stringContaining('tab=chat'),
    )
    expect(screen.getByRole('link', { name: 'Ask about this' }).getAttribute('href')).not.toContain('func%20Validate')
  })
})

describe('SearchHits selection', () => {
  // Same file name in two projects: the checkbox names must still tell them apart.
  const hits = [
    { project: 'alpha', path: 'internal/search/service.go', start_line: 309, end_line: 329, score: 0.9, content: 'a' },
    { project: 'beta', path: 'internal/search/service.go', start_line: 5, end_line: 5, score: 0.8, content: 'b' },
  ]
  const ALPHA = 'Select internal/search/service.go:309-329 (alpha) for copying'
  const BETA = 'Select internal/search/service.go:5 (beta) for copying'

  it('renders no checkbox when no selection controller is given', () => {
    render(
      <MemoryRouter>
        <SearchHits results={hits} />
      </MemoryRouter>,
    )
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument()
    expect(screen.getAllByRole('link', { name: 'Open file' })).toHaveLength(2)
  })

  it('labels each hit with location and project, reflects the selection, and reports toggles', () => {
    const onToggle = vi.fn()
    render(
      <MemoryRouter>
        <SearchHits results={hits} selection={{ ids: new Set([1]), onToggle }} />
      </MemoryRouter>,
    )
    const alpha = screen.getByRole('checkbox', { name: ALPHA })
    const beta = screen.getByRole('checkbox', { name: BETA })
    expect(alpha).not.toBeChecked()
    expect(beta).toBeChecked()
    fireEvent.click(alpha)
    expect(onToggle).toHaveBeenCalledWith(0, true)
    fireEvent.click(beta)
    expect(onToggle).toHaveBeenCalledWith(1, false)
  })

  it('does not display invalid line numbers in the checkbox or reference', () => {
    const hit = { ...hits[0], start_line: 0, end_line: 0 }
    render(
      <MemoryRouter>
        <SearchHits results={[hit]} selection={{ ids: new Set(), onToggle: vi.fn() }} />
      </MemoryRouter>,
    )
    expect(screen.getByRole('checkbox')).toHaveAccessibleName('Select internal/search/service.go (alpha) for copying')
    expect(screen.queryByText(/service.go:0/)).not.toBeInTheDocument()
  })

  it('falls back to the searched project in the label when the hit carries none', () => {
    const hit = { path: 'docs/architecture.md', start_line: 118, end_line: 118, score: 0.5, content: '' }
    render(
      <MemoryRouter>
        <SearchHits
          fallbackProject="demo"
          results={[hit]}
          selection={{ ids: new Set(), onToggle: vi.fn() }}
        />
      </MemoryRouter>,
    )
    expect(screen.getByRole('checkbox', { name: 'Select docs/architecture.md:118 (demo) for copying' })).not.toBeChecked()
  })
})
