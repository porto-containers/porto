import { useState } from 'react'
import { PostgresDatabases } from '../components/PostgresDatabases'
import { SQLiteDatabases } from '../components/SQLiteDatabases'
import type { KubernetesContext, Settings } from '../types'

type Engine = 'postgres' | 'sqlite'

const ENGINES: Array<{ id: Engine; label: string }> = [
  { id: 'postgres', label: 'PostgreSQL' },
  { id: 'sqlite', label: 'SQLite' },
]

export function Databases({
  settings,
  context,
  contexts,
  onContextChange,
}: {
  settings: Settings | null
  context: string
  contexts: KubernetesContext[]
  onContextChange: (context: string) => void
}) {
  const [selected, setSelected] = useState<Engine | null>(null)
  if (!settings) return <article className="empty" role="status"><p>Loading databases...</p></article>
  const engine = selected ?? (settings.sqlNotSoLiteEnabled && !settings.kubernetesEnabled ? 'sqlite' : 'postgres')
  return (
    <>
      <div className="databaseEngines" role="group" aria-label="Database engine">
        {ENGINES.map(({ id, label }) => (
          <button key={id} type="button" aria-pressed={engine === id} onClick={() => setSelected(id)}>{label}</button>
        ))}
      </div>
      {engine === 'postgres'
        ? <PostgresDatabases key={context} enabled={settings.kubernetesEnabled} context={context} contexts={contexts} onContextChange={onContextChange} />
        : <SQLiteDatabases enabled={settings.sqlNotSoLiteEnabled} />}
    </>
  )
}
