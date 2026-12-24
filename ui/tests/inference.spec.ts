import { expect, test, type Page } from '@playwright/test'
import { idleDashboard } from './dashboardMocks'
import type { InferenceEngine, InferenceInventory } from '../src/types'

const GIB = 1024 ** 3
const DEFAULTS = { exactSampling: false, sessions: 0, outputTokens: 0, powerPercent: 0, ssdCacheGB: 0, kvCacheDir: '', kvCacheGB: 0 }

function demoEngine(): InferenceEngine {
  return {
    projectId: 7, name: 'demo-engine', path: '/synthetic/demo-engine', status: 'stopped', port: 0, pinnedPort: 0,
    runCommand: '', built: true, saved: false, freeBytes: 100 * GIB,
    config: { modelsDir: '/synthetic/models', model: 'small-q2', vision: false, ssdStreaming: false, mtp: false, contextTokens: 0, readiness: 'server', arguments: '', ...DEFAULTS },
    models: [
      { id: 'small-q2', kind: 'model', file: 'small.gguf', description: 'Small demo model.', sizeBytes: 10 * GIB, residentBytes: 10 * GIB, visionId: '', available: true, mtp: true },
      { id: 'large-q2', kind: 'model', file: 'large.gguf', description: 'Large demo model.', sizeBytes: 80 * GIB, residentBytes: 60 * GIB, visionId: 'large-vision', available: false },
      { id: 'large-vision', kind: 'vision', file: 'eyes.gguf', description: 'Demo encoder.', sizeBytes: GIB, residentBytes: GIB, visionId: '', available: false },
    ],
  }
}

async function mock(page: Page, inventory: InferenceInventory) {
  const calls: Array<{ method: string; path: string; body: unknown }> = []
  await page.route('**/api/**', async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (request.method() !== 'GET') {
      const body = request.postData() ? request.postDataJSON() : null
      calls.push({ method: request.method(), path: url.pathname + url.search, body })
      if (url.pathname.endsWith('/update')) return route.fulfill({ contentType: 'application/json', body: JSON.stringify({ message: 'Updated main from a1 to b2.' }) })
      const engine = inventory.engines[0]
      if (engine && url.pathname.startsWith('/api/inference/engines/7')) {
        if (request.method() === 'DELETE') engine.download = { ...engine.download!, status: 'canceled', message: 'Download canceled. Download again to resume.' }
        else {
          const { port, ...config } = body
          engine.config = config
          engine.pinnedPort = port
          if (engine.runCommand) engine.runCommand = config.commands?.[config.model] ?? 'exec ./ds4-server --port $PORT'
          if (url.pathname.endsWith('/download')) engine.download = { status: 'running', targets: [config.model], current: config.model, message: 'model: 42%', percent: 42, startedAt: '2026-01-01T00:00:00Z' }
        }
      }
      if (url.pathname === '/api/projects/7/start' && engine) { engine.status = 'running'; engine.port = 41000 }
      return route.fulfill({ contentType: 'application/json', body: JSON.stringify(url.pathname === '/api/scan' ? { count: 1 } : engine ?? {}) })
    }
    const values: Record<string, unknown> = {
      ...idleDashboard('synthetic-inference'),
      '/api/inference/engines': inventory,
    }
    await route.fulfill({ contentType: 'application/json', body: JSON.stringify(values[url.pathname] ?? []) })
  })
  await page.goto('/#/inference')
  return calls
}

test('starts a detected model with defaults', async ({ page }) => {
  const calls = await mock(page, { supported: true, memoryBytes: 64 * GIB, engines: [demoEngine()] })
  const panel = page.getByRole('region', { name: 'demo-engine' })
  await expect(panel.getByLabel('Host')).toHaveValue('127.0.0.1')
  await expect(panel.getByLabel('Health check')).toHaveValue('server')
  await expect(panel.locator('optgroup[label="On this computer"] option')).toHaveText(['small-q2 · 10.0 GiB'])
  await expect(panel.locator('optgroup[label="Available to download"] option')).toHaveText(['large-q2 · 80.0 GiB'])
  await panel.getByLabel('Port').fill('8080')
  await panel.getByLabel('Health check').selectOption('answer')
  await panel.getByRole('button', { name: 'Save and start' }).click()
  await expect(panel).toContainText('http://127.0.0.1:41000/v1')
  expect(calls).toEqual([
    { method: 'PUT', path: '/api/inference/engines/7', body: { modelsDir: '/synthetic/models', model: 'small-q2', vision: false, ssdStreaming: false, mtp: false, contextTokens: 0, readiness: 'answer', arguments: '', ...DEFAULTS, port: 8080 } },
    { method: 'POST', path: '/api/projects/7/start?noPull=1', body: null },
  ])
})

test('downloads a missing model only after confirmation and can cancel', async ({ page }) => {
  const calls = await mock(page, { supported: true, memoryBytes: 64 * GIB, engines: [demoEngine()] })
  const panel = page.getByRole('region', { name: 'demo-engine' })
  await panel.getByRole('combobox', { name: /^Model/ }).selectOption('large-q2')
  await expect(panel.getByRole('checkbox', { name: /^SSD streaming/ })).toBeChecked()
  await panel.getByLabel('Image input').check()
  await expect(panel.getByRole('button', { name: 'Download 81.0 GiB' })).toBeVisible()
  expect(calls).toEqual([])
  await panel.getByRole('button', { name: 'Download 81.0 GiB' }).click()
  await expect(panel.getByRole('progressbar')).toHaveAttribute('value', '42')
  expect(calls[0]).toMatchObject({ method: 'POST', path: '/api/inference/engines/7/download', body: { model: 'large-q2', vision: true, ssdStreaming: true } })
  await panel.getByRole('button', { name: 'Cancel download' }).click()
  await expect(panel).toContainText('Download again to resume')
})

test('offers speculative decoding only to models that support it', async ({ page }) => {
  const engine = demoEngine()
  engine.models.push({ ...engine.models[0], id: 'plain-q2', file: 'plain.gguf', mtp: false })
  const calls = await mock(page, { supported: true, memoryBytes: 64 * GIB, engines: [engine] })
  const panel = page.getByRole('region', { name: 'demo-engine' })
  const toggle = panel.getByRole('checkbox', { name: /^Speculative decoding/ })
  await toggle.check()
  await panel.getByRole('combobox', { name: /^Model/ }).selectOption('plain-q2')
  await expect(toggle).toBeDisabled()
  await expect(toggle).not.toBeChecked()
  await panel.getByRole('combobox', { name: /^Model/ }).selectOption('small-q2')
  await expect(toggle).toBeChecked()
  await panel.getByRole('button', { name: 'Save', exact: true }).click()
  await expect.poll(() => calls.length).toBe(1)
  expect(calls[0]).toMatchObject({ method: 'PUT', body: { model: 'small-q2', mtp: true } })
})

test('saves performance options and a draft file for the chosen model', async ({ page }) => {
  const engine = demoEngine()
  engine.models[0].mtp = false
  engine.models.push({ ...engine.models[0], id: 'small-DSpark.gguf', kind: 'draft', file: 'small-DSpark.gguf', mtp: undefined })
  const calls = await mock(page, { supported: true, memoryBytes: 64 * GIB, engines: [engine] })
  const panel = page.getByRole('region', { name: 'demo-engine' })
  await expect(panel.getByLabel('Exact sampling')).toHaveCount(0)
  await panel.getByLabel('Draft model').selectOption('small-DSpark.gguf')
  await panel.getByLabel('Exact sampling').check()
  await panel.getByText('Performance and cache').click()
  await expect(panel.getByRole('spinbutton', { name: /^Prompt cache size/ })).toBeDisabled()
  await expect(panel.getByRole('spinbutton', { name: /^SSD streaming cache/ })).toBeDisabled()
  await panel.getByRole('textbox', { name: /^Prompt cache folder/ }).fill('~/kv')
  await panel.getByRole('spinbutton', { name: /^Prompt cache size/ }).fill('8')
  await panel.getByRole('spinbutton', { name: /^Parallel requests/ }).fill('4')
  await panel.getByRole('spinbutton', { name: /^Output token limit/ }).fill('2048')
  await panel.getByRole('spinbutton', { name: /^GPU power/ }).fill('70')
  await panel.getByRole('checkbox', { name: /^SSD streaming/ }).check()
  await panel.getByRole('spinbutton', { name: /^SSD streaming cache/ }).fill('40')
  await panel.getByRole('button', { name: 'Save', exact: true }).click()
  await expect.poll(() => calls.length).toBe(1)
  expect(calls[0].body).toMatchObject({ drafts: { 'small-q2': 'small-DSpark.gguf' }, exactSampling: true, kvCacheDir: '~/kv', kvCacheGB: 8, sessions: 4, outputTokens: 2048, powerPercent: 70, ssdStreaming: true, ssdCacheGB: 40 })
})

test('edits the launch command after a warning and resets it', async ({ page }) => {
  const calls = await mock(page, { supported: true, memoryBytes: 64 * GIB, engines: [{ ...demoEngine(), saved: true, runCommand: 'exec ./ds4-server --port $PORT' }] })
  const panel = page.getByRole('region', { name: 'demo-engine' })
  await expect(panel.getByRole('button', { name: 'Reset to default' })).toHaveCount(0)
  await panel.getByRole('button', { name: 'Edit command' }).click()
  await expect(panel.getByRole('alert')).toContainText('may stop ds4 from working')
  const editor = panel.getByLabel('Edited command for small-q2')
  await expect(editor).toHaveValue('exec ./ds4-server --port $PORT')
  await expect(panel.getByRole('button', { name: 'Save command' })).toBeDisabled()
  await editor.fill('exec ./ds4-server\n  --port $PORT --demo')
  await panel.getByRole('button', { name: 'Save command' }).click()
  await expect(panel.locator('.commandStrip code')).toHaveText('exec ./ds4-server --port $PORT --demo')
  await expect(panel).toContainText('edited by hand')
  await expect(panel.getByRole('checkbox', { name: /^SSD streaming/ })).toBeDisabled()
  expect(calls[0]).toMatchObject({ method: 'PUT', body: { model: 'small-q2', commands: { 'small-q2': 'exec ./ds4-server --port $PORT --demo' } } })
  await panel.getByRole('button', { name: 'Reset to default' }).click()
  await expect(panel.locator('.commandStrip code')).toHaveText('exec ./ds4-server --port $PORT')
  await expect(panel.getByRole('checkbox', { name: /^SSD streaming/ })).toBeEnabled()
  expect(calls[1]).toMatchObject({ method: 'PUT', body: { commands: {} } })
})

test('checks another models folder before choosing a model', async ({ page }) => {
  const calls = await mock(page, { supported: true, memoryBytes: 64 * GIB, engines: [{ ...demoEngine(), freeBytes: GIB }] })
  const panel = page.getByRole('region', { name: 'demo-engine' })
  await panel.getByRole('combobox', { name: /^Model/ }).selectOption('large-q2')
  await expect(panel.getByRole('alert')).toContainText('Not enough free space')
  await panel.getByLabel('Models folder').fill('/synthetic/other')
  await expect(panel.getByRole('combobox', { name: /^Model/ })).toBeDisabled()
  await panel.getByRole('button', { name: 'Check folder' }).click()
  await expect(panel.getByRole('combobox', { name: /^Model/ })).toBeEnabled()
  expect(calls[0]).toMatchObject({ method: 'PUT', body: { modelsDir: '/synthetic/other' } })
})

test('adds an engine when none exists', async ({ page }) => {
  const calls = await mock(page, { supported: true, memoryBytes: 64 * GIB, engines: [] })
  await page.getByLabel('ds4 folder').fill('~/demo-engine')
  await page.getByRole('button', { name: 'Add engine' }).click()
  await expect.poll(() => calls).toEqual([{ method: 'POST', path: '/api/scan', body: { roots: ['~/demo-engine'], depth: 1 } }])
})

test('updates ds4 on the chosen branch', async ({ page }) => {
  const calls = await mock(page, { supported: true, memoryBytes: 64 * GIB, engines: [{ ...demoEngine(), branch: 'main' }] })
  const panel = page.getByRole('region', { name: 'demo-engine' })
  await expect(panel).toContainText('/synthetic/demo-engine · main')
  page.once('dialog', (dialog) => void dialog.accept('next'))
  await panel.getByRole('button', { name: 'Update ds4' }).click()
  await expect.poll(() => calls.length).toBe(1)
  expect(calls[0]).toEqual({ method: 'POST', path: '/api/inference/engines/7/update', body: { branch: 'next' } })
})
