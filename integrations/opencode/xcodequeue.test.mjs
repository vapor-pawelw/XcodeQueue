import assert from "node:assert/strict"
import { execFileSync } from "node:child_process"
import fs from "node:fs"
import os from "node:os"
import path from "node:path"
import test from "node:test"
import { fileURLToPath, pathToFileURL } from "node:url"

const here = path.dirname(fileURLToPath(import.meta.url))
const plugin = (await import(pathToFileURL(path.join(here, "xcodequeue.js")))).default
const fakeXq = path.join(here, "testdata", "fake-xq.mjs")

const tmp = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "xq-opencode-")))
test.after(() => fs.rmSync(tmp, { recursive: true, force: true }))

// Real main worktree plus linked task worktree.
const main = path.join(tmp, "repo")
const linked = path.join(tmp, "task")
const unrelated = path.join(tmp, "other")
fs.mkdirSync(main)
fs.mkdirSync(unrelated)
const git = (cwd, ...args) => execFileSync("git", args, { cwd, stdio: "pipe" })
git(main, "init", "-q")
git(main, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
git(main, "worktree", "add", "-q", "-b", "task", linked)
fs.mkdirSync(path.join(linked, "App"))

const logFile = path.join(tmp, "requests.log")
function useFake(mode = "") {
  process.env.XQ_BIN = fakeXq
  process.env.FAKE_XQ_REGISTERED = `${main}:${linked}`
  process.env.FAKE_XQ_LOG = logFile
  process.env.FAKE_XQ_MODE = mode
  fs.rmSync(logFile, { force: true })
}
const requests = () => fs.readFileSync(logFile, "utf8").trim().split("\n").map(JSON.parse)

const v1 = (directory, client) => plugin.server({ directory, client }).then((h) => h["tool.execute.before"])
async function v2(directory) {
  let hook
  await plugin.setup({ location: { directory }, tool: { hook: async (name, cb) => { assert.equal(name, "execute.before"); hook = cb } } })
  return hook
}
// Adapters under test, with the V1 and V2 event shapes.
const adapters = {
  v1: async (dir, command, workdir) => (await v1(dir))({ tool: "bash", sessionID: "s", callID: "c" }, { args: { command, workdir } }),
  v2: async (dir, command, workdir) => (await v2(dir))({ tool: "shell", input: { command, workdir } }),
}

for (const [name, run] of Object.entries(adapters)) {
  test(`${name}: blocks a direct build with the xq run hint`, async () => {
    useFake()
    await assert.rejects(run(main, "xcodebuild -scheme 'Demo App' test"), /xq run -- PROGRAM ARG/)
    assert.deepEqual(requests(), [{ schema_version: 1, command: "xcodebuild -scheme 'Demo App' test", cwd: main }])
  })

  test(`${name}: passes read-only, queued and unrelated commands`, async () => {
    useFake()
    await run(main, "git status")
    await run(main, "xq run -- xcodebuild test")
    await run(unrelated, "xcodebuild test")
    assert.equal(requests().length, 3)
  })

  test(`${name}: linked worktree session directory is the cwd`, async () => {
    useFake()
    await assert.rejects(run(linked, "xcodebuild test"), /XcodeQueue/)
    assert.equal(requests()[0].cwd, linked)
  })

  test(`${name}: workdir overrides the session directory (relative and absolute)`, async () => {
    useFake()
    await assert.rejects(run(unrelated, "xcodebuild test", linked), /XcodeQueue/)
    await assert.rejects(run(linked, "xcodebuild build", "App"), /XcodeQueue/)
    await run(linked, "xcodebuild test", unrelated)
    assert.deepEqual(requests().map((r) => r.cwd), [linked, path.join(linked, "App"), unrelated])
  })

  test(`${name}: empty command is not classified`, async () => {
    useFake()
    await run(main, "   ")
    assert.equal(fs.existsSync(logFile), false)
  })

  test(`${name}: invocation and protocol errors become hook errors`, async () => {
    for (const mode of ["fail", "garbage", "version"]) {
      useFake(mode)
      await assert.rejects(run(main, "xcodebuild test"), /XcodeQueue hook error/, mode)
    }
    useFake()
    process.env.XQ_BIN = path.join(tmp, "missing-xq")
    await assert.rejects(run(main, "ls"), /XcodeQueue hook error: cannot run/)
  })

  test(`${name}: relative session directory is rejected`, async () => {
    useFake()
    await assert.rejects(run("relative/dir", "ls"), /not absolute/)
  })
}

test("non-shell tools are ignored", async () => {
  useFake()
  await (await v1(main))({ tool: "read" }, { args: { command: "xcodebuild test" } })
  await (await v2(main))({ tool: "read", input: { command: "xcodebuild test" } })
  assert.equal(fs.existsSync(logFile), false)
})

test("a pass diagnostic is logged through the client without blocking", async () => {
  useFake("diagnostic")
  const logs = []
  const hook = await v1(main, { app: { log: async (o) => logs.push(o.body) } })
  await hook({ tool: "bash" }, { args: { command: "wrapper build" } })
  assert.equal(logs.length, 1)
  assert.match(logs[0].message, /unsupported_wrapper/)
  assert.equal(logs[0].service, "xcodequeue")
})

test("coexists with an existing plugin configuration", async () => {
  useFake()
  const project = path.join(tmp, "existing")
  fs.cpSync(path.join(here, "testdata", "existing-config"), project, { recursive: true })
  const before = fs.readFileSync(path.join(project, "opencode.json"), "utf8")
  const dest = path.join(project, ".opencode", "plugins")
  fs.copyFileSync(path.join(here, "xcodequeue.js"), path.join(dest, "xcodequeue.js"))

  // Emulate directory discovery: load every plugin file and run hooks in order.
  const hooks = []
  for (const file of fs.readdirSync(dest).sort()) {
    const mod = (await import(pathToFileURL(path.join(dest, file)))).default
    hooks.push((await mod.server({ directory: main }))["tool.execute.before"])
  }
  assert.equal(hooks.length, 2)
  const output = { args: { command: "ls" } }
  for (const h of hooks) await h({ tool: "bash" }, output)
  assert.deepEqual(output.args.seen, ["other"])
  const blocked = { args: { command: "xcodebuild test" } }
  await assert.rejects(async () => { for (const h of hooks) await h({ tool: "bash" }, blocked) }, /XcodeQueue/)
  assert.equal(fs.readFileSync(path.join(project, "opencode.json"), "utf8"), before)
})
