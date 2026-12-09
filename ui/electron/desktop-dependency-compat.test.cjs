const assert = require('node:assert/strict')
const fs = require('node:fs/promises')
const { createRequire } = require('node:module')
const os = require('node:os')
const path = require('node:path')
const test = require('node:test')

test('patched packaging glob libraries retain archive and file-matcher contracts', async () => {
  const fromArchive = createRequire(require.resolve('@electron/asar'))
  const fromBuilder = createRequire(require.resolve('app-builder-lib/package.json'))
  const { glob } = fromArchive('glob')
  const { Minimatch } = fromBuilder('minimatch')
  const directory = await fs.mkdtemp(path.join(os.tmpdir(), 'porto-packaging-globs-'))
  try {
    await fs.writeFile(path.join(directory, 'synthetic.js'), 'synthetic')
    await fs.writeFile(path.join(directory, '.synthetic.js'), 'synthetic')
    await fs.writeFile(path.join(directory, 'excluded.txt'), 'synthetic')
    assert.deepEqual((await glob('**/*.js', { cwd: directory, dot: true, nodir: true })).sort(), ['.synthetic.js', 'synthetic.js'])
    assert.equal(new Minimatch('**/*.js', { dot: true }).match('.synthetic.js'), true)
    assert.equal(new Minimatch('**/*.js').match('excluded.txt'), false)
  } finally {
    await fs.rm(directory, { recursive: true, force: true })
  }
})

test('patched EJS build dependencies preserve rendering and FileList behavior', async () => {
  const fromBuilder = createRequire(require.resolve('app-builder-lib/package.json'))
  const ejs = fromBuilder('ejs')
  assert.equal(ejs.compile('<%= name %>')({ name: '<synthetic>' }), '&lt;synthetic&gt;')
  const fromEJS = createRequire(fromBuilder.resolve('ejs/package.json'))
  const fromJake = createRequire(fromEJS.resolve('jake/package.json'))
  const { FileList } = fromJake('filelist')
  const directory = await fs.mkdtemp(path.join(os.tmpdir(), 'porto-packaging-filelist-'))
  try {
    await fs.writeFile(path.join(directory, 'synthetic.txt'), 'synthetic')
    await fs.writeFile(path.join(directory, 'excluded.js'), 'synthetic')
    const files = new FileList()
    files.include(path.join(directory, '*.txt').replaceAll('\\', '/'))
    assert.deepEqual(files.toArray().map((file) => path.basename(file)), ['synthetic.txt'])
  } finally {
    await fs.rm(directory, { recursive: true, force: true })
  }
})

test('patched tar keeps the archive create and strip-extract contract used by packaging', async () => {
  const fromBuilder = createRequire(require.resolve('app-builder-lib/package.json'))
  const tar = fromBuilder('tar')
  const directory = await fs.mkdtemp(path.join(os.tmpdir(), 'porto-packaging-tar-'))
  try {
    const source = path.join(directory, 'source')
    const output = path.join(directory, 'output')
    const archive = path.join(directory, 'synthetic.tgz')
    await fs.mkdir(path.join(source, 'synthetic'), { recursive: true })
    await fs.mkdir(output)
    await fs.writeFile(path.join(source, 'synthetic', 'payload.txt'), 'synthetic')
    await tar.create({ file: archive, gzip: true, cwd: source }, ['synthetic'])
    await tar.extract({ file: archive, cwd: output, strip: 1 })
    assert.equal(await fs.readFile(path.join(output, 'payload.txt'), 'utf8'), 'synthetic')
  } finally {
    await fs.rm(directory, { recursive: true, force: true })
  }
})
