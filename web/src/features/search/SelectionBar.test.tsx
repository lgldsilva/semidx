import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { SearchHit } from '../../api'
import { contextMarkdown } from './contextMarkdown'
import { SelectionBar } from './SelectionBar'

const A: SearchHit = {
  project: 'semidx',
  path: 'internal/search/service.go',
  start_line: 309,
  end_line: 329,
  score: 0.9,
  content: 'func Search() {}\n',
}
const B: SearchHit = {
  project: 'other',
  path: 'internal/search/service.go',
  start_line: 5,
  end_line: 5,
  score: 0.8,
  stale: true,
  content: 'package other\n',
}
const HITS = [A, B]
const QUERY = 'where is the search service?'
const REFERENCES = contextMarkdown(HITS)
const SNIPPETS = contextMarkdown(HITS, { includeContent: true })

function mockClipboard(impl?: () => Promise<void>) {
  const writeText = vi.fn<(text: string) => Promise<void>>(impl ?? (() => Promise.resolve()))
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
  return writeText
}

function renderBar(props: Partial<Parameters<typeof SelectionBar>[0]> = {}) {
  const onClear = vi.fn()
  const view = render(<SelectionBar hits={HITS} query={QUERY} onClear={onClear} {...props} />)
  return { ...view, onClear }
}

function preview() {
  return screen.getByRole('textbox', { name: 'Preview' }) as HTMLTextAreaElement
}

afterEach(() => {
  vi.useRealTimers()
  vi.restoreAllMocks()
  Reflect.deleteProperty(navigator, 'clipboard')
})

describe('SelectionBar', () => {
  it('counts the selection and previews references only, without touching the clipboard', () => {
    const writeText = mockClipboard()
    renderBar()
    expect(screen.getByText('2 selected')).toBeInTheDocument()
    expect(preview().value).toBe(REFERENCES)
    expect(preview().value).not.toContain('func Search()')
    expect(preview().value).not.toContain('Query:')
    expect(preview()).toHaveAttribute('readonly')
    expect(screen.getByRole('radio', { name: 'References' })).toBeChecked()
    expect(writeText).not.toHaveBeenCalled()
  })

  it('adds the query to the preview only when asked', () => {
    renderBar()
    fireEvent.click(screen.getByLabelText('Include query'))
    expect(preview().value).toBe(contextMarkdown(HITS, { query: QUERY }))
  })

  it('disables "Include query" when there is no query to include', () => {
    renderBar({ query: '' })
    expect(screen.getByLabelText('Include query')).toBeDisabled()
    expect(preview().value).not.toContain('Query:')
  })

  it('shows snippets in the preview only after the format is chosen', () => {
    renderBar({ fallbackProject: 'demo' })
    expect(preview().value).not.toContain('package other')
    fireEvent.click(screen.getByRole('radio', { name: 'With snippets' }))
    expect(screen.getByRole('radio', { name: 'With snippets' })).toBeChecked()
    expect(preview().value).toBe(
      contextMarkdown(HITS, { includeContent: true, fallbackProject: 'demo' }),
    )
    expect(preview().value).toContain('> Stale: the file changed after indexing')
  })

  it('copies exactly the text shown in the preview, in either format', async () => {
    const writeText = mockClipboard()
    renderBar()
    const shownRefs = preview().value
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
    expect(writeText).toHaveBeenCalledTimes(1)
    expect(writeText.mock.calls[0][0]).toBe(shownRefs)

    fireEvent.click(screen.getByRole('radio', { name: 'With snippets' }))
    const shownSnippets = preview().value
    expect(shownSnippets).toContain('```go\nfunc Search() {}')
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
    expect(writeText.mock.calls[1][0]).toBe(shownSnippets)
    expect(preview().value).toBe(shownSnippets)
  })

  it('reports a missing clipboard API instead of throwing', async () => {
    renderBar()
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copy failed'))
    expect(screen.getByRole('status')).toHaveTextContent(
      'Select the preview text and copy it manually.',
    )
    expect(preview().value).toBe(REFERENCES)
    expect(screen.getByRole('button', { name: 'Copy' })).toBeEnabled()
  })

  it('reports a denied clipboard permission', async () => {
    mockClipboard(() => Promise.reject(new DOMException('denied', 'NotAllowedError')))
    renderBar()
    fireEvent.click(screen.getByRole('radio', { name: 'With snippets' }))
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copy failed'))
    expect(preview().value).toBe(SNIPPETS)
  })

  it('locks copy and format while a write is pending, so replies cannot cross', async () => {
    let rejectFirst!: (reason: unknown) => void
    let resolveSecond!: () => void
    const writeText = mockClipboard(
      () => new Promise<void>((_, reject) => (rejectFirst = reject)),
    )
    renderBar()
    const copy = screen.getByRole('button', { name: 'Copy' })
    fireEvent.click(copy)
    expect(copy).toBeDisabled()
    expect(screen.getByRole('radio', { name: 'With snippets' })).toBeDisabled()
    // jsdom delivers synthetic clicks to disabled controls; a real browser does
    // not, so the disabled attribute is the guarantee for the format radios.
    fireEvent.click(copy)
    expect(writeText).toHaveBeenCalledTimes(1)
    expect(preview().value).toBe(REFERENCES)

    // Only one write can be in flight: a late reply always belongs to the latest attempt.
    writeText.mockImplementationOnce(() => new Promise<void>((resolve) => (resolveSecond = resolve)))
    rejectFirst(new DOMException('denied', 'NotAllowedError'))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copy failed'))
    expect(copy).toBeEnabled()
    fireEvent.click(copy)
    expect(copy).toBeDisabled()
    resolveSecond()
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
  })

  it('keeps a pending write locked across clearing and reselecting hits', async () => {
    let finish!: () => void
    const write = mockClipboard(() => new Promise(resolve => { finish = resolve }))
    const { rerender, onClear } = renderBar()
    fireEvent.click(screen.getByLabelText('Include query'))
    fireEvent.click(screen.getByLabelText('With snippets'))
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    rerender(<SelectionBar hits={[]} query={QUERY} onClear={onClear} />)
    expect(screen.queryByLabelText('Preview')).not.toBeInTheDocument()
    rerender(<SelectionBar hits={[B]} query="new" onClear={onClear} />)
    expect(preview().value).toBe(contextMarkdown([B]))
    const copy = screen.getByRole('button', { name: /^Copy/ })
    expect(copy).toBeDisabled()
    fireEvent.click(copy)
    expect(write).toHaveBeenCalledTimes(1)
    finish()
    await waitFor(() => expect(copy).toBeEnabled())
    expect(screen.getByRole('status')).toBeEmptyDOMElement()
  })

  it.each([
    { change: 'adding a hit', hits: HITS },
    { change: 'clearing the selection', hits: [] },
  ])('keeps a late failure visible after $change and until retry', async ({ hits }) => {
    let fail!: () => void
    const write = mockClipboard(() => new Promise<void>((_, reject) => { fail = reject }))
    const { rerender, onClear } = renderBar({ hits: [A] })
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    rerender(<SelectionBar hits={hits} query={QUERY} onClear={onClear} />)
    await act(async () => fail())
    expect(screen.getByRole('status')).toHaveTextContent('Copy failed')
    if (!hits.length) expect(screen.queryByLabelText('Preview')).not.toBeInTheDocument()

    rerender(<SelectionBar hits={[B]} query={QUERY} onClear={onClear} />)
    expect(screen.getByRole('status')).toHaveTextContent('Copy failed')
    write.mockResolvedValueOnce(undefined)
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
  })

  it('does not report a late failure in a different search with the same query', async () => {
    let fail!: () => void
    mockClipboard(() => new Promise<void>((_, reject) => { fail = reject }))
    const { rerender, onClear } = renderBar({ request: { project: 'semidx' }, hits: [A] })
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    rerender(<SelectionBar request={{ project: 'other' }} hits={[B]} query={QUERY} onClear={onClear} />)
    await act(async () => fail())
    expect(screen.getByRole('status')).toBeEmptyDOMElement()
    expect(screen.getByRole('button', { name: 'Copy' })).toBeEnabled()
  })

  it('expires success 1600 ms after the most recent successful copy', async () => {
    vi.useFakeTimers()
    mockClipboard()
    renderBar()
    const copy = screen.getByRole('button', { name: 'Copy' })
    const status = screen.getByRole('status')
    await act(async () => { fireEvent.click(copy) })
    expect(status).toHaveTextContent('Copied')
    act(() => vi.advanceTimersByTime(1000))
    await act(async () => { fireEvent.click(copy) })
    act(() => vi.advanceTimersByTime(1599))
    expect(status).toHaveTextContent('Copied')
    act(() => vi.advanceTimersByTime(1))
    expect(status).toBeEmptyDOMElement()
  })

  it('discards success once the text changes and clears through the parent', async () => {
    const writeText = mockClipboard()
    const { onClear } = renderBar()
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
    fireEvent.click(screen.getByLabelText('Include query'))
    expect(screen.getByRole('status')).toBeEmptyDOMElement()
    fireEvent.click(screen.getByLabelText('Include query'))
    expect(screen.getByRole('status')).toBeEmptyDOMElement()
    fireEvent.click(screen.getByRole('button', { name: 'Clear selection' }))
    expect(onClear).toHaveBeenCalledTimes(1)
    expect(writeText).toHaveBeenCalledTimes(1)
  })
})
