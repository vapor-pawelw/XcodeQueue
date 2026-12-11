# Offline Git LFS preflight

Use the zero value `assets.Materializer{}` for the `ports.Assets` dependency.
Call it under the builder lease after staging the pinned commit at detached
`HEAD`. Any error prevents launch. The runner receives missing or invalid cache
object diagnostics with the repo-relative path and SHA-256. Cancellation returns
the context error and keeps any diagnostics already found.

A nil `RequiredPaths` scans the pinned tree for LFS pointers. An explicit list
selects exact repo-relative pointer paths. An empty list skips the scan. Empty
blobs in an automatic scan already carry their entire content. Pointer extensions
that require transforms fail preflight. The cache uses the registered common Git
directory and honors `lfs.storage` from Git configuration.

Small explicit selections use literal Git pathspecs to reduce tree traversal.
Large lists use one full tree walk and exact path lookup, keeping Git's argument
size and the cost of matching many pathspecs bounded.

Preflight verifies size and SHA-256 before atomically replacing each staged pointer.
A later error or cancellation can leave previously verified payloads in place.

## Checkout and restoration handoff

The offline linked-worktree fixture records ` M Vendor/asset.bin` in
`git status --porcelain=v1` after materialization with filters disabled. Its index
entry and commit blob still contain the pointer. On Apple Git 2.50.1, the status
remained modified after enabling a fixture clean filter, even though
`git hash-object --path` returned the index blob ID. The fixture observed clean
status after a path-specific `git update-index`. The materializer leaves the Git
index untouched.

During restoration, checkout can call `RestorePointers` for unstaged changes
whose index entries still match the pinned commit. It writes the pointer back
only when both the regular working file and the cached copy match the pointer's
size and SHA-256. An edited payload, a changed executable bit, or missing cache
prevents that rewrite. The checkout verifies the index and worktree again before
switching back. The normalizer does not write the Git index.

## Verification

Run `go test -v ./internal/assets`. The fixtures use genuine v1 pointer bytes
and seed cache objects offline. `TestGitStatusAfterMaterialization` uses a local
stand-in clean filter.

See the [LFS benchmark](../../docs/validation/lfs-benchmark.md) for phase timings,
the synthetic fixture and instructions for running your build on the target Mac.

Real Git LFS validation is pending on the target Mac. In an isolated test repo,
commit an LFS-tracked asset with real Git LFS installed and stage it in the linked
builder with smudging disabled. Run the preflight with the shared cache populated
and again in a separate fixture with the object absent. Verify launch gating and
restoration in both builder modes. Record Git status and index behavior with the
target's LFS filter configuration, including restoration after partial
materialization or cancellation.
