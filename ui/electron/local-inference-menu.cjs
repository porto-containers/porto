// Tray controls for the local model server. The daemon decides which engine and
// model they act on; this only renders its answer and forwards clicks.

const LOCAL_INFERENCE_STATUS_MENU_ID = 'porto-local-inference-status'
const LOCAL_INFERENCE_TOGGLE_MENU_ID = 'porto-local-inference-toggle'
const LOCAL_INFERENCE_MODELS_MENU_ID = 'porto-local-inference-models'
const LOCAL_INFERENCE_CANCEL_MENU_ID = 'porto-local-inference-cancel'

const STATUS_LABELS = {
  running: 'Running',
  starting: 'Starting',
  stopped: 'Stopped',
  crashed: 'Stopped unexpectedly',
}
const PENDING_LABELS = { start: 'Starting...', stop: 'Stopping...', model: 'Changing model...', cancel: 'Canceling...' }

function localInferenceStatusLabel(local, pending) {
  let state
  if (pending) state = PENDING_LABELS[pending]
  else if (local.swap?.phase === 'waiting') state = `Waiting for requests, then ${local.swap.model}`
  else if (local.swap?.phase === 'changing') state = `Changing to ${local.swap.model}...`
  else if (local.error) state = 'Needs attention'
  else state = [STATUS_LABELS[local.status] ?? STATUS_LABELS.stopped, local.model].filter(Boolean).join(' · ')
  return `Local inference: ${state}`
}

function localInferenceMenuItems(local, pending, act) {
  if (!local?.supported || !local.projectId) return []
  const active = local.status === 'running' || local.status === 'starting'
  const waiting = local.swap?.phase === 'waiting'
  const changing = local.swap?.phase === 'changing'
  const idle = !pending && !changing && !local.error
  return [
    { type: 'separator' },
    { id: LOCAL_INFERENCE_STATUS_MENU_ID, label: localInferenceStatusLabel(local, pending), enabled: false },
    {
      id: LOCAL_INFERENCE_TOGGLE_MENU_ID,
      label: active ? 'Stop local inference' : 'Start local inference',
      enabled: idle && (active || Boolean(local.model)),
      click: () => act(active ? 'stop' : 'start'),
    },
    waiting
      ? { id: LOCAL_INFERENCE_CANCEL_MENU_ID, label: 'Cancel model change', enabled: idle, click: () => act('cancel') }
      : {
          id: LOCAL_INFERENCE_MODELS_MENU_ID,
          label: 'Model',
          enabled: idle && local.models.length > 0,
          submenu: local.models.map((model) => ({
            label: model,
            type: 'radio',
            checked: model === local.model,
            click: () => act('model', model),
          })),
        },
  ]
}

const FAILURES = { start: 'start failed', stop: 'stop failed', model: 'model change failed', cancel: 'cancel failed' }

function createLocalInferenceControl({ inspect, command, onChange, onError }) {
  let local = null
  let pending = ''
  let refreshing = null

  async function read() {
    let observed = null
    try {
      observed = await inspect()
    } catch {
      // The Docker engine item above already reports an unavailable daemon.
    }
    if (observed?.swap?.phase === 'failed') {
      const { message } = observed.swap
      try {
        observed = await command('cancel')
      } catch (error) {
        console.error('Unable to dismiss the failed local model change', error)
      }
      onError(FAILURES.model, new Error(message || 'The model was not changed.'))
    }
    if (JSON.stringify(observed) === JSON.stringify(local)) return
    local = observed
    onChange()
  }

  function refresh() {
    refreshing ??= read().finally(() => { refreshing = null })
    return refreshing
  }

  async function act(action, model) {
    if (pending || !local) return
    if (action === 'model' && model === local.model && (local.status === 'running' || local.status === 'starting')) {
      onChange() // Restores the radio mark that the click moved.
      return
    }
    pending = action
    onChange()
    try {
      local = await command(action, { projectId: local.projectId, model })
    } catch (error) {
      onError(FAILURES[action], error)
    } finally {
      pending = ''
      onChange()
      await refresh()
    }
  }

  return { act, refresh, menuItems: () => localInferenceMenuItems(local, pending, act) }
}

module.exports = {
  LOCAL_INFERENCE_CANCEL_MENU_ID,
  LOCAL_INFERENCE_MODELS_MENU_ID,
  LOCAL_INFERENCE_STATUS_MENU_ID,
  LOCAL_INFERENCE_TOGGLE_MENU_ID,
  createLocalInferenceControl,
  localInferenceMenuItems,
}
