"""Build the pinned Windows display enumerator with the same DXGI, UTF and Boost.Log code."""
import argparse
import ctypes
from ctypes import wintypes
import hashlib
import json
import os
from pathlib import Path
import shlex
import subprocess
import tempfile
import zipfile


REVISION = "63d35f702ee9e362e43263742981836ec0710384"
ARCHIVE_SHA = "dbbdfad4207e59d9472518813120bd60f200277de2632b6200e54c4f9171fca4"


def arguments(command):
    split = ctypes.windll.shell32.CommandLineToArgvW
    split.argtypes = [wintypes.LPCWSTR, ctypes.POINTER(ctypes.c_int)]
    split.restype = ctypes.POINTER(wintypes.LPWSTR)
    count = ctypes.c_int()
    result = split(command, ctypes.byref(count))
    if not result:
        raise ctypes.WinError()
    try:
        return list(result[:count.value])
    finally:
        ctypes.windll.kernel32.LocalFree(ctypes.cast(result, ctypes.c_void_p))


def build(archive, configured, output):
    with archive.open("rb") as data:
        if hashlib.file_digest(data, "sha256").hexdigest() != ARCHIVE_SHA:
            raise ValueError("Unexpected Sunshine source archive")
    configured, output = configured.resolve(), output.resolve()
    output.parent.mkdir(parents=True, exist_ok=True)
    commands = json.loads((configured / "compile_commands.json").read_bytes())
    display = next(e for e in commands if e["file"].replace("\\", "/").endswith("/tools/dxgi.cpp"))
    source = Path(display["file"]).parents[1]
    with zipfile.ZipFile(archive) as package:
        for relative in ("tools/dxgi.cpp", "src/utility.h", "src/platform/windows/utf_utils.cpp",
                         "src/platform/windows/utf_utils.h", "src/logging.h", "src/logging.cpp"):
            # Git on Windows can materialize the same source with CRLF.
            expected = package.read(f"Sunshine-{REVISION}/{relative}").replace(b"\r\n", b"\n")
            if (source/relative).read_bytes().replace(b"\r\n", b"\n") != expected:
                raise ValueError("Unexpected source revision: " + relative)
    upstream = (source / "src/logging.cpp").read_text(encoding="utf-8")
    declaration = "bl::sources::severity_logger<int> error {4};"
    if upstream.count(declaration) != 1:
        raise ValueError("Review upstream console logger")
    compile_args = arguments(display["command"])
    compiler = Path(compile_args[0])
    flags = compile_args[1:compile_args.index("-o")]
    env = dict(os.environ, PATH=str(compiler.parent) + os.pathsep + os.environ["PATH"])
    ninja = (configured / "build.ninja").read_text(encoding="utf-8").splitlines()
    index = next(i for i, line in enumerate(ninja) if line.startswith("build tools/dxgi-info.exe: "))
    libs = next(s.split(" = ", 1)[1] for s in ninja[index+1:index+12] if s.strip().startswith("LINK_LIBRARIES = "))
    libraries = shlex.split(libs, posix=True)
    boost = [arg for arg in libraries if arg.startswith("_deps/boost-build/")]
    system = [arg for arg in libraries if arg.startswith("-l")]
    if not boost or "-ldxgi" not in system:
        raise ValueError("Review upstream Windows dependencies")
    with tempfile.TemporaryDirectory(dir=output.parent) as temp:
        work = Path(temp)
        # The enumerator never initializes the streaming host's log sinks. Its UTF
        # conversions only reference this upstream logger at severity 4.
        logger = work / "tool-logger.cpp"
        logger.write_text("#include <boost/log/sources/severity_logger.hpp>\nnamespace bl = boost::log;\n" +
                          declaration + "\n", encoding="ascii")
        objects = []
        for cpp in (source/"tools/dxgi.cpp", source/"src/platform/windows/utf_utils.cpp", logger):
            obj = work / (cpp.stem + ".obj")
            subprocess.run([compiler, *flags, "-Os", "-ffunction-sections", "-fdata-sections", "-c", cpp, "-o", obj],
                           cwd=configured, env=env, check=True)
            objects.append(obj)
        exe = work / "dxgi-info.exe"
        subprocess.run([compiler, "-static", "-s", "-Wl,--gc-sections", "-Wl,--no-insert-timestamp", "-o", exe,
                        *objects, "-Wl,--start-group", *boost, "-Wl,--end-group", *system],
                       cwd=configured, env=env, check=True)
        exe.rename(output)
    return output


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("archive", "configured", "output"):
        parser.add_argument(name, type=Path)
    args = parser.parse_args()
    print(build(args.archive, args.configured, args.output))
