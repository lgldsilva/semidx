import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes, useNavigate } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api, type SearchHit, type SearchResponse } from '../api'
import { contextMarkdown } from '../features/search/contextMarkdown'
import { SearchPage } from './SearchPage'

function mockSearch(res: Partial<SearchResponse>) {
  vi.spyOn(api, 'projects').mockResolvedValue([])
  return vi.spyOn(api, 'search').mockResolvedValue({
    results: [],
    fallback: false,
    ...res,
  })
}

function renderSearch() {
  return render(
    <MemoryRouter>
      <SearchPage />
    </MemoryRouter>,
  )
}

async function runQuery(query: string) {
  renderSearch()
  fireEvent.change(
    screen.getByPlaceholderText('where is authentication handled?'),
    { target: { value: query } },
  )
  fireEvent.click(screen.getByRole('button', { name: 'Search' }))
  await screen.findByText('No matches')
}

afterEach(() => {
  vi.restoreAllMocks()
  Reflect.deleteProperty(navigator, 'clipboard')
})

describe('SearchPage degraded badge', () => {
  it('shows the degraded alert with the retry hint rounded to seconds', async () => {
    mockSearch({ degraded: true, fallback: true, retry_after_ms: 2400 })
    await runQuery('anything')
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent(
      'Keyword results — embedding temporarily unavailable (try again in ~2s).',
    )
    expect(
      screen.queryByText(/Keyword fallback — embeddings unavailable/),
    ).not.toBeInTheDocument()
  })

  it('omits the retry hint when the server sends no retry_after_ms', async () => {
    mockSearch({ degraded: true, fallback: true })
    await runQuery('anything')
    expect(screen.getByRole('alert')).toHaveTextContent(
      'Keyword results — embedding temporarily unavailable.',
    )
  })

  it('keeps the existing keyword-fallback alert when only fallback=true', async () => {
    mockSearch({ fallback: true })
    await runQuery('anything')
    expect(screen.getByRole('alert')).toHaveTextContent(
      'Keyword fallback — embeddings unavailable for this query.',
    )
    expect(screen.queryByText(/temporarily unavailable/)).not.toBeInTheDocument()
  })

  it('shows no alert on a healthy semantic search', async () => {
    mockSearch({})
    await runQuery('anything')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('sends graph expansion when the toggle is on', async () => {
    const spy = mockSearch({})
    renderSearch()
    fireEvent.click(screen.getByLabelText('Expand via graph'))
    fireEvent.change(
      screen.getByPlaceholderText('where is authentication handled?'),
      { target: { value: 'auth' } },
    )
    fireEvent.click(screen.getByRole('button', { name: 'Search' }))
    await screen.findByText('No matches')
    expect(spy).toHaveBeenCalledWith(
      expect.objectContaining({ query: 'auth', graph: true, all: true }),
    )
  })

  it('clears the searching state when the query is removed from the URL', async () => {
    vi.spyOn(api, 'projects').mockResolvedValue([])
    vi.spyOn(api, 'search').mockImplementation(() => new Promise(() => {}))
    function Driver() {
      const nav = useNavigate()
      return (
        <>
          <SearchPage />
          <button type="button" onClick={() => nav('/search')}>
            clear query
          </button>
        </>
      )
    }
    render(
      <MemoryRouter initialEntries={['/search?q=tokens']}>
        <Routes>
          <Route path="/search" element={<Driver />} />
        </Routes>
      </MemoryRouter>,
    )
    expect(await screen.findByRole('button', { name: 'Searching…' })).toBeDisabled()
    fireEvent.click(screen.getByRole('button', { name: 'clear query' }))
    expect(await screen.findByRole('button', { name: 'Search' })).toBeEnabled()
  })

  it('runs from the URL without a project by searching all projects', async () => {
    const spy = mockSearch({})
    render(
      <MemoryRouter initialEntries={['/search?q=tokens']}>
        <SearchPage />
      </MemoryRouter>,
    )
    await screen.findByText('No matches')
    expect(spy).toHaveBeenCalledWith(
      expect.objectContaining({ query: 'tokens', all: true }),
    )
  })
})

describe('SearchPage selection and copy', () => {
  // Same file name in two projects, plus a hit that carries no project at all.
  const HITS: SearchHit[] = [
    { project: 'alpha', path: 'internal/search/service.go', start_line: 309, end_line: 329, score: 0.9, content: 'func Search() {}\n' },
    { project: 'beta', path: 'internal/search/service.go', start_line: 5, end_line: 5, score: 0.8, stale: true, content: 'package other\n' },
    { path: 'docs/architecture.md', start_line: 118, end_line: 118, score: 0.7, content: '## Backends\n' },
  ]
  const ALPHA = 'Select internal/search/service.go:309-329 (alpha) for copying'
  const BETA = 'Select internal/search/service.go:5 (beta) for copying'
  const DOC = 'Select docs/architecture.md:118 for copying'

  function mockClipboard(impl?: () => Promise<void>) {
    const writeText = vi.fn(impl ?? (() => Promise.resolve()))
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    return writeText
  }

  async function search(query: string) {
    fireEvent.change(
      screen.getByPlaceholderText('where is authentication handled?'),
      { target: { value: query } },
    )
    fireEvent.click(screen.getByRole('button', { name: 'Search' }))
  }

  it('stays out of the way until a hit is selected, then copies the selection as references', async () => {
    const writeText = mockClipboard()
    mockSearch({ results: HITS })
    renderSearch()
    await search('search service')
    await screen.findByText('3 results')
    expect(screen.queryByRole('region', { name: 'Selected results' })).not.toBeInTheDocument()
    expect(writeText).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('checkbox', { name: ALPHA }))
    fireEvent.click(screen.getByRole('checkbox', { name: BETA }))
    expect(screen.getByText('2 selected')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Copy references' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
    expect(writeText).toHaveBeenCalledTimes(1)
    expect(writeText).toHaveBeenCalledWith(contextMarkdown([HITS[0], HITS[1]]))

    fireEvent.click(screen.getByRole('button', { name: 'Clear selection' }))
    expect(screen.queryByRole('region', { name: 'Selected results' })).not.toBeInTheDocument()
    expect(screen.getByRole('checkbox', { name: ALPHA })).not.toBeChecked()
  })

  it('names a hit without a project after the searched project', async () => {
    mockSearch({ results: [HITS[2]] })
    render(
      <MemoryRouter initialEntries={['/search?q=backends&project=demo']}>
        <SearchPage />
      </MemoryRouter>,
    )
    await screen.findByText('1 result')
    expect(screen.queryByRole('checkbox', { name: DOC })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select docs/architecture.md:118 (demo) for copying' }))
    expect(screen.getByRole('textbox', { name: /Preview/ })).toHaveValue(
      contextMarkdown([HITS[2]], { fallbackProject: 'demo' }),
    )
  })

  it('drops the selection when a new search returns', async () => {
    const spy = vi.spyOn(api, 'search').mockResolvedValue({ results: [HITS[0]], fallback: false })
    vi.spyOn(api, 'projects').mockResolvedValue([])
    renderSearch()
    await search('first')
    fireEvent.click(await screen.findByRole('checkbox', { name: ALPHA }))
    expect(screen.getByText('1 selected')).toBeInTheDocument()

    spy.mockResolvedValue({ results: [HITS[1]], fallback: false })
    await search('second')
    const beta = await screen.findByRole('checkbox', { name: BETA })
    expect(spy).toHaveBeenCalledTimes(2)
    expect(screen.queryByRole('checkbox', { name: ALPHA })).not.toBeInTheDocument()
    expect(beta).not.toBeChecked()
    expect(screen.queryByRole('region', { name: 'Selected results' })).not.toBeInTheDocument()
  })

  it('works from the keyboard and keeps a manual copy path when the clipboard is blocked', async () => {
    mockClipboard()
    mockSearch({ results: HITS })
    renderSearch()
    await search('search service')
    // Space on a focused checkbox arrives as a click.
    const box = await screen.findByRole('checkbox', { name: ALPHA })
    box.focus()
    expect(box).toHaveFocus()
    fireEvent.click(box)
    const copy = screen.getByRole('button', { name: 'Copy references' })
    copy.focus()
    expect(copy).toHaveFocus()
    fireEvent.click(copy)
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))

    // Blocked clipboard: an explanation, and the preview to copy by hand.
    Reflect.deleteProperty(navigator, 'clipboard')
    fireEvent.click(screen.getByRole('button', { name: 'Copy with snippets' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copy failed'))
    const preview = screen.getByRole('textbox', { name: /Preview/ })
    expect(preview).toHaveAttribute('readonly')
    expect(preview).toHaveValue(contextMarkdown([HITS[0]], { includeContent: true }))
    preview.focus()
    expect(preview).toHaveFocus()
  })
})
