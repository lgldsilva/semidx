import type { SearchHit } from '../../api'

/** The subset of a search hit that can be shared as context for another agent. */
export type ContextHit = Readonly<
  Pick<SearchHit, 'path' | 'start_line' | 'end_line'> &
    Partial<Pick<SearchHit, 'project' | 'content' | 'stale'>>
>

export interface ContextOptions {
  /** The search query; left out of the output when empty. */
  query?: string
  /** Fenced code blocks with each hit's content. Off by default: references only. */
  includeContent?: boolean
  /** Project for hits that carry none (single-project searches). */
  fallbackProject?: string
}

const STALE_NOTE = 'the file changed after indexing; read it again before editing'

/** Language hint per file extension; unknown extensions get no hint. */
const LANG: Record<string, string> = {
  go: 'go',
  ts: 'ts',
  tsx: 'tsx',
  js: 'js',
  jsx: 'jsx',
  mjs: 'js',
  cjs: 'js',
  py: 'py',
  rb: 'rb',
  rs: 'rust',
  java: 'java',
  kt: 'kotlin',
  c: 'c',
  h: 'c',
  cpp: 'cpp',
  cc: 'cpp',
  hpp: 'cpp',
  cs: 'csharp',
  sh: 'sh',
  bash: 'sh',
  zsh: 'sh',
  ps1: 'powershell',
  sql: 'sql',
  html: 'html',
  htm: 'html',
  css: 'css',
  scss: 'scss',
  json: 'json',
  yaml: 'yaml',
  yml: 'yaml',
  toml: 'toml',
  xml: 'xml',
  md: 'markdown',
  mdx: 'mdx',
  swift: 'swift',
  php: 'php',
  dart: 'dart',
  lua: 'lua',
}

function isLine(value: unknown): value is number {
  return typeof value === 'number' && Number.isInteger(value) && value > 0
}

function longestBacktickRun(text: string): number {
  let longest = 0
  for (const [run] of text.matchAll(/`+/g)) longest = Math.max(longest, run.length)
  return longest
}

/** `path:start-end`, `path:start`, or just `path` when no usable line exists. */
export function hitLocation(hit: Pick<ContextHit, 'path' | 'start_line' | 'end_line'>): string {
  if (!isLine(hit.start_line)) return hit.path
  if (isLine(hit.end_line) && hit.end_line > hit.start_line) {
    return `${hit.path}:${hit.start_line}-${hit.end_line}`
  }
  return `${hit.path}:${hit.start_line}`
}

/** Metadata (path, project, query) must stay on one Markdown line. */
function meta(text: string): string {
  return text.replace(/\r\n?|\n/g, '\\n')
}

/** Inline code that survives backticks in the text (CommonMark: longer delimiter, padded). */
function inlineCode(rawText: string): string {
  const text = meta(rawText)
  if (!text.includes('`')) return `\`${text}\``
  const delim = '`'.repeat(longestBacktickRun(text) + 1)
  return `${delim} ${text} ${delim}`
}

function projectSuffix(hit: ContextHit, fallback?: string): string {
  const project = hit.project || fallback
  if (!project) return ' (project unavailable)'
  const label = /^[a-zA-Z0-9./-]+$/.test(project) ? project : inlineCode(project)
  return ` (${label})`
}

function languageHint(path: string): string {
  const name = path.slice(path.lastIndexOf('/') + 1)
  const dot = name.lastIndexOf('.')
  const ext = dot > 0 ? name.slice(dot + 1).toLowerCase() : ''
  return Object.hasOwn(LANG, ext) ? LANG[ext] : ''
}

/** Snippet block: heading, optional stale warning, then the content in a safe fence. */
function contentBlock(hit: ContextHit, fallback?: string): string {
  const lines = [`### ${inlineCode(hitLocation(hit))}${projectSuffix(hit, fallback)}`, '']
  if (hit.stale) lines.push(`> Stale: ${STALE_NOTE}.`, '')
  const body = (hit.content ?? '').replace(/\r\n?/g, '\n').replace(/\n$/, '')
  if (!body.trim()) {
    lines.push('(no snippet available)', '')
  } else {
    // A fence with more backticks than any run inside keeps Markdown blocks literal.
    const delim = '`'.repeat(Math.max(3, longestBacktickRun(body) + 1))
    lines.push(`${delim}${languageHint(hit.path)}`, body, delim, '')
  }
  return lines.join('\n')
}

/**
 * Markdown describing the selected hits, ready to paste into another agent.
 * References only by default; content is included solely on request.
 */
export function contextMarkdown(hits: readonly ContextHit[], opts: ContextOptions = {}): string {
  if (hits.length === 0) return ''
  const head = ['## Search context', '']
  const query = opts.query?.trim()
  if (query) head.push(`Query: ${inlineCode(query)}`, '')
  if (!opts.includeContent) {
    const items = hits.map((hit) => {
      const stale = hit.stale ? ` — stale: ${STALE_NOTE}` : ''
      return `- ${inlineCode(hitLocation(hit))}${projectSuffix(hit, opts.fallbackProject)}${stale}`
    })
    return [...head, ...items].join('\n')
  }
  const blocks = hits.map((hit) => contentBlock(hit, opts.fallbackProject)).join('\n')
  return [...head, blocks.trimEnd()].join('\n')
}
