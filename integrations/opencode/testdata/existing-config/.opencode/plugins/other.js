// Pre-existing user plugin that must keep working beside XcodeQueue.
export default {
  async server() {
    return { "tool.execute.before": async (_input, output) => { (output.args.seen ??= []).push("other") } }
  },
}
