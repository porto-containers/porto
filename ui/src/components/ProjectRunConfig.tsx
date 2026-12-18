import { useState, type FormEvent } from 'react'
import { apiGet, apiSend, errorMessage } from '../api'
import { usePolledResource } from '../hooks'
import { useMessages } from '../useMessages'
import type { Project, RunConfig, RunPreset } from '../types'

const CUSTOM = 'custom'

export function ProjectRunConfig({ project, onSaved }: { project: Project; onSaved: () => void }) {
  const { notifyError, notifyNotice } = useMessages()
  const [editing, setEditing] = useState(false)
  const [busy, setBusy] = useState(false)
  const [presetID, setPresetID] = useState(CUSTOM)
  const [command, setCommand] = useState('')
  const [readinessPath, setReadinessPath] = useState('')
  const [readinessBody, setReadinessBody] = useState('')
  const [stopCommand, setStopCommand] = useState('')
  const [model, setModel] = useState('')
  const [extraArguments, setExtraArguments] = useState('')
  const { data } = usePolledResource<RunPreset[]>(
    (signal) => apiGet('/api/run-presets', signal),
    60000,
    [],
    'localhost:run-presets',
  )
  const presets = data ?? []
  const preset = presets.find((candidate) => candidate.id === presetID)
  const composeProject = project.strategy === 'compose'
  const customized = Boolean(project.runCommand || project.readinessPath || project.readinessBody || project.stopCommand)
  const headingID = `run-config-${project.id}`

  function edit() {
    setPresetID(CUSTOM)
    setCommand(project.runCommand ?? '')
    setReadinessPath(project.readinessPath || '/')
    setReadinessBody(project.readinessBody ?? '')
    setStopCommand(project.stopCommand ?? '')
    setModel('')
    setExtraArguments('')
    setEditing(true)
  }

  function selectPreset(id: string) {
    const selected = presets.find((candidate) => candidate.id === id)
    setPresetID(id)
    setReadinessPath(selected?.readinessPath ?? (project.readinessPath || '/'))
    setReadinessBody(selected ? '' : project.readinessBody ?? '')
    setStopCommand(selected ? '' : project.stopCommand ?? '')
  }

  async function save(body: Record<string, string>) {
    setBusy(true)
    try {
      const result = await apiSend<RunConfig>(`/api/projects/${project.id}/run-config`, 'POST', body)
      notifyNotice('localhost-ing', `Saved run configuration for ${project.name}.${result.restartRequired ? ' Restart it to apply the change.' : ''}`)
      setEditing(false)
      onSaved()
    } catch (err) {
      notifyError('localhost-ing', errorMessage(err, 'Unable to save run configuration'))
    } finally {
      setBusy(false)
    }
  }

  function submit(event: FormEvent) {
    event.preventDefault()
    const readiness = { readinessPath, readinessBody }
    if (preset) void save({ preset: preset.id, model, arguments: extraArguments, ...readiness, stopCommand })
    else void save(composeProject ? readiness : { command, ...readiness, stopCommand })
  }

  return (
    <section className="drawerPanel projectRunConfig" aria-labelledby={headingID}>
      <h3 id={headingID}>Run configuration</h3>
      {!editing ? (
        <>
          <p>
            {project.runCommand ? 'Custom command' : 'Detected command'}. Ready when <code>{project.readinessBody ? 'POST ' : ''}{project.readinessPath || '/'}</code> returns HTTP 200.
            {project.stopCommand && <> Stops with <code>{project.stopCommand}</code>.</>}
          </p>
          <div className="runConfigActions">
            <button type="button" disabled={busy} onClick={edit}>Edit run configuration</button>
            {customized && (
              <button type="button" disabled={busy} onClick={() => save({ command: '', readinessPath: '', readinessBody: '', stopCommand: '' })}>Restore detected defaults</button>
            )}
          </div>
        </>
      ) : (
        <form onSubmit={submit}>
          {!composeProject && (
            <label>
              Preset
              <select value={presetID} disabled={busy} onChange={(event) => selectPreset(event.target.value)}>
                <option value={CUSTOM}>Custom command</option>
                <optgroup label="AI inference engines">
                  {presets.map((option) => <option key={option.id} value={option.id}>{option.name}</option>)}
                </optgroup>
              </select>
            </label>
          )}
          {preset ? (
            <>
              <p>{preset.description}</p>
              <label>
                Model
                <input required value={model} placeholder={preset.modelHint} disabled={busy} onChange={(event) => setModel(event.target.value)} />
              </label>
              <label>
                Extra arguments
                <input value={extraArguments} placeholder={preset.argumentsHint} disabled={busy} onChange={(event) => setExtraArguments(event.target.value)} />
              </label>
            </>
          ) : !composeProject && (
            <label>
              Run command
              <input value={command} placeholder={project.command} disabled={busy} onChange={(event) => setCommand(event.target.value)} />
            </label>
          )}
          <label>
            Readiness path
            <input required value={readinessPath} placeholder="/" disabled={busy} onChange={(event) => setReadinessPath(event.target.value)} />
          </label>
          <label>
            Readiness JSON body (optional, sent with POST)
            <textarea rows={3} spellCheck={false} value={readinessBody} disabled={busy} onChange={(event) => setReadinessBody(event.target.value)} />
          </label>
          {!composeProject && (
            <label>
              Stop command (optional)
              <input value={stopCommand} placeholder="Termination signals" disabled={busy} onChange={(event) => setStopCommand(event.target.value)} />
            </label>
          )}
          <div className="runConfigActions">
            <button type="submit" disabled={busy}>Save run configuration</button>
            <button type="button" disabled={busy} onClick={() => setEditing(false)}>Cancel</button>
          </div>
        </form>
      )}
    </section>
  )
}
