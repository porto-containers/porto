const assert = require('node:assert/strict')
const test = require('node:test')
const { commandLocalInference, inspectLocalInference } = require('./daemon-readiness.cjs')
const { createLocalInferenceControl, localInferenceMenuItems } = require('./local-inference-menu.cjs')

const engine = (values = {}) => ({
  supported: true, projectId: 4, name: 'ds4', status: 'stopped', model: 'demo-q2', models: ['demo-q2', 'demo-q4'], ...values,
})

function fixture(initial) {
  const state = { local: initial, commands: [], errors: [], changes: 0, fail: null, release: null }
  state.control = createLocalInferenceControl({
    inspect: async () => structuredClone(state.local),
    command: async (action, body) => {
      state.commands.push([action, body])
      if (state.release) await state.release
      if (state.fail) throw state.fail
      if (action === 'start') state.local = { ...state.local, status: 'starting' }
      if (action === 'stop') state.local = { ...state.local, status: 'stopped', swap: undefined }
      if (action === 'cancel') state.local = { ...state.local, swap: undefined }
      if (action === 'model') state.local = { ...state.local, swap: { model: body.model, phase: 'waiting' } }
      return structuredClone(state.local)
    },
    onChange: () => { state.changes++ },
    onError: (title, error) => state.errors.push([title, error.message]),
  })
  state.item = (id) => state.control.menuItems().find((item) => item.id === `porto-local-inference-${id}`)
  return state
}

test('the menu stays hidden without an engine or on an unsupported system', () => {
  for (const local of [null, { supported: false, models: [] }, { supported: true, models: [] }]) {
    assert.deepEqual(localInferenceMenuItems(local, '', () => {}), [])
  }
})

test('start runs the last model once and stop follows', async () => {
  const state = fixture(engine())
  await state.control.refresh()
  assert.equal(state.item('status').label, 'Local inference: Stopped · demo-q2')
  assert.equal(state.item('toggle').label, 'Start local inference')

  let release
  state.release = new Promise((resolve) => { release = resolve })
  const starting = state.item('toggle').click()
  assert.equal(state.item('status').label, 'Local inference: Starting...')
  assert.equal(state.item('toggle').enabled, false)
  assert.equal(state.item('models').enabled, false)
  await state.item('toggle').click()
  release()
  await starting
  assert.deepEqual(state.commands.map(([action]) => action), ['start'])
  assert.equal(state.item('status').label, 'Local inference: Starting · demo-q2')

  await state.item('toggle').click()
  assert.deepEqual(state.commands.map(([action]) => action), ['start', 'stop'])
  assert.equal(state.item('toggle').label, 'Start local inference')
})

test('choosing a model changes it, and a waiting change can be canceled', async () => {
  const state = fixture(engine({ status: 'running' }))
  await state.control.refresh()
  const models = () => state.item('models').submenu
  assert.deepEqual(models().map(({ label, checked }) => [label, checked]), [['demo-q2', true], ['demo-q4', false]])

  await models()[0].click()
  assert.deepEqual(state.commands, [])
  await models()[1].click()
  assert.deepEqual(state.commands, [['model', { projectId: 4, model: 'demo-q4' }]])
  assert.equal(state.item('status').label, 'Local inference: Waiting for requests, then demo-q4')
  assert.equal(state.item('models'), undefined)
  assert.equal(state.item('toggle').enabled, true)

  await state.item('cancel').click()
  assert.equal(state.item('status').label, 'Local inference: Running · demo-q2')

  state.local = engine({ status: 'running', swap: { model: 'demo-q4', phase: 'changing' } })
  await state.control.refresh()
  assert.equal(state.item('toggle').enabled, false)
  assert.equal(state.item('models').enabled, false)
})

test('errors are shown once and a failed change is dismissed', async () => {
  const state = fixture(engine({ status: 'running', swap: { model: 'demo-q4', phase: 'failed', message: 'port 8080 is already in use' } }))
  await state.control.refresh()
  await state.control.refresh()
  assert.deepEqual(state.errors, [['model change failed', 'port 8080 is already in use']])

  state.fail = new Error('synthetic refusal')
  await state.item('toggle').click()
  assert.deepEqual(state.errors.at(-1), ['stop failed', 'synthetic refusal'])
  assert.equal(state.item('toggle').enabled, true)
})

test('commands use the daemon routes and report its message', async () => {
  const calls = []
  const fetchImpl = async (url, { method, body }) => {
    calls.push([method, url, body])
    return { ok: true, json: async () => engine() }
  }
  const options = { daemonURL: 'http://daemon.test', fetchImpl }
  await inspectLocalInference(options)
  await commandLocalInference('start', { projectId: 4 }, options)
  await commandLocalInference('model', { projectId: 4, model: 'demo-q4' }, options)
  await commandLocalInference('cancel', { projectId: 4 }, options)
  assert.deepEqual(calls, [
    ['GET', 'http://daemon.test/api/inference/local', undefined],
    ['POST', 'http://daemon.test/api/inference/local/start', undefined],
    ['PUT', 'http://daemon.test/api/inference/local/model', '{"projectId":4,"model":"demo-q4"}'],
    ['DELETE', 'http://daemon.test/api/inference/local/model', undefined],
  ])
  await assert.rejects(commandLocalInference('stop', {}, {
    fetchImpl: async () => ({ ok: false, status: 409, text: async () => 'a model change is already in progress\n' }),
  }), /^Error: a model change is already in progress$/)
})
