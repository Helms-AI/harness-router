#!/usr/bin/env python3
"""Build pinned binaries and package the two plugin distributions."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
from functools import lru_cache
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
from urllib.parse import urlsplit

ROOT = Path(__file__).resolve().parents[1]
TARGETS = [(system, arch) for system in ("darwin", "linux", "windows") for arch in ("arm64", "amd64")]
CHECKSUMS = ROOT / "vendor" / "checksums.json"
ASSETS = ("AGENTS.md", "README.md", "package.json", ".claude-plugin",
          ".codex-plugin", ".mcp.json", "hooks", "adapters", "assets", "references", "skills")
SCRIPTS = ("ensure-binary.sh", "ensure-binary.ps1", "probe.sh", "connectivity.sh", "calibrate.sh",
           "install-ming.py", "ming-worker.py", "ming-sandbox.py", "ming-requirements.txt",
           "install-flux3.py", "flux3-manifest.json", "flux3-worker.py", "flux3-requirements.txt")


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as file:
        for chunk in iter(lambda: file.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def install(src, dest):
    dest.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=dest.parent, delete=False) as tmp:
        temp = Path(tmp.name)
    try:
        shutil.copy2(src, temp)
        os.replace(temp, dest)
    finally:
        temp.unlink(missing_ok=True)


@lru_cache(maxsize=1)
def source_stamp():
    """Identify the actual build inputs, including worktree edits and embedded assets."""
    summation = hashlib.sha256()
    for base in ("adapters", "assets", "cmd", "internal", "references", "scripts", "skills"):
        for entry in sorted((ROOT / base).rglob("*")):
            if not entry.is_file() or "__pycache__" in entry.parts or entry.suffix == ".pyc":
                continue
            relative = entry.relative_to(ROOT).as_posix().encode()
            summation.update(relative + b"\0" + bytes.fromhex(digest(entry)))
    for name in ("bundle.go", "go.mod", "go.sum", "package.json"):
        summation.update(name.encode() + b"\0" + bytes.fromhex(digest(ROOT / name)))
    return summation.hexdigest()


def build_one(target, staging):
    system, arch = target
    name = f"{system}-{arch}"
    exe = "harness-router.exe" if system == "windows" else "harness-router"
    output = staging / name / exe
    output.parent.mkdir()
    env = dict(os.environ, GOWORK="off", CGO_ENABLED="0", GOOS=system, GOARCH=arch)
    subprocess.run(["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                    f"-ldflags=-s -w -X github.com/ryanhelms/harness-router/internal/buildinfo.Source={source_stamp()}", "-o", str(output), "./cmd/harness-router"],
                   cwd=ROOT, env=env, check=True)
    info = subprocess.check_output(["go", "version", "-m", str(output)], text=True).splitlines()
    flags = {line.strip().removeprefix("build\t") for line in info if line.strip().startswith("build\t")}
    expected = {"CGO_ENABLED=0", "GOOS=" + system, "GOARCH=" + arch, "-trimpath=true"}
    if not expected.issubset(flags):
        raise RuntimeError(f"{name}: unexpected build metadata; missing {expected - flags}")
    return name, output, digest(output)


def mcp_manifest(hashes):
    launcher = (ROOT / "scripts" / "mcp-launch.cjs").read_text(encoding="utf-8")
    pins = json.dumps(hashes, sort_keys=True, separators=(",", ":"))
    server = {"type": "stdio", "command": "node", "args": ["-e", launcher, pins],
              "env_vars": ["HARNESS_ROUTER_HOME"]}
    return json.dumps({"mcpServers": {"harness-router": server}}, indent=2) + "\n"


def build():
    with tempfile.TemporaryDirectory(prefix="harness-router-build-") as tmp:
        staging = Path(tmp)
        with ThreadPoolExecutor(max_workers=min(3, os.cpu_count() or 1)) as pool:
            results = list(pool.map(lambda target: build_one(target, staging), TARGETS))
        hashes = {}
        for target, binary, checksum in results:
            install(binary, ROOT / "bin" / target / binary.name)
            install(binary, ROOT / "dist" / "release" / ("harness-router-" + target + binary.suffix))
            hashes[target] = checksum
            print(f"{target}  {checksum}")
        manifest = staging / "checksums.json"
        manifest.write_text(json.dumps(hashes, sort_keys=True, indent=2) + "\n", encoding="utf-8")
        registration = staging / ".mcp.json"
        registration.write_text(mcp_manifest(hashes), encoding="utf-8")
        install(registration, ROOT / ".mcp.json")
        install(manifest, CHECKSUMS)
        install(manifest, ROOT / "dist" / "release" / manifest.name)


def package(mode, base_url):
    if mode == "thin":
        if not base_url:
            base_url = (ROOT / "vendor" / "release-url.txt").read_text(encoding="utf-8").strip()
        url = urlsplit(base_url)
        if url.scheme != "https" or not url.hostname or url.username or url.password or url.query or url.fragment:
            raise SystemExit("Supply --base-url with the HTTPS directory containing the six pinned release binaries.")
    hashes = json.loads(CHECKSUMS.read_text(encoding="utf-8"))
    if (ROOT / ".mcp.json").read_text(encoding="utf-8") != mcp_manifest(hashes):
        raise SystemExit("MCP launcher or pins changed; run make release before packaging.")
    with tempfile.TemporaryDirectory(prefix="harness-router-package-") as tmp:
        stage = Path(tmp) / "harness-router"
        stage.mkdir()
        for name in ASSETS:
            source = ROOT / name
            dest = stage / name
            if source.is_dir():
                shutil.copytree(source, dest, ignore=shutil.ignore_patterns("*.go"))
            else:
                shutil.copy2(source, dest)
        for name in SCRIPTS:
            install(ROOT / "scripts" / name, stage / "scripts" / name)
        install(CHECKSUMS, stage / "vendor" / CHECKSUMS.name)
        if mode == "thin":
            (stage / "vendor" / "release-url.txt").write_text(base_url.rstrip("/") + "\n", encoding="utf-8")
        else:
            for system, arch in TARGETS:
                target = f"{system}-{arch}"
                exe = "harness-router.exe" if system == "windows" else "harness-router"
                source = ROOT / "bin" / target / exe
                if digest(source) != hashes[target]:
                    raise SystemExit(f"{source} differs from the release manifest; run make release.")
                install(source, stage / "bin" / target / exe)
        # Root-level plugin files allow --plugin-dir and normal extraction into any wrapper.
        tarball = Path(tmp) / ("harness-router-" + mode + ".tar.gz")
        with tarfile.open(tarball, "w:gz", compresslevel=6, dereference=True) as archive:
            for entry in sorted(stage.iterdir()):
                archive.add(entry, arcname=entry.name)
        out = ROOT / "dist" / tarball.name
        install(tarball, out)
        print(out)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["build", "bundle", "thin"])
    parser.add_argument("--base-url", default="")
    args = parser.parse_args()
    if args.command == "build":
        build()
    else:
        package(args.command, args.base_url)
