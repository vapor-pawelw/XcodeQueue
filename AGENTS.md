# Working on XcodeQueue

- Prefer documented tool interfaces, operating system events and recorded
  identities. Use heuristics only as a last resort and explain their limits.
  When recovering a blocked builder, a process name, elapsed time, an exit
  code or an empty process scan alone cannot establish that reuse is safe.
- For every functional or UI change, update the root `README.md` in the same
  change. Check CLI examples, defaults, upgrade instructions and any related
  sections of `gui/README.md` against the implementation.
- When you change the app UI, regenerate the README screenshots in both light
  and dark mode. On macOS with full Xcode, run `gui/scripts/build-app.sh release`
  and then `gui/scripts/capture-readme.py`. Inspect the results in
  `gui/build/readme` before copying the refreshed PNGs to `docs/images`.
  Update the surrounding text and alt text. Use only disposable sample projects
  and window captures. Keep personal paths, real job logs and customer data out
  of the repository.
- If native captures are unavailable, report the gap explicitly. Keep the
  existing images until you can replace them with verified app captures.
- Commit each complete logical change as an atomic commit, including its
  tests and documentation.
- At the end of each task, push the commits to the current branch's upstream
  and verify that the remote branch matches the local commit.
