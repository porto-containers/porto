import { expect, test, type Page } from '@playwright/test'

const project = {
  id: 7, name: 'demo-web', path: '/synthetic/demo-web', strategy: 'node', command: 'npm start', port: 3000, pinnedPort: 0,
  hostname: 'demo-web', baseHostname: 'demo-web', httpsUrl: 'https://demo-web.porto.localhost/', sourcePath: '/synthetic/demo-web',
  managedInstance: false, defaultBranch: 'main', pid: 42, status: 'running', branch: 'main', dirty: false, autoStart: false,
  updatedAt: '2026-01-01T00:00:00Z', sendboxConfigured: false, sendboxStatus: '', sendboxMessage: '',
}

async function mockDashboard(page: Page) {
  const exposures: unknown[] = []
  const posts: { path: string, body: unknown }[] = []
  await page.route('**/api/**', async (route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (request.method() === 'POST' && path.startsWith('/api/integrations/tailscale/')) {
      const body = request.postDataJSON()
      posts.push({ path, body })
      if (path.endsWith('/expose')) {
        const exposure = { httpsPort: 443, path: '/', target: 'http://127.0.0.1:3000', targetPort: 3000, url: 'https://devbox.example-tailnet.ts.net/', funnel: body.funnel, project: 'demo-web' }
        exposures.splice(0, exposures.length, exposure)
        return route.fulfill({ contentType: 'application/json', body: JSON.stringify(exposure) })
      }
      const removed = exposures.splice(0)
      return route.fulfill({ contentType: 'application/json', body: JSON.stringify({ removed }) })
    }
    const values: Record<string, unknown> = {
      '/api/environments': [{
        id: 'local', name: 'This machine', backend: 'local', address: 'loopback', identity: 'synthetic-tailscale',
        capabilities: [], labels: {}, state: 'online', revision: 1, revoked: false, remoteRevoked: false, owned: true,
      }],
      '/api/settings': { dockerEnabled: false, kubernetesEnabled: false, vmsEnabled: false, theme: 'dark', protectedBranches: [] },
      '/api/docker/status': { available: false, enabled: false, context: 'synthetic-tailscale' },
      '/api/docker/cleanup': { enabled: false, dockerEnabled: false, runs: [] },
      '/api/docker/containers/snapshot': { instanceId: 'synthetic-tailscale', revision: 1, available: false, stale: false, containers: [], capabilities: {} },
      '/api/kubernetes/status': { available: false, enabled: false },
      '/api/projects': [project],
      '/api/integrations/tailscale': { installed: true, ready: true, backendState: 'Running', dnsName: 'devbox.example-tailnet.ts.net', exposures },
    }
    await route.fulfill({ contentType: 'application/json', body: JSON.stringify(values[path] ?? []) })
  })
  return posts
}

test('project detail shares and stops sharing a service through Tailscale', async ({ page }) => {
  const posts = await mockDashboard(page)
  await page.goto('/#/localhost-ing')
  await page.getByRole('button', { name: /demo-web/ }).first().click()
  const panel = page.getByRole('region', { name: 'Tailscale sharing' })
  await expect(panel).toContainText('Not shared. Sharing proxies local port 3000')

  await panel.getByRole('button', { name: 'Share on tailnet' }).click()
  await expect(panel.getByRole('link', { name: 'https://devbox.example-tailnet.ts.net/' })).toBeVisible()
  await expect(panel).toContainText('tailnet only')
  expect(posts[0]).toEqual({ path: '/api/integrations/tailscale/expose', body: { project: 'demo-web', funnel: false } })

  await panel.getByRole('button', { name: 'Stop sharing' }).click()
  await expect(panel).toContainText('Not shared.')
  expect(posts[1]).toEqual({ path: '/api/integrations/tailscale/unexpose', body: { httpsPort: 443 } })
})

test('public Funnel sharing requires confirmation', async ({ page }) => {
  const posts = await mockDashboard(page)
  await page.goto('/#/localhost-ing')
  await page.getByRole('button', { name: /demo-web/ }).first().click()
  const panel = page.getByRole('region', { name: 'Tailscale sharing' })
  await panel.getByLabel('Public internet (Funnel)').check()

  page.once('dialog', (dialog) => dialog.dismiss())
  await panel.getByRole('button', { name: 'Share on tailnet' }).click()
  await expect(panel).toContainText('Not shared.')
  expect(posts).toEqual([])

  page.once('dialog', (dialog) => dialog.accept())
  await panel.getByRole('button', { name: 'Share on tailnet' }).click()
  await expect(panel).toContainText('public (Funnel)')
  expect(posts[0].body).toEqual({ project: 'demo-web', funnel: true })
})

test('Tailscale panel explains when Tailscale is unavailable', async ({ page }) => {
  await mockDashboard(page)
  await page.route('**/api/integrations/tailscale', (route) => route.fulfill({
    contentType: 'application/json',
    body: JSON.stringify({ installed: false, ready: false, message: 'tailscale CLI not found', exposures: [] }),
  }))
  await page.goto('/#/localhost-ing')
  await page.getByRole('button', { name: /demo-web/ }).first().click()
  await expect(page.getByRole('region', { name: 'Tailscale sharing' })).toContainText('tailscale CLI not found')
})
