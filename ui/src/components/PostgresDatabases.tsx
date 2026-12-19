import { useState } from 'react'
import type { FormEvent } from 'react'
import { apiGet, apiSend, errorMessage } from '../api'
import { writeClipboard } from '../clipboard'
import type { PostgresCluster, PostgresConnection, PostgresInventory, PostgresRetained } from '../databaseTypes'
import type { LocalOperation } from '../deliveryTypes'
import { formatRelativeTime } from '../format'
import { usePolledResource } from '../hooks'
import { useKubernetesStatus } from '../kubernetes'
import { useMessages } from '../useMessages'
import type { KubernetesContext, KubernetesPortForward, LampState } from '../types'
import { Inspector } from './Inspector'
import { InventoryList } from './InventoryList'
import { KubernetesContextSelect } from './KubernetesContextSelect'
import { ControlBar, RuntimeGate, SectionRail, UnavailableNotice } from './SectionChrome'
import { StatusLamp } from './StatusLamp'

const BASE = '/api/databases/postgres'
const LAMPS: Record<PostgresCluster['state'], LampState> = {
  ready: 'running', starting: 'starting', degraded: 'crashed', stopping: 'starting', stopped: 'stopped', deleting: 'starting',
}
const EMPTY_DRAFT = { name: '', namespace: 'default', database: 'app', instances: '1', storageGiB: '1', version: '' }

const clusterKey = (cluster: Pick<PostgresCluster, 'name' | 'namespace'>) => `${cluster.namespace}/${cluster.name}`

export function PostgresDatabases({
  enabled,
  context,
  contexts,
  onContextChange,
}: {
  enabled: boolean
  context: string
  contexts: KubernetesContext[]
  onContextChange: (context: string) => void
}) {
  const { notifyError, notifyNotice } = useMessages()
  const [createOpen, setCreateOpen] = useState(false)
  const [draft, setDraft] = useState(EMPTY_DRAFT)
  const [busy, setBusy] = useState('')
  const [selectedKey, setSelectedKey] = useState<string | null>(null)
  const status = useKubernetesStatus(context, enabled)
  const available = !status.loading && !status.error && (status.data?.available ?? false)
  const query = `context=${encodeURIComponent(context)}`
  const inventory = usePolledResource<PostgresInventory | null>(
    (signal) => available ? apiGet(`${BASE}?${query}`, signal) : Promise.resolve(null),
    3000,
    [context, available],
    available ? `databases:postgres:${context}` : undefined,
  )
  const operations = usePolledResource<LocalOperation[]>(
    (signal) => available ? apiGet('/api/operations', signal) : Promise.resolve([]), 2000, [available],
  )
  const installation = (operations.data ?? [])
    .filter((operation) => operation.action === 'postgres.operator-install' && operation.resource === `kubernetes:${context}`)
    .sort((left, right) => right.startedAt.localeCompare(left.startedAt))[0]
  const installing = ['queued', 'running'].includes(installation?.status ?? '')
  const operator = inventory.data?.operator
  const installError = installing || operator?.ready ? '' : installation?.error ?? ''
  const clusters = inventory.data?.clusters ?? []
  const retained = inventory.data?.retained ?? []
  const selected = clusters.find((cluster) => clusterKey(cluster) === selectedKey) ?? null
  const updatable = operator?.managedBy === 'porto' && operator.version !== operator.availableVersion

  async function run(label: string, action: () => Promise<string>, failure: string) {
    if (busy) return
    setBusy(label)
    try {
      notifyNotice('databases', await action())
      inventory.reload()
    } catch (err) {
      notifyError('databases', errorMessage(err, failure))
    } finally {
      setBusy('')
    }
  }

  function installOperator() {
    void run('install', async () => {
      await apiSend(`${BASE}/operator`, 'POST', { context })
      operations.reload()
      return `CloudNativePG installation started in ${context}.`
    }, 'Unable to install CloudNativePG')
  }

  function create(event: FormEvent) {
    event.preventDefault()
    void run('create', async () => {
      const created = await apiSend<PostgresCluster>(`${BASE}/clusters`, 'POST', {
        context,
        name: draft.name.trim(),
        namespace: draft.namespace.trim(),
        database: draft.database.trim(),
        instances: Number(draft.instances),
        storageGiB: Number(draft.storageGiB),
        ...(draft.version ? { version: Number(draft.version) } : {}),
      })
      setDraft(EMPTY_DRAFT)
      setCreateOpen(false)
      setSelectedKey(clusterKey(created))
      return `Creating PostgreSQL ${created.name}.`
    }, 'Unable to create PostgreSQL')
  }

  function resourcePath(kind: 'clusters' | 'retained', cluster: Pick<PostgresCluster, 'name' | 'namespace'>) {
    return `${BASE}/${kind}/${encodeURIComponent(cluster.namespace)}/${encodeURIComponent(cluster.name)}`
  }

  const clusterPath = (cluster: PostgresCluster) => resourcePath('clusters', cluster)

  function setRunning(cluster: PostgresCluster, running: boolean) {
    void run('lifecycle', async () => {
      await apiSend(`${clusterPath(cluster)}/${running ? 'start' : 'stop'}?${query}`, 'POST')
      return `${running ? 'Starting' : 'Stopping'} ${cluster.name}.`
    }, `Unable to ${running ? 'start' : 'stop'} ${cluster.name}`)
  }

  function remove(cluster: PostgresCluster, eraseData: boolean) {
    const consequence = eraseData
      ? 'Its volumes and all data are permanently removed. Porto has no backup of it.'
      : 'Its volumes are kept, so you can restore it under the same name or erase the data later.'
    if (!window.confirm(`Delete PostgreSQL ${cluster.name} in ${cluster.namespace}? ${consequence}`)) return
    void run('delete', async () => {
      await apiSend(`${clusterPath(cluster)}?${query}&confirm=${encodeURIComponent(cluster.name)}${eraseData ? '&eraseData=true' : ''}`, 'DELETE')
      setSelectedKey(null)
      return eraseData ? `Deleting ${cluster.name} and its data.` : `Deleting ${cluster.name}. Its data is kept.`
    }, `Unable to delete ${cluster.name}`)
  }

  function restore(kept: PostgresRetained) {
    void run('restore', async () => {
      await apiSend(`${resourcePath('retained', kept)}/restore?${query}`, 'POST')
      setSelectedKey(clusterKey(kept))
      return `Restoring ${kept.name}. It gets a new password.`
    }, `Unable to restore ${kept.name}`)
  }

  function erase(kept: PostgresRetained) {
    if (!window.confirm(`Erase the data kept from PostgreSQL ${kept.name} in ${kept.namespace}? This cannot be undone. Porto has no backup of it.`)) return
    void run('erase', async () => {
      await apiSend(`${resourcePath('retained', kept)}?${query}&confirm=${encodeURIComponent(kept.name)}`, 'DELETE')
      return `Erased the data kept from ${kept.name}.`
    }, `Unable to erase ${kept.name}`)
  }

  const controls = (
    <ControlBar>
      <KubernetesContextSelect contexts={contexts} value={context} onChange={onContextChange} />
      <span className="filterResultCount" aria-live="polite">{clusters.length} cluster(s)</span>
      <button type="button" disabled={!operator?.ready} aria-expanded={createOpen} aria-controls="postgres-create" onClick={() => setCreateOpen((open) => !open)}>
        {createOpen ? 'Close' : 'New PostgreSQL'}
      </button>
      <button className="refreshControl" type="button" onClick={() => { status.reload(); inventory.reload(); operations.reload() }}>Refresh</button>
    </ControlBar>
  )

  return (
    <>
      <SectionRail title="PostgreSQL signal">
        <span className="fleetDatum">
          <StatusLamp state={!operator ? 'neutral' : operator.ready ? 'running' : installing || operator.installed ? 'starting' : 'stopped'} />
          {!operator ? 'Operator unknown' : operator.installed ? `CloudNativePG ${operator.version ?? ''}`.trim() : 'CloudNativePG not installed'}
        </span>
        <span className="fleetDatum"><small>Context</small><strong>{context || 'none'}</strong></span>
        {operator?.managedBy && <span className="fleetDatum"><small>Operator from</small><strong>{operator.managedBy === 'porto' ? 'Porto' : 'existing installation'}</strong></span>}
        <span className="fleetMessage">{clusters.filter((cluster) => cluster.state === 'ready').length} ready</span>
      </SectionRail>
      {controls}

      {operator?.ready && (
        <section className="drawerPanel portForwardPanel" id="postgres-create" hidden={!createOpen}>
          <div className="drawerPanelHeading">
            <div>
              <h3>Create PostgreSQL</h3>
              <p>CloudNativePG runs it in the selected cluster. Porto does not configure backups, so add them before storing data you cannot lose.</p>
            </div>
          </div>
          <form className="inspectorForm databaseForm" onSubmit={create}>
            <label>Name<input type="text" required maxLength={50} pattern="[a-z0-9]([a-z0-9-]*[a-z0-9])?" value={draft.name} onChange={(event) => setDraft({ ...draft, name: event.target.value })} /></label>
            <label>Namespace<input type="text" required value={draft.namespace} onChange={(event) => setDraft({ ...draft, namespace: event.target.value })} /></label>
            <label>Database<input type="text" required pattern="[a-z_][a-z0-9_]*" value={draft.database} onChange={(event) => setDraft({ ...draft, database: event.target.value })} /></label>
            <label>Instances<input type="number" required min="1" max="9" value={draft.instances} onChange={(event) => setDraft({ ...draft, instances: event.target.value })} /></label>
            <label>Storage (GiB)<input type="number" required min="1" max="4096" value={draft.storageGiB} onChange={(event) => setDraft({ ...draft, storageGiB: event.target.value })} /></label>
            <label>
              Version
              <select value={draft.version} onChange={(event) => setDraft({ ...draft, version: event.target.value })}>
                <option value="">Operator default</option>
                {[18, 17, 16, 15, 14].map((version) => <option key={version} value={version}>{version}</option>)}
              </select>
            </label>
            <div className="portForwardActions">
              <button type="submit" disabled={busy !== ''}>{busy === 'create' ? 'Creating...' : 'Create'}</button>
            </div>
          </form>
        </section>
      )}

      <div className="workArea">
        {status.loading || (available && inventory.loading) ? (
          <article className="empty" role="status"><p>Loading PostgreSQL...</p></article>
        ) : !available ? (
          <RuntimeGate label="Kubernetes" enabled={enabled} message={status.data?.message || status.error} />
        ) : !operator ? (
          <UnavailableNotice title="PostgreSQL is unavailable" message={inventory.error || 'Porto could not read this cluster.'} />
        ) : (
          <div className="databaseInventory">
            {inventory.error && <p className="errorLine" role="alert">{inventory.error}</p>}
            {(!operator.ready || updatable || installing) && (
              <section className="drawerPanel" aria-label="CloudNativePG operator">
                <h3>CloudNativePG operator</h3>
                <p role="status">{installing ? `Installing: ${installation.phase}` : operator.message}</p>
                {installError && <p className="errorLine" role="alert">{installError}</p>}
                {operator.managedBy !== 'external' && (!operator.installed || updatable || installError) && (
                  <button type="button" disabled={installing || busy !== ''} onClick={installOperator}>
                    {updatable ? `Update to ${operator.availableVersion}` : `Install CloudNativePG ${operator.availableVersion}`}
                  </button>
                )}
              </section>
            )}
            {operator.installed && (
              <InventoryList
                items={clusters}
                getKey={clusterKey}
                columnsTemplate="12px minmax(150px,1.2fr) minmax(110px,0.8fr) minmax(90px,0.6fr) minmax(80px,0.5fr) minmax(80px,0.5fr)"
                getLamp={(cluster) => LAMPS[cluster.state] ?? 'neutral'}
                getLampLabel={(cluster) => cluster.state}
                selectedKey={selectedKey}
                onSelect={(cluster) => setSelectedKey(clusterKey(cluster))}
                ariaLabel="PostgreSQL clusters"
                emptyMessage="No PostgreSQL clusters in this context yet."
                columns={[
                  { header: 'Name', render: (cluster) => <strong>{cluster.name}</strong> },
                  { header: 'Namespace', className: 'mono', render: (cluster) => cluster.namespace },
                  { header: 'State', render: (cluster) => cluster.state },
                  { header: 'Ready', className: 'mono', render: (cluster) => `${cluster.readyInstances}/${cluster.instances}` },
                  { header: 'Storage', className: 'mono', render: (cluster) => cluster.storage || 'unknown' },
                ]}
              />
            )}
            {retained.length > 0 && (
              <section className="drawerPanel" aria-label="Kept data">
                <h3>Kept data</h3>
                <p>Volumes from deleted clusters. They use disk space until you restore or erase them.</p>
                <ul className="retainedDatabases">
                  {retained.map((kept) => (
                    <li key={clusterKey(kept)}>
                      <div>
                        <strong>{kept.name}</strong>
                        <small>{[kept.namespace, `${kept.volumes.length} volume(s)`, kept.storage, `deleted ${formatRelativeTime(kept.deletedAt)}`].filter(Boolean).join(' / ')}</small>
                      </div>
                      <div className="maintenanceBar">
                        <button type="button" aria-label={`Restore ${kept.name}`} disabled={busy !== '' || !operator.ready} onClick={() => restore(kept)}>Restore</button>
                        <button type="button" className="destructiveAction" aria-label={`Erase data of ${kept.name}`} disabled={busy !== ''} onClick={() => erase(kept)}>Erase data</button>
                      </div>
                    </li>
                  ))}
                </ul>
              </section>
            )}
          </div>
        )}

        {available && selected && (
          <Inspector title={selected.name} subtitle={`PostgreSQL in ${selected.namespace}`} onClose={() => setSelectedKey(null)}>
            <section className="drawerPanel">
              <h3>Cluster detail</h3>
              <dl className="runtimeGrid">
                <div><dt>State</dt><dd>{selected.state}</dd></div>
                <div><dt>Operator phase</dt><dd>{selected.phase || 'pending'}</dd></div>
                <div><dt>Primary</dt><dd>{selected.primary || 'not elected'}</dd></div>
                <div><dt>Image</dt><dd>{selected.image || 'operator default'}</dd></div>
                <div><dt>Created</dt><dd>{formatRelativeTime(selected.createdAt)}</dd></div>
                <div><dt>Managed by</dt><dd>{selected.managed ? 'Porto' : 'something else'}</dd></div>
              </dl>
              {selected.managed ? (
                <div className="maintenanceBar">
                  {selected.state === 'stopped' || selected.state === 'stopping'
                    ? <button type="button" disabled={busy !== ''} onClick={() => setRunning(selected, true)}>Start</button>
                    : <button type="button" disabled={busy !== '' || selected.state === 'deleting'} onClick={() => setRunning(selected, false)}>Stop</button>}
                  <button type="button" disabled={busy !== ''} onClick={() => remove(selected, false)}>Delete, keep data</button>
                  <button type="button" className="destructiveAction" disabled={busy !== ''} onClick={() => remove(selected, true)}>Delete with data</button>
                </div>
              ) : <p>Porto did not create this cluster, so it is read-only here.</p>}
            </section>
            <PostgresConnectionPanel key={clusterKey(selected)} cluster={selected} path={clusterPath(selected)} context={context} />
          </Inspector>
        )}
      </div>
    </>
  )
}

function PostgresConnectionPanel({ cluster, path, context }: { cluster: PostgresCluster; path: string; context: string }) {
  const { notifyError, notifyNotice } = useMessages()
  const [password, setPassword] = useState('')
  const [localPort, setLocalPort] = useState(0)
  const [busy, setBusy] = useState(false)
  const query = `context=${encodeURIComponent(context)}`
  const connection = usePolledResource<PostgresConnection>((signal) => apiGet(`${path}/connection?${query}`, signal), 0, [path, query, cluster.state])

  async function run(action: () => Promise<void>, failure: string) {
    if (busy) return
    setBusy(true)
    try {
      await action()
    } catch (err) {
      notifyError('databases', errorMessage(err, failure))
    } finally {
      setBusy(false)
    }
  }

  const reveal = () => apiGet<PostgresConnection>(`${path}/connection?${query}&reveal=true`)

  async function togglePassword() {
    if (password) setPassword('')
    else await run(async () => { setPassword((await reveal()).password ?? '') }, 'Unable to read the password')
  }

  async function copyURL() {
    await run(async () => {
      const value = await reveal()
      const host = localPort ? `127.0.0.1:${localPort}` : `${value.host}:${value.port}`
      await writeClipboard(`postgresql://${encodeURIComponent(value.username)}:${encodeURIComponent(value.password ?? '')}@${host}/${encodeURIComponent(value.database)}`)
      notifyNotice('databases', `Copied the ${localPort ? 'localhost' : 'in-cluster'} connection URL, including its password.`)
    }, 'Unable to copy the connection URL')
  }

  async function forward(value: PostgresConnection) {
    await run(async () => {
      const result = await apiSend<KubernetesPortForward>(`/api/kubernetes/port-forwards?${query}`, 'POST', {
        namespace: cluster.namespace, resourceType: 'service', resourceName: value.service, localPort: 0, remotePort: value.port,
      })
      setLocalPort(result.localPort)
      notifyNotice('databases', `${cluster.name} is reachable on 127.0.0.1:${result.localPort}. Stop it under Port forwards.`)
    }, 'Unable to forward PostgreSQL to localhost')
  }

  const value = connection.data
  return (
    <section className="drawerPanel">
      <h3>Connection</h3>
      {!value ? <p role="status">{connection.error || 'Loading connection details...'}</p> : (
        <>
          <dl className="runtimeGrid">
            <div><dt>Host</dt><dd>{value.host}:{value.port}</dd></div>
            <div><dt>Read-only host</dt><dd>{value.readOnlyHost}:{value.port}</dd></div>
            <div><dt>Database</dt><dd>{value.database}</dd></div>
            <div><dt>User</dt><dd>{value.username}</dd></div>
            <div><dt>Password</dt><dd>{password || 'hidden'}</dd></div>
            <div><dt>Secret</dt><dd>{value.secret}</dd></div>
            {localPort > 0 && <div><dt>Localhost</dt><dd>127.0.0.1:{localPort}</dd></div>}
          </dl>
          <div className="maintenanceBar">
            <button type="button" disabled={busy || cluster.state !== 'ready' || localPort > 0} onClick={() => void forward(value)}>Forward to localhost</button>
            <button type="button" disabled={busy} onClick={() => void togglePassword()}>{password ? 'Hide password' : 'Show password'}</button>
            <button type="button" disabled={busy} onClick={() => void copyURL()}>Copy URL</button>
          </div>
        </>
      )}
    </section>
  )
}
