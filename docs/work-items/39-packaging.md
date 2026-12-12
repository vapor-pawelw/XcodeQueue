# XQ-39 · macOS app icon and build identity

Build the native app from the repository root with Go 1.26+, macOS 14+ and
Xcode with Swift 6. The default signature is ad hoc.

```sh
./gui/scripts/build-app.sh release
app=gui/build/XcodeQueue.app
codesign --verify --deep --strict "$app"
plutil -extract XQVersion raw "$app/Contents/Info.plist"
"$app/Contents/Helpers/xq" --version
```

## Identify a build

`xq version` and `xq --version` print the same line, such as
`xq 2026.3.4 (0123456789ab)`. Both work without a repository, configuration
or Git on PATH. The date is the source commit's UTC date and the suffix is
the first 12 hex digits of its ID. These identify the base commit, including
when building with local edits. They make no claim about a release tag.

The app's `XQVersion` matches the text after `xq `. The standard About panel
uses the numeric date in `CFBundleShortVersionString`, the reachable commit
count in `CFBundleVersion` and the revision in `Credits.rtf`. A shallow clone
can have a smaller count. Use the revision to compare builds. Source archives
without Git metadata report `dev` and use numeric placeholders `0.0.0` and `1`.

A regular `go build -trimpath -o xq ./cmd/xq` uses Go's embedded VCS information
when Go can associate it with the module. For an archive unpacked inside
another checkout, use `-buildvcs=false` to omit the parent repository's metadata
from the executable entirely. In particular, Go can report the enclosing
XcodeQueue revision when unpacking one version inside another. Go can also omit the stamp in a linked worktree,
where `.git` is a file.
The app packager supplies the stamp explicitly. To do the same for a
standalone build in a linked worktree, run

```sh
stamp=$(git -c log.showSignature=false log -1 --format=%H@%cI)
go build -trimpath -buildvcs=false -ldflags "-X main.sourceStamp=$stamp" -o xq ./cmd/xq
./xq version
```

`XQ_BIN=/path/to/xq` still packages a prebuilt executable. It keeps its own
identity and only needs to support the existing `--help` check. The app
identifies its own sources in this case.

## Artwork and signing

[`AppIcon.swift`](../../gui/Resources/AppIcon.swift) draws the three queue
cards and play mark directly into sRGB Core Graphics bitmaps. It adjusts the
spacing, shading and cutout for small sizes. Packaging renders each 1× and
2× slot for 16, 32, 128, 256 and 512 points with ImageIO, then uses `iconutil`
to create `Contents/Resources/AppIcon.icns`. Only the source lives in Git.
To inspect the signed app's images without launching it, run

```sh
preview=$(mktemp -d)
iconutil -c iconset -o "$preview/AppIcon.iconset" "$app/Contents/Resources/AppIcon.icns"
echo "$preview/AppIcon.iconset"
```

The script removes the Swift debug map from the release copy, signs the
helper before the enclosing app, verifies both and checks the helper before
publishing the bundle with a same-volume rename or swap. An unsuccessful
build leaves the existing app in place. A warning after a successful swap
identifies any old files the build could not remove from the staging directory.
The existing `CODESIGN_IDENTITY` and
`BUNDLE_ID` overrides still apply.

## Headless checks

```sh
go test ./cmd/xq
./gui/scripts/smoke-packaging.sh
```

The smoke check exports the committed `HEAD` into a temporary directory,
builds the archive and a disposable Git repository, compares the standalone
and bundled versions, checks all ten icon slots and signatures, and exercises
a failed replacement and a prebuilt override. It never launches the GUI or
installs the helper.
