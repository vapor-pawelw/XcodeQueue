// XcodeQueue OpenCode plugin (XQ-14). Installed to .opencode/plugins/xcodequeue.js.
//
// Before a shell tool call runs, send the command and effective working
// directory to `xq hook classify` (protocol version 1, internal/classifier/
// README.md) and refuse recognized direct builds. All command rules live in
// the classifier; this file only adapts the event.
//
// Supported plugin APIs (see README.md): OpenCode V1 `tool.execute.before`
// (via server()) and OpenCode V2 `ctx.tool.hook("execute.before")` (via setup()).
import { spawnSync } from "node:child_process"
import path from "node:path"

const SCHEMA_VERSION = 1
const SHELL_TOOLS = new Set(["bash", "shell"]) // V1 "bash", V2 "shell"
const TIMEOUT_MS = 10_000

function hookError(detail) {
  return new Error(`XcodeQueue hook error: ${detail}`)
}

// classify returns the parsed classifier response. It throws on any
// invocation or protocol error, so the client reports a hook failure.
function classify(command, cwd, env) {
  const xq = env.XQ_BIN || "xq"
  const result = spawnSync(xq, ["hook", "classify"], {
    input: JSON.stringify({ schema_version: SCHEMA_VERSION, command, cwd }),
    encoding: "utf8",
    timeout: TIMEOUT_MS,
    env,
  })
  if (result.error) throw hookError(`cannot run ${xq}: ${result.error.message}`)
  if (result.status !== 0) {
    const stderr = (result.stderr || "").trim().slice(0, 500)
    throw hookError(`xq hook classify exited ${result.status}${stderr ? `: ${stderr}` : ""}`)
  }
  let response
  try {
    response = JSON.parse(result.stdout)
  } catch {
    throw hookError("xq hook classify returned invalid JSON")
  }
  if (response?.schema_version !== SCHEMA_VERSION) {
    throw hookError(`unsupported classifier schema_version ${response?.schema_version}`)
  }
  if (response.decision !== "block" && response.decision !== "pass") {
    throw hookError(`unknown classifier decision ${JSON.stringify(response.decision)}`)
  }
  return response
}

// check inspects one tool call. `baseDirectory` is the session directory;
// the shell tool's optional `workdir` overrides it. Returns the classifier
// diagnostic (if any) for a pass, throws for a block or hook error.
function check({ tool, input, baseDirectory, env = process.env }) {
  if (!SHELL_TOOLS.has(tool)) return undefined
  const command = typeof input?.command === "string" ? input.command : ""
  if (command.trim() === "") return undefined
  if (typeof baseDirectory !== "string" || !path.isAbsolute(baseDirectory)) {
    throw hookError("the session directory is unknown or not absolute")
  }
  const workdir = typeof input.workdir === "string" && input.workdir !== "" ? input.workdir : "."
  const cwd = path.resolve(baseDirectory, workdir)

  const response = classify(command, cwd, env)
  if (response.decision === "block") {
    throw new Error(response.message || "Use XcodeQueue: submit the equivalent argv with `xq run -- PROGRAM ARG...`.")
  }
  return response.diagnostic
}

async function report(logger, diagnostic) {
  if (!diagnostic) return
  const message = `XcodeQueue coverage (${diagnostic.code}): ${diagnostic.message}`
  try {
    await logger?.({ level: "warn", message })
  } catch {
    // Diagnostics are best effort.
  }
}

// V1 logs through client.app.log; V2 context is a server client as well.
function appLogger(client) {
  if (typeof client?.app?.log !== "function") return undefined
  return ({ level, message }) => client.app.log({ body: { service: "xcodequeue", level, message } })
}

export default {
  id: "xcodequeue",

  // OpenCode V2.
  async setup(ctx) {
    const baseDirectory = ctx?.location?.directory
    const logger = appLogger(ctx)
    await ctx.tool.hook("execute.before", async (event) => {
      await report(logger, check({ tool: event.tool, input: event.input, baseDirectory }))
    })
  },

  // OpenCode V1 (1.18.29 and later object form).
  async server(ctx) {
    const baseDirectory = ctx?.directory
    const logger = appLogger(ctx?.client)
    return {
      "tool.execute.before": async (input, output) => {
        await report(logger, check({ tool: input?.tool, input: output?.args, baseDirectory }))
      },
    }
  },
}
