"""Build an allow-listed, private, native archive from a clean checkout."""

import hashlib
import json
import os
import pathlib
import re
import subprocess
import tempfile
import zipfile

Path = pathlib.Path
ROOT = Path(__file__).resolve().parents[1]
os.chdir(ROOT)
os.umask(0o077)


def run(*args):
    return subprocess.check_output(args, text=True).strip()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def package():
    if run("git", "status", "--porcelain"):
        raise SystemExit("Package from a clean checkout only.")
    commit = run("git", "rev-parse", "HEAD")
    goos, arch, cgo, goroot = run(
        "go", "env", "GOOS", "GOARCH", "CGO_ENABLED", "GOROOT"
    ).splitlines()
    if (goos, arch, cgo) != ("linux", "amd64", "1"):
        raise SystemExit("This package target requires native linux/amd64 with CGO.")
    desc = Path("doubaowork/assets/omc.json").read_bytes()
    meta = json.loads(desc)
    version = meta["plugin_version"]
    if meta["plugin_id"] != "doubaowork" or not re.fullmatch(
        r"\d+\.\d+\.\d+[-.\w]*", version
    ):
        raise SystemExit("Invalid plugin ID/version.")
    run("go", "mod", "verify")
    run("go", "vet", "./...")
    run("go", "test", "-count=1", "-race", "./...")
    run("node", "tests/panel.mjs")
    files = {
        name: Path(name).read_bytes()
        for name in (
            "LICENSE",
            "README.md",
            "NOTICE.md",
            "scripts/relay_config.py",
            "scripts/client.py",
            "tests/host.py",
            "licenses/omc-MIT.txt",
            "licenses/doubao2api-MIT.txt",
            "assets/doubaowork.png",
            "assets/logo.png",
        )
    }
    files["omc.json"] = desc
    files["licenses/Go-LICENSE"] = (Path(goroot) / "LICENSE").read_bytes()
    for label, module in [
        ("CPA", "github.com/router-for-me/CLIProxyAPI/v8"),
        ("moego", "github.com/MoeForge/moego"),
        ("yaml", "gopkg.in/yaml.v3"),
    ]:
        directory = Path(run("go", "list", "-m", "-f", "{{.Dir}}", module))
        files[f"licenses/{label}-LICENSE"] = (directory / "LICENSE").read_bytes()
        if (directory / "NOTICE").is_file():
            files[f"licenses/{label}-NOTICE"] = (directory / "NOTICE").read_bytes()
    with tempfile.TemporaryDirectory(prefix="dw-package-") as tmp:
        library = Path(tmp) / "doubaowork.so"
        run(
            "go",
            "build",
            "-trimpath",
            "-buildmode=c-shared",
            "-o",
            library,
            "./doubaowork",
        )
        if " T cliproxy_plugin_init" not in run("nm", "-D", library):
            raise SystemExit("Missing plugin ABI entry point.")
        data = library.read_bytes()
        if desc not in data or any(
            b in data
            for b in (
                b"SYNTHETIC_OK",
                b"fixture-1",
                b"sess-val-1",
                b"BEGIN PRIVATE KEY-----\nM",
            )
        ):
            raise SystemExit(
                "Unverified descriptor or test-only data in release binary."
            )
        files[library.name] = data
    catalog = {
        "id": meta["plugin_id"],
        "provider": "doubaowork",
        "version": version,
        "platform": f"{goos}/{arch}",
        "repository": "https://github.com/bfSan/doubaowork-cpa-plugin",
        "commit": commit,
        "go": run("go", "env", "GOVERSION"),
        "sdk": run(
            "go",
            "list",
            "-m",
            "-f",
            "{{.Version}}",
            "github.com/router-for-me/CLIProxyAPI/v8",
        ),
        "file": "doubaowork.so",
        "sha256": sha(data),
        "private": True,
        "panel": "/v0/resource/plugins/doubaowork/panel",
        "conflicts": ["omc-doubaowork-oauth"],
    }
    files["catalog.json"] = (
        json.dumps(catalog, indent=2, sort_keys=True) + "\n"
    ).encode()
    files["SHA256SUMS"] = "".join(
        f"{sha(b)}  {name}\n" for name, b in sorted(files.items())
    ).encode()
    out = ROOT / "dist" / commit[:12]
    out.mkdir(parents=True, exist_ok=True)
    archive = out / f"doubaowork_{version}_{goos}_{arch}.zip"
    with zipfile.ZipFile(
        archive, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=9
    ) as z:
        for name, data in sorted(files.items()):
            info = zipfile.ZipInfo(name, date_time=(1980, 1, 1, 0, 0, 0))
            info.external_attr = 0o100600 << 16
            z.writestr(info, data, compress_type=zipfile.ZIP_DEFLATED, compresslevel=9)
    with zipfile.ZipFile(archive) as z:
        if (
            z.testzip()
            or set(z.namelist()) != set(files)
            or any(z.read(k) != v for k, v in files.items())
        ):
            raise SystemExit("Archive verification failed.")
    checksum = sha(archive.read_bytes())
    (out / (archive.name + ".sha256")).write_text(f"{checksum}  {archive.name}\n")
    (out / "catalog.json").write_bytes(files["catalog.json"])
    print(
        f"{archive.relative_to(ROOT)}  {checksum}\ndoubaowork.so  {catalog['sha256']}"
    )


if __name__ == "__main__":
    package()
