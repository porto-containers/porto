import { useState } from 'react'
import type { FormEvent } from 'react'
import { apiGet, apiSend, errorMessage } from '../api'
import type { SQLiteDatabase, SQLiteInventory, SQLiteTable } from '../databaseTypes'
import { bytesLabel } from '../dataTypes'
import { usePolledResource } from '../hooks'
import { useMessages } from '../useMessages'
import { Inspector } from './Inspector'
import { InventoryList } from './InventoryList'
import { ControlBar, RuntimeGate, SectionRail } from './SectionChrome'
import { StatusLamp } from './StatusLamp'

const BASE = '/api/databases/sqlite'

export function SQLiteDatabases({ enabled }: { enabled: boolean }) {
  const { notifyError, notifyNotice } = useMessages()
  const [createOpen, setCreateOpen] = useState(false)
  const [name, setName] = useState('')
  const [busy, setBusy] = useState(false)
  const [selectedID, setSelectedID] = useState<string | null>(null)
  const inventory = usePolledResource<SQLiteInventory | null>(
    (signal) => enabled ? apiGet(BASE, signal) : Promise.resolve(null), 5000, [enabled], enabled ? 'databases:sqlite' : undefined,
  )
  const databases = inventory.data?.databases ?? []
  const status = inventory.data?.status
  const selected = databases.find((database) => database.id === selectedID) ?? null

  async function run(action: () => Promise<string>, failure: string) {
    if (busy) return
    setBusy(true)
    try {
      notifyNotice('databases', await action())
      inventory.reload()
    } catch (err) {
      notifyError('databases', errorMessage(err, failure))
    } finally {
      setBusy(false)
    }
  }

  function create(event: FormEvent) {
    event.preventDefault()
    void run(async () => {
      const created = await apiSend<SQLiteDatabase>(BASE, 'POST', { name: name.trim() })
      setName('')
      setCreateOpen(false)
      setSelectedID(created.id)
      return `Created SQLite database ${created.name}.`
    }, 'Unable to create the SQLite database')
  }

  function remove(database: SQLiteDatabase) {
    if (!window.confirm(`Delete SQLite database ${database.name}? Its file and all data are permanently removed.`)) return
    void run(async () => {
      await apiSend(`${BASE}/${encodeURIComponent(database.name)}?confirm=${encodeURIComponent(database.name)}`, 'DELETE')
      setSelectedID(null)
      return `Deleted ${database.name}.`
    }, `Unable to delete ${database.name}`)
  }

  return (
    <>
      <SectionRail title="SQLite signal">
        <span className="fleetDatum">
          <StatusLamp state={!enabled ? 'stopped' : inventory.error || status?.state === 'error' ? 'crashed' : status?.state === 'ready' ? 'running' : 'neutral'} />
          sql-not-so-lite {status?.version ?? ''}
        </span>
        {status?.managedBy && <span className="fleetDatum"><small>Daemon from</small><strong>{status.managedBy === 'porto' ? 'Porto' : 'existing installation'}</strong></span>}
        {status?.endpoint && <span className="fleetDatum"><small>Endpoint</small><strong>{status.endpoint}</strong></span>}
      </SectionRail>
      <ControlBar>
        <span className="filterResultCount" aria-live="polite">{databases.length} database(s)</span>
        <button type="button" disabled={!enabled} aria-expanded={createOpen} aria-controls="sqlite-create" onClick={() => setCreateOpen((open) => !open)}>
          {createOpen ? 'Close' : 'New SQLite database'}
        </button>
        <button className="refreshControl" type="button" onClick={inventory.reload}>Refresh</button>
      </ControlBar>
      <section className="drawerPanel portForwardPanel" id="sqlite-create" hidden={!createOpen || !enabled}>
        <div className="drawerPanelHeading">
          <div>
            <h3>Create SQLite database</h3>
            <p>sql-not-so-lite stores it and serves it over HTTP and gRPC. The first use may download the pinned release.</p>
          </div>
        </div>
        <form className="inspectorForm databaseForm" onSubmit={create}>
          <label>Name<input type="text" required maxLength={64} value={name} onChange={(event) => setName(event.target.value)} /></label>
          <div className="portForwardActions"><button type="submit" disabled={busy}>{busy ? 'Working...' : 'Create'}</button></div>
        </form>
      </section>
      <div className="workArea">
        {!enabled ? (
          <RuntimeGate label="sql-not-so-lite" enabled={false} message="SQLite support is optional and off by default. Enable the sql-not-so-lite integration to create and browse databases." />
        ) : inventory.loading ? (
          <article className="empty" role="status"><p>Loading SQLite databases...</p></article>
        ) : (
          <div className="databaseInventory">
            {inventory.error && <p className="errorLine" role="alert">{inventory.error}</p>}
            <InventoryList
              items={databases}
              getKey={(database) => database.id}
              columnsTemplate="12px minmax(140px,1fr) minmax(100px,0.6fr) minmax(180px,1.6fr) minmax(80px,0.4fr)"
              getLamp={(database) => database.available ? 'running' : 'crashed'}
              getLampLabel={(database) => database.available ? 'available' : 'unavailable'}
              selectedKey={selectedID}
              onSelect={(database) => setSelectedID(database.id)}
              ariaLabel="SQLite databases"
              emptyMessage="No SQLite databases yet. Create one, or add a project that contains a SQLite file."
              columns={[
                { header: 'Name', render: (database) => <strong>{database.name}</strong> },
                { header: 'Source', render: (database) => database.project || (database.kind === 'managed' ? 'sql-not-so-lite' : 'discovered') },
                { header: 'Path', className: 'mono', render: (database) => database.path },
                { header: 'Size', className: 'mono', render: (database) => bytesLabel(database.sizeBytes) },
              ]}
            />
          </div>
        )}
        {enabled && selected && (
          <Inspector title={selected.name} subtitle={selected.project ? `SQLite in ${selected.project}` : 'SQLite'} onClose={() => setSelectedID(null)}>
            <section className="drawerPanel">
              <h3>Database detail</h3>
              <dl className="runtimeGrid">
                <div><dt>Path</dt><dd>{selected.path}</dd></div>
                <div><dt>Size</dt><dd>{bytesLabel(selected.sizeBytes)}</dd></div>
              </dl>
              {selected.kind === 'managed'
                ? <div className="maintenanceBar"><button type="button" className="destructiveAction" disabled={busy} onClick={() => remove(selected)}>Delete</button></div>
                : <p>This file belongs to a project. Porto never deletes it.</p>}
            </section>
            <SQLiteSchema key={selected.id} id={selected.id} />
          </Inspector>
        )}
      </div>
    </>
  )
}

function SQLiteSchema({ id }: { id: string }) {
  const schema = usePolledResource<SQLiteTable[]>((signal) => apiGet(`${BASE}/schema?id=${encodeURIComponent(id)}`, signal), 0, [id])
  return (
    <section className="drawerPanel" aria-label="Schema">
      <h3>Schema</h3>
      {schema.error ? <p className="errorLine" role="alert">{schema.error}</p>
        : schema.loading ? <p role="status">Loading schema...</p>
          : !schema.data?.length ? <p>No tables yet.</p>
            : schema.data.map((table) => (
              <details key={table.name}>
                <summary>{table.name} <small>{table.rowCount.toLocaleString()} row(s)</small></summary>
                <dl className="runtimeGrid">
                  {table.columns.map((column) => (
                    <div key={column.name}><dt>{column.name}</dt><dd>{[column.type || 'any', column.primaryKey && 'primary key', !column.nullable && 'not null'].filter(Boolean).join(', ')}</dd></div>
                  ))}
                </dl>
              </details>
            ))}
    </section>
  )
}
