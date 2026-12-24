import { useState, type FormEvent } from 'react'
import { apiGet, apiSend, errorMessage } from '../api'
import { ControlBar, SectionRail, UnavailableNotice } from '../components/SectionChrome'
import { StatusLamp } from '../components/StatusLamp'
import { bytesLabel } from '../dataTypes'
import { usePolledResource } from '../hooks'
import { useMessages } from '../useMessages'
import type { InferenceConfig, InferenceEngine, InferenceInventory, InferenceModel, LampState } from '../types'

const SOURCE = 'inference'
const HOST = '127.0.0.1'
// Matches the daemon: leave a quarter of memory for the context and the system.
const STREAMING_MEMORY_SHARE = 0.75

function size(bytes: number): string {
  return bytes > 0 ? bytesLabel(bytes) : 'size unknown'
}

function lamp(status: string): LampState {
  return status === 'running' || status === 'starting' || status === 'stopped' ? status : 'crashed'
}

function mtpHint(model?: InferenceModel): string {
  if (model?.mtp === false) return 'This model has no built-in draft block that ds4 can use. DeepSeek models can use a DSpark file from the models folder instead.'
  if (model?.mtp) return 'Drafts tokens ahead with --mtp. The speedup depends on the text, and some prompts get slower.'
  return 'Adds --mtp for models with a built-in draft block. Porto checks the model once it is on this computer.'
}

export function Inference() {
  const { data, error, loading, reload } = usePolledResource<InferenceInventory>(
    (signal) => apiGet('/api/inference/engines', signal), 2000, [], 'inference:engines',
  )
  const [adding, setAdding] = useState(false)
  const engines = data?.engines ?? []
  const running = engines.filter((engine) => engine.status === 'running').length

  return (
    <>
      <SectionRail title="Inference signal">
        <span className="fleetDatum"><StatusLamp state={running > 0 ? 'running' : 'stopped'} />Running <strong>{running}</strong></span>
        <span className="fleetDatum"><small>Engines</small><strong>{engines.length}</strong></span>
        {data !== null && data.memoryBytes > 0 && <span className="fleetDatum"><small>Memory</small><strong>{size(data.memoryBytes)}</strong></span>}
      </SectionRail>
      <ControlBar>
        <span className="filterResultCount">Local model servers with an OpenAI-compatible API</span>
        <div className="toolbarActions">
          {data?.supported && engines.length > 0 && <button type="button" aria-expanded={adding} onClick={() => setAdding((value) => !value)}>Add engine</button>}
          <button className="refreshControl" type="button" onClick={reload}>Refresh</button>
        </div>
      </ControlBar>
      <div className="workArea">
        <section className="channelBoard" aria-label="Inference engines">
          {error && <UnavailableNotice title="Inference engines are unavailable" message={error} />}
          {loading && data === null && <p role="status">Loading inference engines...</p>}
          {data !== null && !data.supported && <UnavailableNotice title="ds4 does not run on Windows" message="Use macOS or Linux to run ds4 with Porto." />}
          {data?.supported && (adding || engines.length === 0) && <AddEngine onAdded={() => { setAdding(false); reload() }} />}
          {engines.map((engine) => <EnginePanel key={engine.projectId} engine={engine} memoryBytes={data?.memoryBytes ?? 0} reload={reload} />)}
        </section>
      </div>
    </>
  )
}

function AddEngine({ onAdded }: { onAdded: () => void }) {
  const { notifyError, notifyNotice } = useMessages()
  const [path, setPath] = useState('')
  const [busy, setBusy] = useState(false)

  async function submit(event: FormEvent) {
    event.preventDefault()
    setBusy(true)
    try {
      const result = await apiSend<{ count: number }>('/api/scan', 'POST', { roots: [path.trim()], depth: 1 })
      if (result.count === 0) notifyError(SOURCE, `No ds4 checkout found in ${path.trim()}.`)
      else {
        notifyNotice(SOURCE, `Added ${path.trim()}.`)
        onAdded()
      }
    } catch (err) {
      notifyError(SOURCE, errorMessage(err, 'Unable to add the engine'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <section className="inferenceEngine" aria-labelledby="add-engine">
      <h2 id="add-engine">Add a ds4 engine</h2>
      <p>Clone <code>https://github.com/antirez/ds4</code>, run <code>make</code> in it, then enter its folder.</p>
      <form className="inferenceFolder" onSubmit={submit}>
        <label>ds4 folder<input required value={path} placeholder="~/ds4" disabled={busy} onChange={(event) => setPath(event.target.value)} /></label>
        <button type="submit" disabled={busy}>{busy ? 'Adding...' : 'Add engine'}</button>
      </form>
    </section>
  )
}

type Draft = InferenceConfig & { port: string; context: string }

function EnginePanel({ engine, memoryBytes, reload }: { engine: InferenceEngine; memoryBytes: number; reload: () => void }) {
  const { notifyError, notifyNotice } = useMessages()
  const [edited, setEdited] = useState<Draft | null>(null)
  const [busy, setBusy] = useState(false)
  const draft: Draft = edited ?? {
    ...engine.config,
    port: engine.pinnedPort ? String(engine.pinnedPort) : '',
    context: engine.config.contextTokens ? String(engine.config.contextTokens) : '',
  }
  const url = `/api/inference/engines/${engine.projectId}`
  const servable = engine.models.filter((candidate) => candidate.kind === 'model')
  const onDisk = servable.filter((candidate) => candidate.available)
  const remote = servable.filter((candidate) => !candidate.available)
  const model = servable.find((candidate) => candidate.id === draft.model)
  const encoder = model && engine.models.find((candidate) => candidate.id === model.visionId)
  const missing = [model, draft.vision ? encoder : undefined].filter((item): item is InferenceModel => item !== undefined && !item.available)
  const missingBytes = missing.reduce((total, item) => total + item.sizeBytes, 0)
  const downloading = engine.download?.status === 'running'
  const active = engine.status === 'running' || engine.status === 'starting'
  const folderChanged = draft.modelsDir.trim() !== engine.config.modelsDir
  const streamingAdvised = (item: InferenceModel) => memoryBytes > 0 && item.residentBytes > STREAMING_MEMORY_SHARE * memoryBytes
  const draftFiles = engine.models.filter((candidate) => candidate.kind === 'draft').map((candidate) => candidate.file)
  const draftFile = draft.drafts?.[draft.model] ?? ''
  const drafting = draftFile !== '' || (draft.mtp && model?.mtp !== false)
  const commandEdited = draft.commands?.[draft.model] !== undefined
  const id = `engine-${engine.projectId}`

  const change = (values: Partial<Draft>) => setEdited({ ...draft, ...values })

  function selectModel(value: string) {
    const next = servable.find((candidate) => candidate.id === value)
    const nextEncoder = engine.models.find((candidate) => candidate.id === next?.visionId)
    change({ model: value, vision: nextEncoder?.available ?? false, ssdStreaming: next !== undefined && streamingAdvised(next) })
  }

  function selectDraft(file: string) {
    const drafts = { ...draft.drafts }
    if (file) drafts[draft.model] = file
    else delete drafts[draft.model]
    change({ drafts })
  }

  async function act(action: () => Promise<string>, failure: string) {
    setBusy(true)
    try {
      const notice = await action()
      if (notice) notifyNotice(SOURCE, notice)
      return true
    } catch (err) {
      notifyError(SOURCE, errorMessage(err, failure))
      return false
    } finally {
      setBusy(false)
      reload()
    }
  }

  function send(method: 'PUT' | 'POST', suffix = '') {
    const { port, context, ...config } = draft
    return apiSend(`${url}${suffix}`, method, { ...config, contextTokens: Number(context || 0), port: Number(port || 0) })
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const start = ((event.nativeEvent as SubmitEvent).submitter as HTMLButtonElement | null)?.value === 'start'
    const saved = await act(async () => {
      if (missing.length > 0) {
        await send('POST', '/download')
        return `Downloading ${missing.map((item) => item.id).join(' and ')}.`
      }
      await send('PUT')
      if (!start) return `Saved ${engine.name}.`
      await apiSend(`/api/projects/${engine.projectId}/${active ? 'restart' : 'start'}?noPull=1`, 'POST')
      return `Starting ${engine.name}.`
    }, missing.length > 0 ? 'Unable to start the download' : 'Unable to save the engine')
    if (saved) setEdited(null)
  }

  async function updateEngine() {
    const branch = window.prompt('Branch to update to (leave empty to keep the current one)', engine.branch ?? 'main')
    if (branch === null) return
    await act(async () => {
      const result = await apiSend<{ message: string }>(`${url}/update`, 'POST', { branch: branch.trim() })
      return `${result.message}${active ? ' Restart the engine to use it.' : ''}`
    }, 'Unable to update ds4')
  }

  async function checkFolder() {
    // The daemon only reads folders that were saved, so checking one saves the form.
    const checked = await act(async () => { await send('PUT'); return '' }, 'Unable to read the models folder')
    if (checked) setEdited(null)
  }

  return (
    <section className="inferenceEngine" aria-labelledby={id}>
      <header className="inferenceHeader">
        <div>
          <h2 id={id}>{engine.name}</h2>
          <p>{engine.path}{engine.branch && ` · ${engine.branch}`}</p>
        </div>
        <span className="inferenceState"><StatusLamp state={lamp(engine.status)} />{engine.status}</span>
      </header>
      {engine.error && <p className="fieldWarning" role="alert">{engine.error}</p>}
      {!engine.built && <p className="fieldWarning">ds4-server is not built yet. Select Build ds4 or run <code>make</code> in the folder above.</p>}
      {engine.status === 'running' && <p>API: <code>http://{HOST}:{engine.port}/v1</code></p>}
      {engine.status === 'starting' && <p>Waiting for the health check. Large models can take several minutes. Logs are in <a href="#/localhost-ing">localhost-ing</a>.</p>}
      {engine.status === 'crashed' && <p className="fieldWarning">The engine stopped unexpectedly. Its logs are in <a href="#/localhost-ing">localhost-ing</a>.</p>}

      {engine.download && engine.download.status !== 'succeeded' && (
        <div className="inferenceDownload" role="status">
          {downloading ? (
            <>
              <strong>Downloading {engine.download.current}{engine.download.percent !== undefined && ` · ${engine.download.percent}%`}</strong>
              <progress aria-label={`Download progress for ${engine.download.current}`} max={100} value={engine.download.percent} />
              {engine.download.message && <p><code>{engine.download.message}</code></p>}
              <div><button type="button" disabled={busy} onClick={() => void act(async () => { await apiSend(`${url}/download`, 'DELETE'); return 'Canceling the download.' }, 'Unable to cancel the download')}>Cancel download</button></div>
            </>
          ) : <p className={engine.download.status === 'failed' ? 'fieldWarning' : undefined}>{engine.download.message}</p>}
        </div>
      )}

      <form onSubmit={save}>
        <div className="inferenceFolder">
          <label>Models folder<input required value={draft.modelsDir} disabled={busy || downloading} onChange={(event) => change({ modelsDir: event.target.value })} /></label>
          <button type="button" disabled={busy || downloading || !folderChanged || draft.modelsDir.trim() === ''} onClick={() => void checkFolder()}>Check folder</button>
        </div>
        <div className="inferenceFields">
          <label>
            Model
            <select required value={model ? draft.model : ''} disabled={busy || downloading || folderChanged} onChange={(event) => selectModel(event.target.value)}>
              <option value="" disabled>Choose a model</option>
              {onDisk.length > 0 && <optgroup label="On this computer">{onDisk.map((item) => <option key={item.id} value={item.id}>{item.id} · {size(item.sizeBytes)}</option>)}</optgroup>}
              {remote.length > 0 && <optgroup label="Available to download">{remote.map((item) => <option key={item.id} value={item.id}>{item.id} · {size(item.sizeBytes)}</option>)}</optgroup>}
            </select>
          </label>
          <label>Host<input readOnly value={HOST} /></label>
          <label>Port<input type="number" min={1} max={65535} placeholder="Automatic" value={draft.port} disabled={busy} onChange={(event) => change({ port: event.target.value })} /></label>
          <label>Context tokens<input type="number" min={1} max={10000000} placeholder="Engine default" value={draft.context} disabled={busy || commandEdited} onChange={(event) => change({ context: event.target.value })} /></label>
          <label>
            Health check
            <select value={draft.readiness} disabled={busy} onChange={(event) => change({ readiness: event.target.value as InferenceConfig['readiness'] })}>
              <option value="server">Server responds</option>
              <option value="answer">Model answers a prompt</option>
            </select>
          </label>
          <label>Extra arguments<input value={draft.arguments} placeholder="--prefill-chunk 1024" disabled={busy || commandEdited} onChange={(event) => change({ arguments: event.target.value })} /></label>
        </div>
        {model && <p>{model.description}</p>}
        {commandEdited && <p>{draft.model} uses an edited launch command. Reset it to use the locked options here.</p>}
        {encoder && (
          <label className="toggleRow">
            <span><strong>Image input</strong><small>{encoder.available ? 'Vision encoder found.' : `Also downloads ${encoder.id}${encoder.sizeBytes > 0 ? ` (${size(encoder.sizeBytes)})` : ''}.`}</small></span>
            <input type="checkbox" checked={draft.vision} disabled={busy || downloading || commandEdited} onChange={(event) => change({ vision: event.target.checked })} />
          </label>
        )}
        <label className="toggleRow">
          <span><strong>SSD streaming</strong><small>{model && streamingAdvised(model) ? 'Recommended: this model does not fit comfortably in memory.' : 'Reads model weights from disk when they do not fit in memory.'}</small></span>
          <input type="checkbox" checked={draft.ssdStreaming} disabled={busy || commandEdited} onChange={(event) => change({ ssdStreaming: event.target.checked })} />
        </label>
        <label className="toggleRow">
          <span><strong>Speculative decoding (MTP)</strong><small>{mtpHint(model)}</small></span>
          <input type="checkbox" checked={draft.mtp && model?.mtp !== false} disabled={busy || commandEdited || model?.mtp === false} onChange={(event) => change({ mtp: event.target.checked })} />
        </label>
        {model && (draftFile !== '' || (model.mtp === false && draftFiles.length > 0)) && (
          <div className="inferenceFields">
            <label>
              Draft model (DSpark)
              <select value={draftFile} disabled={busy || commandEdited} onChange={(event) => selectDraft(event.target.value)}>
                <option value="">None</option>
                {draftFile !== '' && !draftFiles.includes(draftFile) && <option value={draftFile}>{draftFile} (missing)</option>}
                {draftFiles.map((file) => <option key={file} value={file}>{file}</option>)}
              </select>
              <small>Choose the file made for this exact model, or ds4 will not start. It stays in memory. DeepSeek V4 drafts do not work with SSD streaming; V4.1 drafts do.</small>
            </label>
          </div>
        )}
        {drafting && (
          <label className="toggleRow">
            <span><strong>Exact sampling</strong><small>Keeps the normal randomness of answers while drafting. Can be slower.</small></span>
            <input type="checkbox" checked={draft.exactSampling} disabled={busy || commandEdited} onChange={(event) => change({ exactSampling: event.target.checked })} />
          </label>
        )}
        <details className="inferenceAdvanced">
          <summary>Performance and cache</summary>
          <div className="inferenceFields">
            <label>
              Prompt cache folder
              <input value={draft.kvCacheDir} placeholder="Off" disabled={busy || commandEdited} onChange={(event) => change({ kvCacheDir: event.target.value })} />
              <small>Reuses long prompts after a restart. The files contain your prompts.</small>
            </label>
            <OptionNumber label="Prompt cache size (GB)" hint="Needs a prompt cache folder. Default: 4." value={draft.kvCacheGB} max={100000} disabled={busy || commandEdited || draft.kvCacheDir.trim() === ''} onChange={(kvCacheGB) => change({ kvCacheGB })} />
            <OptionNumber label="Parallel requests" hint="Each one needs memory for its own context. Turns off speculative decoding, except for Qwen3.8 on Macs." value={draft.sessions} min={2} max={64} placeholder="One at a time" disabled={busy || commandEdited} onChange={(sessions) => change({ sessions })} />
            <OptionNumber label="Output token limit" hint="Used when an app sets no limit." value={draft.outputTokens} max={10000000} disabled={busy || commandEdited} onChange={(outputTokens) => change({ outputTokens })} />
            <OptionNumber label="GPU power (%)" hint="Lower is cooler and quieter, but slower." value={draft.powerPercent} max={100} placeholder="100" disabled={busy || commandEdited} onChange={(powerPercent) => change({ powerPercent })} />
            <OptionNumber label="SSD streaming cache (GB)" hint="Memory for model parts read from disk. Needs SSD streaming." value={draft.ssdCacheGB} max={100000} disabled={busy || commandEdited || !draft.ssdStreaming} onChange={(ssdCacheGB) => change({ ssdCacheGB })} />
          </div>
        </details>
        {missingBytes > 0 && engine.freeBytes > 0 && missingBytes > engine.freeBytes && <p className="fieldWarning" role="alert">Not enough free space: {size(missingBytes)} needed, {size(engine.freeBytes)} free. A partly downloaded file may need less.</p>}
        {folderChanged && <p>Check the folder to see which models it contains.</p>}
        <div className="runConfigActions">
          {missing.length > 0 ? (
            <button type="submit" disabled={busy || downloading || folderChanged}>Download{missingBytes > 0 && ` ${size(missingBytes)}`}</button>
          ) : (
            <>
              <button type="submit" value="start" disabled={busy || downloading || folderChanged || !model || !engine.built}>{active ? 'Save and restart' : 'Save and start'}</button>
              <button type="submit" value="save" disabled={busy || downloading || folderChanged || !model}>Save</button>
            </>
          )}
          <button type="button" disabled={busy || downloading} title="Pull the latest ds4 from origin and rebuild it" onClick={() => void updateEngine()}>{busy ? 'Working...' : engine.built ? 'Update ds4' : 'Build ds4'}</button>
          {active && <button type="button" disabled={busy} onClick={() => void act(async () => { await apiSend(`/api/projects/${engine.projectId}/stop`, 'POST'); return `Stopped ${engine.name}.` }, 'Unable to stop the engine')}>Stop</button>}
        </div>
      </form>
      {engine.runCommand && <LaunchCommand engine={engine} locked={busy || downloading || edited !== null} act={act} />}
    </section>
  )
}

function OptionNumber({ label, hint, value, min = 1, max, placeholder = 'Engine default', disabled, onChange }: { label: string; hint: string; value: number; min?: number; max: number; placeholder?: string; disabled: boolean; onChange: (value: number) => void }) {
  return (
    <label>
      {label}
      <input type="number" min={min} max={max} placeholder={placeholder} value={value || ''} disabled={disabled} onChange={(event) => onChange(Number(event.target.value))} />
      <small>{hint}</small>
    </label>
  )
}

function LaunchCommand({ engine, locked, act }: { engine: InferenceEngine; locked: boolean; act: (action: () => Promise<string>, failure: string) => Promise<boolean> }) {
  const [command, setCommand] = useState<string | null>(null)
  const { model, commands } = engine.config
  const custom = commands?.[model] !== undefined
  const active = engine.status === 'running' || engine.status === 'starting'
  const hintID = `command-hint-${engine.projectId}`

  async function store(value: string | null) {
    const next = { ...commands }
    if (value === null) delete next[model]
    else next[model] = value
    const saved = await act(async () => {
      await apiSend(`/api/inference/engines/${engine.projectId}`, 'PUT', { ...engine.config, commands: next, port: engine.pinnedPort })
      return `${value === null ? 'Restored the default command' : 'Saved the edited command'} for ${model}.${active ? ' Restart the engine to use it.' : ''}`
    }, value === null ? 'Unable to reset the command' : 'Unable to save the command')
    if (saved) setCommand(null)
  }

  return (
    <>
      <div className="commandStrip"><span>Launch command</span><code>{engine.runCommand}</code></div>
      {command !== null ? (
        <form onSubmit={(event) => { event.preventDefault(); void store(command.trim()) }}>
          <p className="fieldWarning" role="alert">Editing this command may stop ds4 from working. Keep <code>--host {HOST}</code> and <code>--port $PORT</code> so that Porto can reach the server.</p>
          <label>
            Edited command for {model}
            <textarea required rows={4} maxLength={8192} spellCheck={false} aria-describedby={hintID} value={command} disabled={locked} onChange={(event) => setCommand(event.target.value.replace(/\s*[\r\n]+\s*/g, ' '))} />
          </label>
          <p id={hintID}>Porto runs it as written and uses it only for this model.</p>
          <div className="runConfigActions">
            <button type="submit" disabled={locked || command.trim() === '' || command.trim() === engine.runCommand}>Save command</button>
            {custom && <button type="button" disabled={locked} onClick={() => void store(null)}>Reset to default</button>}
            <button type="button" disabled={locked} onClick={() => setCommand(null)}>Cancel</button>
          </div>
        </form>
      ) : (
        <>
          {custom && <p className="fieldWarning">This command was edited by hand, so ds4 may not work as expected. Reset it if the engine does not start.</p>}
          <div className="runConfigActions">
            <button type="button" disabled={locked || model === ''} title={locked ? 'Save the form first' : undefined} onClick={() => setCommand(engine.runCommand)}>Edit command</button>
            {custom && <button type="button" disabled={locked} onClick={() => void store(null)}>Reset to default</button>}
          </div>
        </>
      )}
    </>
  )
}
