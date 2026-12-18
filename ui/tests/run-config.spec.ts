import { expect, test } from '@playwright/test'

test('project detail applies an inference preset and restores defaults', async ({ page }) => {
  const project = {
    id: 7, name: 'demo-engine', path: '/synthetic/demo-engine', strategy: 'make', command: 'make', runCommand: '', readinessPath: '', readinessBody: '', stopCommand: '',
    port: 41000, pinnedPort: 0, hostname: 'demo-engine', baseHostname: 'demo-engine', httpsUrl: 'https://demo-engine.porto.localhost/',
    sourcePath: '/synthetic/demo-engine', managedInstance: false, defaultBranch: 'main', pid: 0, status: 'stopped', branch: 'main',
    dirty: false, autoStart: false, updatedAt: '2026-01-01T00:00:00Z', sendboxConfigured: false, sendboxStatus: '', sendboxMessage: '',
  }
  const posts: unknown[] = []
  await page.route('**/api/**', async (route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (request.method() === 'POST' && path === '/api/projects/7/run-config') {
      const body = request.postDataJSON()
      posts.push(body)
      project.runCommand = body.preset ? "./ds4-server -m '/models/demo.gguf' --port $PORT" : body.command
      project.readinessPath = body.readinessPath
      project.readinessBody = body.readinessBody
      project.stopCommand = body.stopCommand
      return route.fulfill({ contentType: 'application/json', body: JSON.stringify({ project: project.name, detectedCommand: 'make', runCommand: project.runCommand, readinessPath: project.readinessPath || '/', readinessBody: project.readinessBody, stopCommand: project.stopCommand, restartRequired: false }) })
    }
    const values: Record<string, unknown> = {
      '/api/environments': [{
        id: 'local', name: 'This machine', backend: 'local', address: 'loopback', identity: 'synthetic-run-config',
        capabilities: [], labels: {}, state: 'online', revision: 1, revoked: false, remoteRevoked: false, owned: true,
      }],
      '/api/settings': { dockerEnabled: false, kubernetesEnabled: false, vmsEnabled: false, theme: 'dark', protectedBranches: [] },
      '/api/docker/status': { available: false, enabled: false, context: 'synthetic-run-config' },
      '/api/docker/cleanup': { enabled: false, dockerEnabled: false, runs: [] },
      '/api/docker/containers/snapshot': { instanceId: 'synthetic-run-config', revision: 1, available: false, stale: false, containers: [], capabilities: {} },
      '/api/kubernetes/status': { available: false, enabled: false },
      '/api/integrations/tailscale': { installed: false, ready: false, message: 'Not installed', exposures: [] },
      '/api/projects': [project],
      '/api/run-presets': [{
        id: 'ds4', name: 'DwarfStar (ds4)', description: 'Runs ./ds4-server.', modelKind: 'file',
        modelHint: '/path/to/model.gguf', argumentsHint: '--ssd-streaming', readinessPath: '/v1/models',
      }],
    }
    await route.fulfill({ contentType: 'application/json', body: JSON.stringify(values[path] ?? []) })
  })

  await page.goto('/#/localhost-ing')
  await page.getByRole('button', { name: /demo-engine/ }).first().click()
  const panel = page.getByRole('region', { name: 'Run configuration' })
  await expect(panel).toContainText('Detected command')
  await panel.getByRole('button', { name: 'Edit run configuration' }).click()
  await panel.getByLabel('Preset').selectOption('ds4')
  await expect(panel.getByLabel('Readiness path')).toHaveValue('/v1/models')
  await panel.getByLabel('Model').fill('/models/demo.gguf')
  await panel.getByLabel('Extra arguments').fill('--ssd-streaming')
  await panel.getByLabel('Readiness JSON body').fill('{"prompt":"hi"}')
  await panel.getByLabel('Stop command').fill('./stop')
  await panel.getByRole('button', { name: 'Save run configuration' }).click()

  await expect(panel).toContainText('Custom command')
  await expect(panel).toContainText('POST /v1/models')
  await expect(panel).toContainText('Stops with ./stop')
  await expect(page.locator('.commandStrip code')).toContainText('./ds4-server')
  expect(posts[0]).toEqual({ preset: 'ds4', model: '/models/demo.gguf', arguments: '--ssd-streaming', readinessPath: '/v1/models', readinessBody: '{"prompt":"hi"}', stopCommand: './stop' })

  await panel.getByRole('button', { name: 'Restore detected defaults' }).click()
  await expect(panel).toContainText('Detected command')
  expect(posts[1]).toEqual({ command: '', readinessPath: '', readinessBody: '', stopCommand: '' })
})
