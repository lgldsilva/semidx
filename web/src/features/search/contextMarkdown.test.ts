import { describe, expect, it } from 'vitest'
import type { SearchHit } from '../../api'
import { contextMarkdown, hitLocation } from './contextMarkdown'

const GO: SearchHit = {
  project: 'semidx',
  path: 'internal/search/service.go',
  start_line: 309,
  end_line: 329,
  score: 0.91,
  content: 'func (s *Service) Search(ctx context.Context, q string) ([]Hit, error) {\n\treturn nil, nil\n}\n',
}

const DOC: SearchHit = {
  project: 'semidx',
  path: 'docs/architecture.md',
  start_line: 118,
  end_line: 118,
  score: 0.8,
  content: '## Storage backends\n',
}

describe('hitLocation', () => {
  it('formats a range, a single line, and omits unusable line numbers', () => {
    expect(hitLocation(GO)).toBe('internal/search/service.go:309-329')
    expect(hitLocation(DOC)).toBe('docs/architecture.md:118')
    expect(hitLocation({ path: 'a.go', start_line: 0, end_line: 9 })).toBe('a.go')
    expect(hitLocation({ path: 'a.go', start_line: 7, end_line: 3 })).toBe('a.go:7')
  })
})

describe('contextMarkdown', () => {
  it('returns an empty string when nothing is selected', () => {
    expect(contextMarkdown([])).toBe('')
    expect(contextMarkdown([], { query: 'where is auth?' })).toBe('')
  })

  it('lists references in result order with project, path and line range', () => {
    expect(contextMarkdown([GO, DOC])).toBe(
      [
        '## Search context',
        '',
        '- `internal/search/service.go:309-329` (semidx)',
        '- `docs/architecture.md:118` (semidx)',
      ].join('\n'),
    )
  })

  it('includes the query only when one is given', () => {
    expect(contextMarkdown([DOC], { query: 'where is auth handled?' })).toBe(
      ['## Search context', '', 'Query: `where is auth handled?`', '', '- `docs/architecture.md:118` (semidx)'].join('\n'),
    )
    expect(contextMarkdown([DOC], { query: '   ' })).not.toContain('Query:')
  })

  it('keeps a query from introducing Markdown structure', () => {
    const out = contextMarkdown([DOC], { query: '\n# fake heading\n\n- fake item `x`' })
    expect(out.split('\n')).toEqual([
      '## Search context',
      '',
      'Query: `` # fake heading\\n\\n- fake item `x` ``',
      '',
      '- `docs/architecture.md:118` (semidx)',
    ])
  })

  it('keeps line breaks in path and project from creating new Markdown lines', () => {
    const hit: SearchHit = {
      project: 'proj\n\n# fake project',
      path: 'dir/draft\n\n# fake heading\n\nx.md',
      start_line: 3,
      end_line: 4,
      score: 0.5,
      content: 'alpha code',
    }
    for (const out of [contextMarkdown([hit]), contextMarkdown([hit], { includeContent: true })]) {
      expect(out.split('\n').filter((line) => line.startsWith('# '))).toEqual([])
      expect(out).toContain(
        '`dir/draft\\n\\n# fake heading\\n\\nx.md:3-4` (`proj\\n\\n# fake project`)',
      )
    }
    expect(contextMarkdown([hit], { includeContent: true })).toContain(
      '### `dir/draft\\n\\n# fake heading\\n\\nx.md:3-4`',
    )
  })

  it('never invents a project: falls back to the searched project, else reports it missing', () => {
    const hit: SearchHit = { ...DOC, project: undefined }
    expect(contextMarkdown([hit], { fallbackProject: 'demo' })).toBe(
      ['## Search context', '', '- `docs/architecture.md:118` (demo)'].join('\n'),
    )
    expect(contextMarkdown([hit])).toBe(['## Search context', '', '- `docs/architecture.md:118` (project unavailable)'].join('\n'))
  })

  it('treats project names as literal text in both formats', () => {
    expect(contextMarkdown([{ ...DOC, project: '__app__' }])).toContain('(`__app__`)')
    const hit = { ...DOC, project: '[draft](file) `v2`' }
    for (const includeContent of [false, true]) {
      expect(contextMarkdown([hit], { includeContent })).toContain('(`` [draft](file) `v2` ``)')
    }
  })

  it('preserves significant trailing spaces and ignores inherited property names as language hints', () => {
    const hit = { ...DOC, path: 'test.constructor', content: 'text  \r\n' }
    expect(contextMarkdown([hit], { includeContent: true })).toContain('\n```\ntext  \n```')
  })

  it('keeps same-basename files from different projects apart', () => {
    const a: SearchHit = { ...GO, project: 'alpha', path: 'internal/search/service.go' }
    const b: SearchHit = { ...GO, project: 'beta', path: 'internal/search/service.go', start_line: 5, end_line: 5 }
    const out = contextMarkdown([a, b])
    expect(out).toContain('- `internal/search/service.go:309-329` (alpha)')
    expect(out).toContain('- `internal/search/service.go:5` (beta)')
  })

  it('flags stale hits so the agent re-reads the file', () => {
    const out = contextMarkdown([{ ...GO, stale: true }, DOC])
    expect(out.split('\n')).toEqual([
      '## Search context',
      '',
      '- `internal/search/service.go:309-329` (semidx) — stale: the file changed after indexing; read it again before editing',
      '- `docs/architecture.md:118` (semidx)',
    ])
  })

  it('omits content unless asked, and then fences each snippet under its heading', () => {
    expect(contextMarkdown([GO])).not.toContain('func (s *Service)')
    const out = contextMarkdown([GO, DOC], { includeContent: true })
    expect(out).toBe(
      [
        '## Search context',
        '',
        '### `internal/search/service.go:309-329` (semidx)',
        '',
        '```go',
        'func (s *Service) Search(ctx context.Context, q string) ([]Hit, error) {',
        '\treturn nil, nil',
        '}',
        '```',
        '',
        '### `docs/architecture.md:118` (semidx)',
        '',
        '```markdown',
        '## Storage backends',
        '```',
      ].join('\n'),
    )
  })

  it('uses a fence longer than any backtick run inside the snippet', () => {
    const md: SearchHit = {
      path: 'README.md',
      start_line: 3,
      end_line: 9,
      score: 0.5,
      content: 'Example:\n\n```go\nfunc main() {}\n```\n',
    }
    expect(contextMarkdown([md], { includeContent: true })).toBe(
      '## Search context\n\n### `README.md:3-9` (project unavailable)\n\n````markdown\nExample:\n\n```go\nfunc main() {}\n```\n````',
    )

    const deeper: SearchHit = { ...md, content: '````raw\n```\n````\n' }
    expect(contextMarkdown([deeper], { includeContent: true })).toContain(
      '`````markdown\n````raw\n```\n````\n`````',
    )
  })

  it('puts the stale warning before the snippet and says when there is no snippet', () => {
    const out = contextMarkdown([{ ...GO, stale: true, content: '' }], { includeContent: true })
    expect(out).toBe(
      [
        '## Search context',
        '',
        '### `internal/search/service.go:309-329` (semidx)',
        '',
        '> Stale: the file changed after indexing; read it again before editing.',
        '',
        '(no snippet available)',
      ].join('\n'),
    )
  })

  it('leaves no language hint for unknown extensions and wraps odd paths safely', () => {
    const odd: SearchHit = {
      project: 'proj (x)',
      path: 'docs/notes `draft` (final).txt',
      start_line: 1,
      end_line: 2,
      score: 0.1,
      content: 'plain text\n',
    }
    expect(contextMarkdown([odd])).toBe(
      '## Search context\n\n- `` docs/notes `draft` (final).txt:1-2 `` (`proj (x)`)',
    )
    expect(contextMarkdown([odd], { includeContent: true })).toContain('\n```\nplain text\n```')
  })
})
