import { fireEvent, render, screen, waitFor } from '@testing-library/react'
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

/** jsdom has no navigator.clipboard, which is the insecure-context case. */
function mockClipboard(impl?: () => Promise<void>) {
  const writeText = vi.fn(impl ?? (() => Promise.resolve()))
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
  return writeText
}

function renderBar(props: Partial<Parameters<typeof SelectionBar>[0]> = {}) {
  const onClear = vi.fn()
  const view = render(<SelectionBar hits={HITS} query={QUERY} onClear={onClear} {...props} />)
  return { ...view, onClear }
}

afterEach(() => {
  vi.restoreAllMocks()
  Reflect.deleteProperty(navigator, 'clipboard')
})

describe('SelectionBar', () => {
  it('counts the selection and previews references only, without touching the clipboard', () => {
    const writeText = mockClipboard()
    renderBar()
    expect(screen.getByText('2 selected')).toBeInTheDocument()
    const preview = screen.getByRole('textbox', { name: 'Preview (references only)' })
    expect(preview).toHaveValue(contextMarkdown(HITS))
    expect(preview).toHaveAttribute('readonly')
    expect(preview).not.toHaveValue(expect.stringContaining('func Search()'))
    expect(preview).not.toHaveValue(expect.stringContaining('Query:'))
    expect(writeText).not.toHaveBeenCalled()
  })

  it('adds the query to the preview only when asked', () => {
    renderBar()
    fireEvent.click(screen.getByLabelText('Include query'))
    expect(screen.getByRole('textbox', { name: /Preview/ })).toHaveValue(
      contextMarkdown(HITS, { query: QUERY }),
    )
  })

  it('disables "Include query" when there is no query to include', () => {
    renderBar({ query: '' })
    expect(screen.getByLabelText('Include query')).toBeDisabled()
    expect(screen.getByRole('textbox')).not.toHaveValue(expect.stringContaining('Query:'))
  })

  it('copies references and confirms', async () => {
    const writeText = mockClipboard()
    renderBar()
    fireEvent.click(screen.getByRole('button', { name: 'Copy references' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
    expect(writeText).toHaveBeenCalledTimes(1)
    expect(writeText).toHaveBeenCalledWith(contextMarkdown(HITS))
    expect(screen.getByRole('textbox', { name: /Preview/ })).toHaveValue(contextMarkdown(HITS))
  })

  it('copies with snippets, switches the preview, and carries the stale warning', async () => {
    const writeText = mockClipboard()
    renderBar({ fallbackProject: 'demo' })
    fireEvent.click(screen.getByRole('button', { name: 'Copy with snippets' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
    const expected = contextMarkdown(HITS, { includeContent: true, fallbackProject: 'demo' })
    expect(writeText).toHaveBeenCalledWith(expected)
    expect(expected).toContain('> Stale: the file changed after indexing')
    expect(screen.getByRole('textbox', { name: 'Preview (with snippets)' })).toHaveValue(expected)
  })

  it('reports a missing clipboard API instead of throwing', async () => {
    renderBar()
    fireEvent.click(screen.getByRole('button', { name: 'Copy references' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copy failed'))
    expect(screen.getByRole('status')).toHaveTextContent(
      'Select the preview text and copy it manually.',
    )
    expect(screen.getByRole('textbox')).toHaveValue(contextMarkdown(HITS))
  })

  it('reports a denied clipboard permission', async () => {
    mockClipboard(() => Promise.reject(new DOMException('denied', 'NotAllowedError')))
    renderBar()
    fireEvent.click(screen.getByRole('button', { name: 'Copy with snippets' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copy failed'))
    expect(screen.getByRole('textbox', { name: /Preview/ })).toHaveValue(
      contextMarkdown(HITS, { includeContent: true }),
    )
  })

  it('hides the verdict once the text changes and clears through the parent', async () => {
    const writeText = mockClipboard()
    const { onClear } = renderBar()
    fireEvent.click(screen.getByRole('button', { name: 'Copy references' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Copied'))
    fireEvent.click(screen.getByLabelText('Include query'))
    expect(screen.getByRole('status')).toHaveTextContent('')
    fireEvent.click(screen.getByRole('button', { name: 'Clear selection' }))
    expect(onClear).toHaveBeenCalledTimes(1)
    expect(writeText).toHaveBeenCalledTimes(1)
  })
})
