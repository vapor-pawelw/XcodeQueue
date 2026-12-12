// XcodeQueue OpenCode plugin (XQ-14). Installed to .opencode/plugins/xcodequeue.js.
//
// Before a shell tool call runs, send the command and effective working
// directory to `xq hook classify` (protocol version 1, internal/classifier/
// README.md) and refuse recognized direct builds. The classifier owns the build rules.
// On failure only, a limited set of ordinary commands can still proceed.
//
// Supported plugin APIs (see README.md): OpenCode V1 `tool.execute.before`
// (via server()) and OpenCode V2 `ctx.tool.hook("execute.before")` (via setup()).
import { spawnSync } from "node:child_process"
import path from "node:path"

const SCHEMA_VERSION = 1
const SHELL_TOOLS = new Set(["bash", "shell"]) // V1 "bash", V2 "shell"
const TIMEOUT_MS = 10_000

// The account installer sets this to a HOME-relative path. Account hooks
// never fall back to a project-controlled executable or an unrelated xq.
const ACCOUNT_HELPER = ""
const REPAIR = ACCOUNT_HELPER
  ? "Reinstall OpenCode under My account in XcodeQueue, then restart OpenCode."
  : "Check the OpenCode process PATH or XQ_BIN, or move this worktree integration to My account in XcodeQueue."

// Only used when there is no classifier verdict. Recognize a small set of
// ordinary commands, never try to guess which projects or scripts use a queue.
// OpenCode still performs its own permission checks.
const FILE_TOOLS = new Set([
  "pwd", "cd", "ls", "cat", "head", "tail", "wc", "sort", "uniq", "cut",
  "grep", "rg", "file", "stat", "du", "readlink", "realpath", "dirname",
  "basename", "diff", "mkdir", "touch", "cp", "mv", "rm", "rmdir", "find", "which",
])
const GIT_OPERATIONS = new Set([
  "status", "diff", "show", "log", "branch", "rev-parse", "rev-list", "ls-files",
  "ls-tree", "blame", "describe", "check-ignore", "cat-file", "for-each-ref", "add", "restore",
  "switch", "checkout", "commit", "reset", "stash", "fetch", "pull", "push",
])

function ordinaryInvocation(words) {
  const name = words[0]?.replace(/^\/(?:usr\/)?bin\//, "")
  // Keep the commands needed to diagnose a missing xq available too.
  if (name === "command") return words[1] === "-v" || words[1] === "-V"
  if (name === "xq" || (name?.startsWith("/") && name.endsWith("/xq"))) {
    if (words[1] === "--version") return words.length === 2
    return words[1] === "agents" && words.slice(2).every(w => w === "--worktree" || w === "--json")
  }
  if (name === "git") {
    let i = 1
    while (words[i] === "-C" || words[i] === "--no-pager") i += words[i] === "-C" ? 2 : 1
    if (words[i] === "--version") return words.length === i + 1
    if (words[i] === "remote") return words.length === i + 1 || ["-v", "--verbose", "get-url"].includes(words[i + 1])
    if (words[i] === "config") return ["--get", "--get-all", "--get-regexp", "--list"].includes(words[i + 1])
    return GIT_OPERATIONS.has(words[i]) || (words[i] === "worktree" && words[i + 1] === "list")
  }
  if (name === "sed") {
    return words[1] === "-n" && /^\d+(?:,\d+)?p$/.test(words[2]) && words.slice(3).every(w => !w.startsWith("-"))
  }
  if (name === "find" && words.some(w => /^-(?:exec|ok)/.test(w))) return false
  if (name === "rg" && words.some(w => w.startsWith("--pre") || w.startsWith("--hostname-bin"))) return false
  return FILE_TOOLS.has(name)
}

function ordinaryCommand(command) {
  // Accept literal words, simple quoted arguments and lists of individually
  // checked commands. Reject expansions, redirects, escapes and unknown syntax.
  command = command.trim()
  const tokens = /[ \t]+|&&|\|\||[;|\n]|'[^'\r\n]*'|"[^"\x60$\\\r\n]*"|[^\s'"\\\x60$;&|<>(){}#]+/y
  let words = []
  while (tokens.lastIndex < command.length) {
    const next = tokens.exec(command)
    if (!next) return false
    const word = next[0]
    if (word === "&&" || word === "||" || word === ";" || word === "|" || word === "\n") {
      if (!ordinaryInvocation(words)) return false
      words = []
    } else if (word[0] !== " " && word[0] !== "\t") {
      // Adjacent quoted/unquoted parts form one shell word. Refuse rather
      // than treat them as separate arguments (e.g. git 'sta'tus).
      if (words.length && !/[ \t]/.test(command[next.index - 1])) return false
      words.push(word[0] === "'" || word[0] === '"' ? word.slice(1, -1) : word)
    }
  }
  return ordinaryInvocation(words)
}

function hookError(detail) {
  return new Error(`XcodeQueue hook error: ${detail}`)
}

// classify returns a valid verdict or throws. Only check() handles outages.
function classify(command, cwd, env) {
  if (ACCOUNT_HELPER && (!env.HOME || !path.isAbsolute(env.HOME))) throw hookError("missing absolute HOME")
  const xq = ACCOUNT_HELPER ? path.join(env.HOME, ACCOUNT_HELPER) : env.XQ_BIN || "xq"
  const result = spawnSync(xq, ["hook", "classify"], {
    input: JSON.stringify({ schema_version: SCHEMA_VERSION, command, cwd }),
    encoding: "utf8",
    timeout: TIMEOUT_MS,
    env,
  })
  if (result.error) {
    const error = hookError(`cannot run ${xq}: ${result.error.message}`)
    error.code = result.error.code
    throw error
  }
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

let retryAfter = 0
let warned = false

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

  if (Date.now() < retryAfter && ordinaryCommand(command)) return undefined
  let response
  try {
    response = classify(command, cwd, env)
  } catch (error) {
    // A hanging helper should not stall every subsequent file read. Commands
    // outside this limited fallback always retry the live classifier.
    if (error.code === "ETIMEDOUT") retryAfter = Date.now() + 30_000
    if (!ordinaryCommand(command)) throw new Error(error.message + ". " + REPAIR)
    if (warned) return undefined
    warned = true
    return { code: "classifier_unavailable", message: "xq could not check this command. " + REPAIR }
  }
  retryAfter = 0
  warned = false
  if (response.decision === "block") {
    if (ACCOUNT_HELPER && response.message) {
      response.message += ' If xq is missing from PATH, use "$HOME/' + ACCOUNT_HELPER + '".'
    }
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
