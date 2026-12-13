#!/usr/bin/env python3
"""Build a disposable iOS app through XQ before and after generating its file lists."""
import argparse
import json
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import tempfile

# Share the two-target iOS project without requiring LFS, a simulator or a device.
fixture = runpy.run_path(str(Path(__file__).with_name("target-mac-fixture.py")))
write = fixture["write"]
XIB = """<?xml version="1.0" encoding="UTF-8"?>
<document type="com.apple.InterfaceBuilder3.CocoaTouch.XIB" version="3.0"
 toolsVersion="22155" targetRuntime="iOS.CocoaTouch" propertyAccessControl="none"
 useAutolayout="YES" useTraitCollections="YES" colorMatched="YES">
 <device id="retina6_12" orientation="portrait" appearance="light"/>
 <dependencies>
  <deployment identifier="iOS"/>
  <plugIn identifier="com.apple.InterfaceBuilder.IBCocoaTouchPlugin" version="22131"/>
 </dependencies>
 <objects>
  <placeholder placeholderIdentifier="IBFilesOwner" id="-1" userLabel="File's Owner"/>
  <placeholder placeholderIdentifier="IBFirstResponder" id="-2" customClass="UIResponder"/>
  <view contentMode="scaleToFill" id="iN0-l3-epB">
   <rect key="frame" x="0.0" y="0.0" width="393" height="852"/>
  </view>
 </objects>
</document>
"""
PREPARE = """set -eu
mkdir -p Generated
echo '$(SRCROOT)/App.m' > Generated/inputs.xcfilelist
echo '$(DERIVED_FILE_DIR)/Copy.m' > Generated/outputs.xcfilelist
exec "$@"
"""


def project():
    phase = '''isa = PBXShellScriptBuildPhase; name = "Copy data";
   buildActionMask = 2147483647; files = (); runOnlyForDeploymentPostprocessing = 0;
   inputFileListPaths = ("$(SRCROOT)/Generated/inputs.xcfilelist");
   outputFileListPaths = ("$(SRCROOT)/Generated/outputs.xcfilelist");
   shellPath = /bin/sh; shellScript = "cp \\"$SRCROOT/App.m\\" \\"$DERIVED_FILE_DIR/Copy.m\\"";'''
    resources = """
  B00000000000000000000001 = {isa = PBXFileReference; lastKnownFileType = file.xib; path = Screen.xib; sourceTree = "<group>"; };
  B00000000000000000000002 = {isa = PBXBuildFile; fileRef = B00000000000000000000001; };
  B00000000000000000000003 = {isa = PBXResourcesBuildPhase; buildActionMask = 2147483647; files = (B00000000000000000000002); runOnlyForDeploymentPostprocessing = 0; };
"""
    template = fixture["PROJECT"]
    start = template.index("isa = PBXShellScriptBuildPhase;")
    template = template[:start] + phase + template[template.index("};", start):]
    return (template.replace("objects = {", "objects = {" + resources)
            .replace("children = (", "children = (B00000000000000000000001, ")
            .replace("A0000000000000000000000C, ", "A0000000000000000000000C, B00000000000000000000003, "))


def check(root, xq, developer):
    home, temp, repo, derived = (root / name for name in ("home", "tmp", "repo", "DerivedData"))
    for folder in (home, temp, repo):
        folder.mkdir()
    env = dict(PATH="/usr/bin:/bin:/usr/sbin:/sbin", HOME=str(home), CFFIXED_USER_HOME=str(home),
               TMPDIR=str(temp), GIT_CONFIG_NOSYSTEM="1", LANG="en_US.UTF-8", XQ_TEST_IDLE_TIMEOUT="1s")
    if developer:
        env["DEVELOPER_DIR"] = developer

    def run(*argv, expected=0, cwd=repo):
        p = subprocess.run(argv, cwd=cwd, env=env, text=True, capture_output=True, timeout=180)
        if p.returncode != expected:
            raise RuntimeError(f"{argv[0]} returned {p.returncode}\n{p.stderr}\n{p.stdout}")
        return p.stdout.strip()

    run("git", "init", "-q", "-b", "main")
    run("git", "config", "user.name", "XQ fixture")
    run("git", "config", "user.email", "fixture@example.invalid")
    write(repo / ".gitignore", "/Generated/\n")
    run("git", "add", ".")
    run("git", "commit", "-qm", "Initial builder revision")
    base = run("git", "rev-parse", "HEAD")
    run(xq, "init")
    builder = Path(json.loads(run(xq, "status", "--json"))["builder"]["path"])
    write(repo / "Probe.xcodeproj/project.pbxproj", project())
    write(repo / "Probe.xcodeproj/xcshareddata/xcschemes/Probe.xcscheme", fixture["SCHEME"])
    write(repo / "App.m", "int main(void) { return 0; }\n")
    write(repo / "Tests.m", "")
    write(repo / "Screen.xib", XIB)
    write(repo / "prepare.sh", PREPARE)
    run("git", "add", ".")
    run("git", "commit", "-qm", "App with generated file lists")
    # These valid ignored lists exist in the source checkout only.
    run("/bin/sh", "prepare.sh", "/usr/bin/true")
    build = ["/usr/bin/xcodebuild", "-project", "Probe.xcodeproj", "-scheme", "Probe",
             "-destination", "generic/platform=iOS Simulator", "-derivedDataPath", str(derived),
             "CODE_SIGNING_ALLOWED=NO", "build"]
    for prefix, code in [([], 65), (["/bin/sh", "prepare.sh"], 0)]:
        ref = run(xq, "run", "--", *prefix, *build)
        run(xq, "wait", ref, "--timeout", "2m", expected=int(code != 0))
        job = json.loads(run(xq, "status", ref, "--json"))["job"]
        log = run(xq, "logs", ref, "--tail", "1000")
        assert job["exit_code"] == code, log[-2400:]
        assert job["outcome"] == ("failed" if code else "succeeded")
        if code:
            assert all(name in log for name in ("inputs.xcfilelist", "outputs.xcfilelist")), log[-2400:]
            assert job["diagnostic"]["code"] == "xcode_file_list_unreadable", job.get("diagnostic")
        else:
            assert "diagnostic" not in job, job["diagnostic"]
            assert list(derived.glob("Build/Products/*/Probe.app/Screen.nib"))
            assert any(path.read_bytes() == (repo / "App.m").read_bytes()
                       for path in derived.glob("Build/Intermediates.noindex/**/Copy.m"))
        assert json.loads(run(xq, "status", "--json"))["builder"]["health"] == "healthy"
        fixture["wait_until"](lambda: not run("git", "for-each-ref", "refs/xcodequeue/jobs"))
        assert run("git", "rev-parse", "HEAD", cwd=builder) == base
        assert not run("git", "status", "--porcelain", cwd=builder)
        print(f"{ref} {job['outcome']} exit={code} run={job['run_seconds']:.2f}s builder=healthy")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--xq", default="xq")
    parser.add_argument("--developer-dir", default=os.environ.get("DEVELOPER_DIR"))
    args = parser.parse_args()
    binary = shutil.which(args.xq)
    if not binary or not __debug__:
        parser.error("Provide an executable --xq and enable Python assertions.")
    with tempfile.TemporaryDirectory(prefix="xq-filelists-") as directory:
        check(Path(directory).resolve(), str(Path(binary).resolve()), args.developer_dir)
