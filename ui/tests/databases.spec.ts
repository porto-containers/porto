import { expect, test, type Page } from '@playwright/test'

const operatorVersion = '1.31.0'

async function mockDatabases(page: Page, overrides: Record<string, unknown> = {}, settingsOverrides = {}) {
  const requests: Array<{ path: string; search: string; method: string; body: unknown }> = []
  let settings: Record<string, unknown> = {
    protectedBranches: ['main'], dockerEnabled: false, kubernetesEnabled: true, vmsEnabled: false,
    sqlNotSoLiteEnabled: true, killSwitchEnabled: true, theme: 'dark', interfaceDensity: 'compact', logRetentionDays: 7,
    ...settingsOverrides,
  }
  const operator = { installed: false, ready: false, managedBy: undefined as string | undefined, version: '', availableVersion: operatorVersion, message: 'CloudNativePG is not installed in this cluster.' }
  const clusters: Array<Record<string, unknown>> = []
  const retained: Array<Record<string, unknown>> = []
  const databases: Array<Record<string, unknown>> = [
    { id: 'discovered:4', name: 'shop', kind: 'project', path: '/synthetic/shop/shop.db', sizeBytes: 4096, available: true, project: 'shop' },
  ]
  await page.route('**/api/**', async (route) => {
    const request = route.request()
    const { pathname: path, search } = new URL(request.url())
    const method = request.method()
    const body = request.postData() ? request.postDataJSON() : null
    requests.push({ path, search, method, body })
    const reply = (value: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(value) })
    if (method === 'PUT' && path === '/api/settings') {
      settings = { ...settings, ...body }
      return reply(settings)
    }
    if (method === 'POST' && path === '/api/databases/postgres/operator') {
      Object.assign(operator, { installed: true, ready: true, managedBy: 'porto', version: operatorVersion, message: 'Ready.' })
      return reply({ id: 'synthetic', status: 'running' })
    }
    if (method === 'POST' && path === '/api/databases/postgres/clusters') {
      clusters.push({ name: body.name, namespace: body.namespace, state: 'ready', phase: 'Cluster in healthy state', instances: body.instances, readyInstances: body.instances, storage: `${body.storageGiB}Gi`, managed: true, createdAt: '2026-01-01T00:00:00Z' })
      return reply(clusters.at(-1))
    }
    if (method === 'DELETE' && path.startsWith('/api/databases/postgres/clusters/')) {
      const [cluster] = clusters.splice(0)
      if (!search.includes('eraseData=true')) retained.push({ name: cluster.name, namespace: cluster.namespace, storage: cluster.storage, volumes: ['orders-1'], deletedAt: '2026-01-02T00:00:00Z' })
      return reply({ status: 'deleting' })
    }
    if (path.startsWith('/api/databases/postgres/retained/')) {
      const [kept] = retained.splice(0)
      if (method === 'DELETE') return reply({ status: 'erased' })
      clusters.push({ ...kept, state: 'ready', phase: '', instances: 1, readyInstances: 1, managed: true, createdAt: '2026-01-03T00:00:00Z' })
      return reply(clusters.at(-1))
    }
    if (path.endsWith('/connection')) {
      return reply({
        host: 'orders-rw.default.svc', readOnlyHost: 'orders-ro.default.svc', service: 'orders-rw', port: 5432, database: 'app', username: 'app', secret: 'orders-app',
        ...(search.includes('reveal=true') ? { password: 'synthetic-password' } : {}),
      })
    }
    if (method === 'POST' && path === '/api/kubernetes/port-forwards') return reply({ id: 'f', localPort: 45432 })
    if (method === 'POST' && path === '/api/databases/sqlite') {
      databases.push({ id: `managed:${body.name}`, name: body.name, kind: 'managed', path: `/synthetic/${body.name}.sqlite`, sizeBytes: 0, available: true })
      return reply(databases.at(-1), 201)
    }
    if (method === 'DELETE' && path.startsWith('/api/databases/sqlite/')) {
      databases.pop()
      return reply({ status: 'deleted' })
    }
    const sqlite = { state: 'ready', message: 'Using the existing daemon.', updatedAt: '2026-01-01T00:00:00Z', managedBy: 'external', endpoint: 'http://127.0.0.1:9147', version: '0.1.1' }
    const values: Record<string, unknown> = {
      '/api/health': { version: '1.0.0' },
      '/api/settings': settings,
      '/api/integrations/sql-not-so-lite': sqlite,
      '/api/integrations/sendbox': { state: 'disabled', message: 'Synthetic.' },
      '/api/integrations/kill-switch': { state: 'ready', message: 'Synthetic.', supported: true, installed: true, managedBy: 'external', adoptable: true, binaryPath: '/synthetic/bin/killswitchctl', autoKillEnabled: true, userPorts: [], syncedPorts: [], effectivePorts: [] },
      '/api/docker/status': { enabled: false, available: false },
      '/api/docker/cleanup': { enabled: false, dockerEnabled: false, runs: [] },
      '/api/kubernetes/status': { enabled: true, available: true },
      '/api/kubernetes/contexts': [{ name: 'porto-dev', current: true }],
      '/api/databases/postgres': { context: 'porto-dev', operator, clusters, retained },
      '/api/databases/sqlite': { status: sqlite, databases },
      '/api/databases/sqlite/schema': [{ name: 'items', rowCount: 3, columns: [{ name: 'id', type: 'INTEGER', nullable: false, primaryKey: true }] }],
      ...overrides,
    }
    return reply(values[path] ?? [])
  })
  return { requests, operator, clusters }
}

const writes = (fixture: { requests: Array<{ method: string }> }) => fixture.requests.filter((request) => request.method !== 'GET')

test('Postgres goes from no operator to a reachable database and confirmed erasure', async ({ page }) => {
  const fixture = await mockDatabases(page)
  await page.goto('/#/databases')
  await expect(page.getByRole('button', { name: 'New PostgreSQL', exact: true })).toBeDisabled()
  expect(writes(fixture)).toHaveLength(0)
  await page.getByRole('button', { name: `Install CloudNativePG ${operatorVersion}`, exact: true }).click()
  await page.getByRole('button', { name: 'New PostgreSQL', exact: true }).click()
  await page.getByLabel('Name', { exact: true }).fill('orders')
  await page.getByLabel('Instances', { exact: true }).fill('3')
  await page.getByRole('button', { name: 'Create', exact: true }).click()

  const inspector = page.getByRole('complementary', { name: 'orders inspector' })
  await expect(inspector.getByText('orders-rw.default.svc:5432')).toBeVisible()
  expect(fixture.requests.find((request) => request.path === '/api/databases/postgres/clusters')?.body)
    .toEqual({ context: 'porto-dev', name: 'orders', namespace: 'default', database: 'app', instances: 3, storageGiB: 1 })
  await expect(inspector.getByText('synthetic-password')).toHaveCount(0)
  expect(fixture.requests.some((request) => request.search.includes('reveal=true'))).toBe(false)
  await inspector.getByRole('button', { name: 'Show password' }).click()
  await expect(inspector.getByText('synthetic-password')).toBeVisible()
  await inspector.getByRole('button', { name: 'Forward to localhost' }).click()
  await expect(inspector.getByText('127.0.0.1:45432')).toBeVisible()

  page.once('dialog', (dialog) => dialog.dismiss())
  await inspector.getByRole('button', { name: 'Delete with data' }).click()
  expect(fixture.requests.some((request) => request.method === 'DELETE')).toBe(false)
  page.once('dialog', (dialog) => dialog.accept())
  await inspector.getByRole('button', { name: 'Delete with data' }).click()
  await expect(page.getByText('No PostgreSQL clusters in this context yet.')).toBeVisible()
  expect(fixture.requests.find((request) => request.method === 'DELETE')?.search).toBe('?context=porto-dev&confirm=orders&eraseData=true')
  await expect(page.getByRole('region', { name: 'Kept data' })).toHaveCount(0)
})

test('deleting a cluster can keep its data for a later restore or erasure', async ({ page }) => {
  const fixture = await mockDatabases(page)
  Object.assign(fixture.operator, { installed: true, ready: true, managedBy: 'porto', version: operatorVersion })
  fixture.clusters.push({ name: 'orders', namespace: 'shop', state: 'ready', phase: '', instances: 1, readyInstances: 1, storage: '5Gi', managed: true, createdAt: '2026-01-01T00:00:00Z' })
  await page.goto('/#/databases')
  const inspector = page.getByRole('complementary', { name: 'orders inspector' })
  const kept = page.getByRole('region', { name: 'Kept data' })
  const keep = async () => {
    page.once('dialog', (dialog) => dialog.accept())
    await inspector.getByRole('button', { name: 'Delete, keep data' }).click()
    await expect(kept.getByText('orders', { exact: true })).toBeVisible()
  }
  await page.getByRole('option', { name: /orders/ }).click()
  await keep()
  await kept.getByRole('button', { name: 'Restore orders' }).click()
  await expect(inspector).toBeVisible()
  await expect(kept).toHaveCount(0)
  await keep()
  page.once('dialog', (dialog) => dialog.dismiss())
  await kept.getByRole('button', { name: 'Erase data of orders' }).click()
  await expect(kept).toBeVisible()
  page.once('dialog', (dialog) => dialog.accept())
  await kept.getByRole('button', { name: 'Erase data of orders' }).click()
  await expect(kept).toHaveCount(0)
  expect(writes(fixture).map((request) => `${request.method} ${request.path}${request.search}`)).toEqual([
    'DELETE /api/databases/postgres/clusters/shop/orders?context=porto-dev&confirm=orders',
    'POST /api/databases/postgres/retained/shop/orders/restore?context=porto-dev',
    'DELETE /api/databases/postgres/clusters/shop/orders?context=porto-dev&confirm=orders',
    'DELETE /api/databases/postgres/retained/shop/orders?context=porto-dev&confirm=orders',
  ])
})

test('an existing operator and foreign clusters are never modified', async ({ page }) => {
  const fixture = await mockDatabases(page)
  Object.assign(fixture.operator, { installed: true, ready: true, managedBy: 'external', version: '1.29.0' })
  fixture.clusters.push({ name: 'legacy', namespace: 'shop', state: 'ready', phase: '', instances: 1, readyInstances: 1, managed: false, createdAt: '2026-01-01T00:00:00Z' })
  await page.goto('/#/databases')
  await page.getByRole('option', { name: /legacy/ }).click()
  const inspector = page.getByRole('complementary', { name: 'legacy inspector' })
  await expect(inspector.getByText('read-only here')).toBeVisible()
  await expect(inspector.getByRole('button', { name: /^Delete/ })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /CloudNativePG|Update to/ })).toHaveCount(0)
})

test('a failed operator installation shows its reason and can be retried', async ({ page }) => {
  await mockDatabases(page, {
    '/api/operations': [{ id: 'a', resource: 'kubernetes:porto-dev', action: 'postgres.operator-install', status: 'failed', phase: 'downloading', error: 'Synthetic download failure.', startedAt: '2026-01-01T00:00:00Z' }],
  })
  await page.goto('/#/databases')
  await expect(page.getByText('Synthetic download failure.')).toBeVisible()
  await expect(page.getByRole('button', { name: /^Install CloudNativePG/ })).toBeEnabled()
})

test('SQLite lists project files read-only and manages its own databases', async ({ page }) => {
  const fixture = await mockDatabases(page, {}, { kubernetesEnabled: false })
  await page.goto('/#/databases')
  await page.getByRole('option', { name: /shop/ }).click()
  const shop = page.getByRole('complementary', { name: 'shop inspector' })
  await expect(shop.getByText('Porto never deletes it.')).toBeVisible()
  await shop.getByText('items').click()
  await expect(shop.getByText('INTEGER, primary key, not null')).toBeVisible()

  await page.getByRole('button', { name: 'New SQLite database', exact: true }).click()
  await page.getByLabel('Name', { exact: true }).fill('notes')
  await page.getByRole('button', { name: 'Create', exact: true }).click()
  page.once('dialog', (dialog) => dialog.accept())
  await page.getByRole('complementary', { name: 'notes inspector' }).getByRole('button', { name: 'Delete', exact: true }).click()
  await expect(page.getByRole('option', { name: /notes/ })).toHaveCount(0)
  expect(writes(fixture).map((request) => `${request.method} ${request.path}${request.search}`))
    .toEqual(['POST /api/databases/sqlite', 'DELETE /api/databases/sqlite/notes?confirm=notes'])
})

test('disabled runtimes point to Settings', async ({ page }) => {
  await mockDatabases(page, {}, { kubernetesEnabled: false, sqlNotSoLiteEnabled: false })
  await page.goto('/#/databases')
  await expect(page.getByRole('heading', { name: 'Kubernetes is turned off' })).toBeVisible()
  await page.getByRole('button', { name: 'SQLite', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'sql-not-so-lite is turned off' })).toBeVisible()
})

test('existing integrations are configured and only adopted on confirmation', async ({ page }) => {
  const fixture = await mockDatabases(page)
  await page.goto('/#/settings')
  const sqlite = page.getByRole('region', { name: 'Discover project SQLite databases.' })
  await expect(sqlite.getByText('existing daemon', { exact: true })).toBeVisible()
  await sqlite.getByLabel(/^Existing daemon URL/).fill('http://127.0.0.1:9200')
  await sqlite.getByRole('button', { name: 'Save integration setting' }).click()
  await expect.poll(() => fixture.requests.find((request) => request.method === 'PUT')?.body).toMatchObject({ sqlNotSoLiteURL: 'http://127.0.0.1:9200' })

  const killSwitch = page.getByRole('region', { name: 'Hand active dev ports to KillSwitch.' })
  await expect(killSwitch.getByText('existing installation', { exact: true })).toBeVisible()
  await expect(killSwitch.getByRole('button', { name: /^(Install|Update) KillSwitch$/ })).toHaveCount(0)
  page.once('dialog', (dialog) => dialog.dismiss())
  await killSwitch.getByRole('button', { name: 'Let Porto manage updates' }).click()
  expect(fixture.requests.some((request) => request.method === 'POST')).toBe(false)
  page.once('dialog', (dialog) => dialog.accept())
  await killSwitch.getByRole('button', { name: 'Let Porto manage updates' }).click()
  await expect.poll(() => fixture.requests.find((request) => request.path.endsWith('/kill-switch/install'))?.body).toEqual({ adopt: true })
})
