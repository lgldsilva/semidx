// Optional browser regression: node --test web/e2e/search-copy.cjs after the
// web build, with Playwright and Chromium available. No live server required.
const assert = require('node:assert/strict')
const { test } = require('node:test')
const { join } = require('node:path')
const { chromium } = require('playwright')

const dist = join(__dirname, '../../internal/webui/dist')
const results = [
  { project: 'alpha', path: 'same.go', start_line: 3, end_line: 4, score: 0.9, content: 'package alpha' },
  { project: 'beta', path: 'same.go', start_line: 3, end_line: 4, score: 0.8, content: 'package beta' },
  { project: 'beta', path: 'docs/ação.md', start_line: 5, end_line: 5, score: 0.7, stale: true, content: '```go\nx\n```' },
]
const responses = {
  me: { user: { id: 1, username: 'reader', role: 'user' } },
  system: { caps: [] },
  projects: { projects: [] },
  workspaces: { workspaces: [] },
  search: { fallback: false, results },
}

async function openSearch(page) {
  await page.route('**/*', route => {
    const { pathname } = new URL(route.request().url())
    if (pathname.startsWith('/admin/api/')) {
      return route.fulfill({ json: responses[pathname.slice('/admin/api/'.length)] })
    }
    const file = pathname === '/admin/search' ? 'index.html' : pathname.slice('/admin/'.length)
    return route.fulfill({ path: join(dist, file) })
  })
  await page.goto('https://semidx.test/admin/search?q=example')
  await page.getByText('3 results').waitFor()
}

async function tabTo(page, target) {
  for (let i = 0; i < 45; i++) {
    await page.keyboard.press('Tab')
    if (await target.evaluate(el => document.activeElement === el)) return
  }
  assert.fail('Unreachable by Tab: ' + target)
}

async function copyAndPaste(page, mobile) {
  const preview = await page.getByLabel('Preview').inputValue()
  const copy = page.getByRole('button', { name: 'Copy', exact: true })
  if (mobile) await copy.tap()
  else {
    await tabTo(page, copy)
    await page.keyboard.press('Enter')
  }
  await page.getByText('Copied', { exact: true }).waitFor()
  await page.evaluate(() => {
    const editor = document.createElement('textarea')
    editor.id = 'editor'
    document.body.append(editor)
    editor.focus()
  })
  await page.keyboard.press('Control+v')
  assert.equal(await page.locator('#editor').inputValue(), preview)
  await page.locator('#editor').evaluate(el => el.remove())
  return preview
}

for (const mobile of [false, true]) {
  test(mobile ? 'touch at 390px' : 'keyboard only', async t => {
    const browser = await chromium.launch()
    t.after(() => browser.close())
    const page = await browser.newPage({
      permissions: ['clipboard-read', 'clipboard-write'],
      ...(mobile && { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true }),
    })
    page.setDefaultTimeout(5000)
    await openSearch(page)
    for (const box of await page.getByRole('checkbox', { name: /^Select / }).all()) {
      if (mobile) await box.tap()
      else {
        await tabTo(page, box)
        await page.keyboard.press('Space')
      }
    }
    await page.getByText('3 selected').waitFor()
    const refs = await copyAndPaste(page, mobile)
    assert.match(refs, /same.go:3-4` \(alpha\).*same.go:3-4` \(beta\).*ação.md:5.*stale/s)
    assert.doesNotMatch(refs, /package|example/)
    if (mobile) {
      await page.getByLabel('Include query').tap()
      await page.getByLabel('With snippets').tap()
    } else {
      await tabTo(page, page.getByLabel('Include query'))
      await page.keyboard.press('Space')
      await page.keyboard.press('Tab')
      await page.keyboard.press('ArrowRight')
    }
    const snippets = await copyAndPaste(page, mobile)
    assert.match(snippets, /Query: `example`.*package alpha.*package beta.*````markdown/s)
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false)
  })
}
