#!/usr/bin/env node
// Synthetic stand-in for `xq hook classify`: records each request and answers
// from the table in FAKE_XQ_RULES (JSON) or a built-in rule.
import fs from "node:fs"
const args = process.argv.slice(2)
if (args[0] !== "hook" || args[1] !== "classify") { console.error("unexpected args"); process.exit(64) }
const raw = fs.readFileSync(0, "utf8")
if (process.env.FAKE_XQ_LOG) fs.appendFileSync(process.env.FAKE_XQ_LOG, raw + "\n")
switch (process.env.FAKE_XQ_MODE) {
  case "block": console.log('{"schema_version":1,"decision":"block","message":"explicit denial"}'); process.exit(0)
  case "fail": console.error("repository config error"); process.exit(1)
  case "garbage": console.log("not json"); process.exit(0)
  case "version": console.log('{"schema_version":2,"decision":"pass"}'); process.exit(0)
  case "diagnostic": console.log('{"schema_version":1,"decision":"pass","diagnostic":{"code":"unsupported_wrapper","message":"wrapper not inspected"}}'); process.exit(0)
}
const req = JSON.parse(raw)
const registered = (process.env.FAKE_XQ_REGISTERED || "").split(":").filter(Boolean)
const inScope = registered.some((r) => req.cwd === r || req.cwd.startsWith(r + "/"))
const m = /^(xcodebuild)\b.*\b(test|build)\b/.exec(req.command)
if (inScope && m) {
  console.log(JSON.stringify({ schema_version: 1, decision: "block",
    match: { tool: m[1], action: m[2], cwd: req.cwd },
    message: "Use XcodeQueue for this " + m[2] + ". From the command's working directory, submit the equivalent argv with `xq run -- PROGRAM ARG...`." }))
} else console.log('{"schema_version":1,"decision":"pass"}')
