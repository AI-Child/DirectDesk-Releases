"""Build DirectDesk-Link.exe and its matching third-party notices on Windows x64.

Run with Python 3.11+ and Go 1.26.11. Defaults to the toolchain in .build.
All build tools, temporary files and module caches stay in the project's .build.
"""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import sys
import tempfile
import urllib.request
import zipfile


HERE = Path(__file__).resolve().parent
PROJECT = HERE.parents[1]
BUILD = PROJECT / ".build"
MODULE = "github.com/netbirdio/netbird"
VERSION = "v0.84.0"
SUM = "h1:nxmIoMN5PuQvtIaTR1UvRJlabKFZQFq6H0ooujdmMtk="
WG_MODULE = "github.com/netbirdio/wireguard-go"
WG_VERSION = "v0.0.0-20261021152105-0de46b309cdb"
WG_SUM = "h1:3X7pVeZeneq4MK7hvvqeSGi1ir6OElgIqHd6cI4KsXo="
COMMAND = "./client/directdesk"
GO_ARCHIVE = "go1.26.11.windows-amd64.zip"
GO_SHA256 = "71ae086f0137e665f855a811cc119152b6a783e0bbc1b906e709f46d80141eb0"


def add_identity_arguments(parser):
    parser.add_argument("--management-url", help="Publisher's fixed first-party HTTPS management origin")
    parser.add_argument("--identity-url", help="Publisher's fixed HTTPS identity service base")
    parser.add_argument("--publishable-key", help="Supabase sb_publishable_ client key for the /auth/v1 endpoint")


def identity_linker_flags(management, identity, publishable_key=None):
    if management is None and identity is None and publishable_key is None:
        return []
    # Go splits a single -ldflags string itself. Permit only literal HTTPS URL
    # characters. The compiled product checks the exact URL and path policy.
    if not all(isinstance(url, str) and len(url) <= 2048 and re.fullmatch(r"https://[A-Za-z0-9.:/\[\]_-]+", url)
               for url in (management, identity)):
        raise ValueError("Both built-in identity endpoints must be plain HTTPS URLs")
    flags = ["-X", "main.compiledManagementURL=" + management, "-X", "main.compiledIdentityURL=" + identity]
    if publishable_key is not None:
        if len(publishable_key) > 256 or not re.fullmatch(r"sb_publishable_[A-Za-z0-9_-]+", publishable_key) or not identity.rstrip("/").endswith("/auth/v1"):
            raise ValueError("Supabase requires an /auth/v1 endpoint and a public client key")
        flags.extend(["-X", "main.compiledPublishableKey=" + publishable_key])
    return flags


def verify_linked_identity(exe, management, identity, publishable_key=None):
    check = ["--check-bundled-identity"]
    if management is not None:
        check.extend([management, identity])
    if publishable_key is not None:
        check.append(publishable_key)
    result = subprocess.run([str(exe), *check], capture_output=True, timeout=10)
    expected = b"native" if management is not None else b"cloud"
    if result.returncode != 0 or result.stdout.strip() != expected:
        raise ValueError("Linked Windows binary failed its offline identity policy check")


def build_compiler():
    local = BUILD / "go1.26.11" / "go" / "bin" / "go.exe"
    if local.is_file():
        return local
    BUILD.mkdir(parents=True, exist_ok=True)
    archive = BUILD / GO_ARCHIVE
    if not archive.is_file():
        with tempfile.NamedTemporaryFile(dir=BUILD, delete=False) as temp:
            pending = Path(temp.name)
        try:
            with urllib.request.urlopen("https://dl.google.com/go/" + GO_ARCHIVE, timeout=120) as source, pending.open("wb") as output:
                shutil.copyfileobj(source, output)
            with pending.open("rb") as source:
                if hashlib.file_digest(source, "sha256").hexdigest() != GO_SHA256:
                    raise ValueError("Unexpected Go toolchain checksum")
            pending.replace(archive)
        finally:
            pending.unlink(missing_ok=True)
    with archive.open("rb") as source:
        if hashlib.file_digest(source, "sha256").hexdigest() != GO_SHA256:
            raise ValueError("Unexpected cached Go toolchain")
    # Publish a complete checked toolchain and leave the Windows installation untouched.
    with tempfile.TemporaryDirectory(dir=BUILD) as tmp:
        stage = Path(tmp)
        with zipfile.ZipFile(archive) as z:
            z.extractall(stage)
        dest = local.parents[2]
        dest.mkdir(exist_ok=True)
        try:
            (stage / "go").rename(dest / "go")
        except FileExistsError:
            if not local.is_file():
                raise
    return local


def env_for(go):
    env = os.environ.copy()
    work = BUILD / "go-work"
    tmp = BUILD / "go-tmp"
    cache = BUILD / "go-cache"
    for path in (work, tmp, cache):
        path.mkdir(parents=True, exist_ok=True)
    env.update(GOPATH=str(work), GOMODCACHE=str(work / "pkg/mod"), GOCACHE=str(cache),
               GOTMPDIR=str(tmp), TEMP=str(tmp), TMP=str(tmp), GOENV="off", GOWORK="off",
               GOTOOLCHAIN="local", GOTELEMETRY="off", GOFLAGS="", GOOS="windows", GOARCH="amd64",
               GOAMD64="v1", CGO_ENABLED="0", GOROOT=str(go.parent.parent),
               GOPROXY="https://proxy.golang.org", GOSUMDB="sum.golang.org", GOPRIVATE="", GONOSUMDB="",
               GONOPROXY="", GOEXPERIMENT="", GO111MODULE="on")
    return env


def unpack_pinned(archive, destination, module=MODULE, version=VERSION, checksum=SUM):
    # Verify actual zip contents independently of Go's cached .ziphash metadata.
    prefix = f"{module}@{version}/"
    digest = hashlib.sha256()
    with zipfile.ZipFile(archive) as z:
        names = z.namelist()
        if len(names) != len(set(names)):
            raise ValueError("Duplicate upstream module zip entry")
        for name in sorted(names):
            if not name.startswith(prefix):
                raise ValueError("Incorrect module zip prefix")
            relative = PurePosixPath(name[len(prefix):])
            if relative.is_absolute() or ".." in relative.parts or "\\" in name:
                raise ValueError("Unsafe module zip entry")
            contents = z.read(name)
            digest.update((hashlib.sha256(contents).hexdigest() + "  " + name + "\n").encode())
            if not name.endswith("/"):
                path = destination.joinpath(*relative.parts)
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(contents)
    if "h1:" + base64.b64encode(digest.digest()).decode() != checksum:
        raise ValueError("Pinned upstream source checksum mismatch")


def apply_client_patch(source, env):
    # Both hashes for this version already ship in the pinned upstream go.sum.
    go = Path(env["GOROOT"]) / "bin/go.exe"
    subprocess.run([go, "mod", "edit", "-require=rsc.io/qr@v0.2.0"], cwd=source, env=env, check=True)
    wg_zip = Path(env["GOMODCACHE"]) / "cache/download" / WG_MODULE / "@v" / (WG_VERSION + ".zip")
    if not wg_zip.is_file():
        subprocess.run([go, "mod", "download", WG_MODULE + "@" + WG_VERSION], cwd=source, env=env, check=True)
    unpack_pinned(wg_zip, source / "directdesk-deps/wireguard-go", WG_MODULE, WG_VERSION, WG_SUM)
    # A disposable module may sit below an unrelated developer worktree.
    patch_env = dict(env, GIT_CEILING_DIRECTORIES=str(source.parent))
    subprocess.run(["git", "apply", "--whitespace=error", str(HERE / "windows-egress.patch")],
                   cwd=source, env=patch_env, check=True)
    if not (source / "client/embed/directdesk_path.go").is_file():
        raise RuntimeError("The DirectDesk peer routing changes were not applied")


def collect_notices(rows, root, goroot, output):
    # Like the upstream release_files/collect-licenses.sh, start with the actual
    # linked packages. Also keep more specific package/subtree licensing terms.
    files = {}
    modules = {}
    restricted = set()
    stems = ("license", "licence", "copying", "notice", "patents", "copyright", "authors")
    def include(path, name):
        if path.is_file():
            files[name] = path
    for path in (goroot / "LICENSE", goroot / "PATENTS"):
        include(path, "Go/" + path.name)
    for line in rows.splitlines():
        package, package_dir, module, version, source = line.split("\t")
        if not module:
            module, version, source = "Go", "go1.26.11", str(goroot)
        elif module == MODULE:
            version, source = VERSION, str(root)
            if package.split("/")[3:4] in (["signal"], ["relay"], ["management"], ["combined"]):
                restricted.add(package)
        elif module == "./directdesk-deps/wireguard-go":
            module, version = WG_MODULE, WG_VERSION
        modules[module] = version
        base, child = Path(source), Path(package_dir)
        prefix = "Go" if module == "Go" else module + "@" + version
        try:
            relative = child.relative_to(base)
        except ValueError as e:
            raise ValueError("Package is outside its selected module: " + package) from e
        dirs = [base]
        for part in relative.parts:
            dirs.append(dirs[-1] / part)
        for folder in dirs:
            for path in folder.iterdir():
                if path.is_file() and path.name.lower().startswith(stems) and path.suffix.lower() not in (
                    ".go", ".c", ".h", ".json", ".sh", ".py", ".xml", ".yaml", ".yml"):
                    include(path, prefix + "/" + path.relative_to(base).as_posix())
            terms = folder / "LICENSES"
            if terms.is_dir():
                for path in terms.glob("*.txt"):
                    include(path, prefix + "/" + path.relative_to(base).as_posix())
    if restricted:
        raise RuntimeError("Unexpected AGPL-scoped upstream packages in this client: " + ", ".join(sorted(restricted)))
    missing = []
    for module, version in modules.items():
        prefix = ("Go" if module == "Go" else module + "@" + version) + "/"
        if not any(name.startswith(prefix) and Path(name).name.lower().startswith(("licen", "copying", "copyright"))
                   for name in files):
            missing.append(module)
    if missing:
        raise RuntimeError("License text missing from the module source: " + ", ".join(sorted(missing)))
    data = {name: path.read_bytes() for name, path in files.items()}
    data["MODULES.txt"] = "".join(f"{key} {modules[key]}\n" for key in sorted(modules)).encode()
    data["README.txt"] = (
        "DirectDesk-Link third-party notices\n"
        "The official NetBird Windows userspace client is built from github.com/netbirdio/netbird v0.84.0.\n"
        "Its client source is covered by the upstream BSD 3-Clause license. See the NetBird LICENSE in this archive.\n"
        "The upstream root license identifies separate AGPL-covered server directories.\n"
        "MODULES.txt lists the dependencies selected for this Windows amd64 binary.\n"
        "The corresponding Go, NetBird and dependency license texts and notices are included here.\n"
        "Distribute this complete archive with DirectDesk-Link.exe.\n").encode()
    with zipfile.ZipFile(output, "w") as z:
        for name in sorted(data):
            z.writestr(zipfile.ZipInfo(name, (1980, 1, 1, 0, 0, 0)), data[name],
                       compress_type=zipfile.ZIP_DEFLATED, compresslevel=9)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", type=Path)
    add_identity_arguments(parser)
    parser.add_argument("--account-config", type=Path, help="Public state/client.json from the deployment")
    parser.add_argument("--output-directory", type=Path, default=HERE.parent)
    args = parser.parse_args()
    control_transport_flags = []
    if args.account_config:
        if any((args.management_url, args.identity_url, args.publishable_key)):
            parser.error("--account-config cannot be combined with individual identity arguments")
        sys.path.insert(0, str(HERE.parent / "selfhost"))
        from client_config import control_transport_linker_flags, load_client_config
        config = load_client_config(args.account_config)
        control_transport_flags = control_transport_linker_flags(config)
        args.management_url = config["managementURL"]
        args.identity_url = config["identityURL"]
        args.publishable_key = config["publishableKey"]
    args.output_directory.mkdir(parents=True, exist_ok=True)
    ldflags = ["-s", "-w", *identity_linker_flags(args.management_url, args.identity_url, args.publishable_key),
               *control_transport_flags]
    go = (args.go or build_compiler()).resolve(strict=True)
    env = env_for(go)
    def run(*args, cwd, capture=False, timeout=600):
        result = subprocess.run([str(go), *args], cwd=cwd, env=env, check=True, timeout=timeout,
                                stdout=subprocess.PIPE if capture else None)
        return result.stdout.decode("utf-8") if capture else None
    version = run("version", cwd=BUILD, capture=True, timeout=15).strip()
    if version != "go version go1.26.11 windows/amd64":
        raise RuntimeError("Expected Go 1.26.11 Windows amd64, found " + version)
    info = json.loads(run("mod", "download", "-json", MODULE + "@" + VERSION, cwd=BUILD, capture=True, timeout=180))
    if (info.get("Path"), info.get("Version"), info.get("Sum")) != (MODULE, VERSION, SUM):
        raise RuntimeError("NetBird version or h1 checksum mismatch")
    with tempfile.TemporaryDirectory(dir=BUILD, prefix="link-") as staging:
        stage = Path(staging)
        root = stage / "upstream"
        unpack_pinned(info["Zip"], root)
        apply_client_patch(root, env)
        cmd = root / "client/directdesk"
        cmd.mkdir()
        sources = sorted(HERE.glob("*.go"))
        for source in sources:
            shutil.copyfile(source, cmd / source.name)
        if not (cmd / "main.go").is_file():
            raise FileNotFoundError("DirectDesk's command is missing main.go")
        flags = ["-mod=readonly", "-p", "4"]
        print("Validating DirectDesk command", flush=True)
        run("vet", *flags, COMMAND, cwd=root)
        run("test", *flags, "-count=1", COMMAND, cwd=root)
        run("test", *flags, "-count=1", "-run", "^TestDirectDesk", "./client/grpc", "./client/net", "./client/internal",
            "./client/internal/stdnet", "./client/iface/bind", WG_MODULE + "/device", cwd=root)
        pattern = ('{{.ImportPath}}{{"\t"}}{{.Dir}}{{"\t"}}{{with .Module}}{{if .Replace}}'
                   '{{with .Replace}}{{.Path}}{{"\t"}}{{.Version}}{{"\t"}}{{.Dir}}{{end}}'
                   '{{else}}{{.Path}}{{"\t"}}{{.Version}}{{"\t"}}{{.Dir}}{{end}}{{else}}{{"\t\t"}}{{end}}')
        packages = run("list", *flags, "-deps", "-f", pattern, COMMAND, cwd=root, capture=True)
        notices = stage / "DirectDesk-Link-licenses.zip"
        collect_notices(packages, root, go.parent.parent, notices)
        exe = stage / "DirectDesk-Link.exe"
        print("Building DirectDesk-Link.exe", flush=True)
        run("build", *flags, "-trimpath", "-buildvcs=false", "-ldflags=" + " ".join(ldflags), "-o", str(exe), COMMAND, cwd=root)
        verify_linked_identity(exe, args.management_url, args.identity_url, args.publishable_key)
        if sources != sorted(HERE.glob("*.go")) or any(p.read_bytes() != (cmd / p.name).read_bytes() for p in sources):
            raise RuntimeError("The command sources changed during the build; rebuild against the new revision")
        for path in (notices, exe):
            target = args.output_directory / path.name
            os.replace(path, target)
            print(f"{target.name} {hashlib.sha256(target.read_bytes()).hexdigest()}")


if __name__ == "__main__":
    main()
