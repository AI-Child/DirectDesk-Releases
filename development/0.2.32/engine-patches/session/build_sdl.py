"""Build the DirectDesk Windows viewer's patched SDL 3.4.18 shared library."""
import argparse
import os
from pathlib import Path
import subprocess


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("source", "build", "vc", "sdk", "cmake", "ninja"):
        parser.add_argument("--" + name, required=True, type=Path)
    args = parser.parse_args()
    source, build = args.source.resolve(), args.build.resolve()
    # MSVC stores include paths in its precompiled header. Keep SDK aliases
    # identical across configure and incremental builds.
    vc, sdk = args.vc.absolute(), args.sdk.absolute()
    sdk_version = "10.0.26100.0"
    sdk_inc, sdk_lib = sdk / "Include" / sdk_version, sdk / "Lib" / sdk_version
    env = dict(os.environ, CC="cl", CXX="cl", VSLANG="1033",
               VCToolsInstallDir=str(vc) + os.sep, WindowsSdkDir=str(sdk) + os.sep)
    env["PATH"] = os.pathsep.join(map(str, [vc / "bin/Hostx64/x64", sdk / "bin" / sdk_version / "x64",
                                            args.ninja.resolve().parent, env["PATH"]]))
    env["INCLUDE"] = os.pathsep.join(map(str, [vc / "include", *(sdk_inc / d for d in ("ucrt", "um", "shared", "winrt", "cppwinrt"))]))
    env["LIB"] = os.pathsep.join(map(str, [vc / "lib/x64", sdk_lib / "um/x64", sdk_lib / "ucrt/x64"]))
    cmake = args.cmake.resolve(strict=True)
    subprocess.run([cmake, "-G", "Ninja", "-S", source, "-B", build,
                    "-DCMAKE_MAKE_PROGRAM=" + args.ninja.resolve(strict=True).as_posix(), "-DCMAKE_NINJA_CMCLDEPS_RC=0",
                    "-DCMAKE_BUILD_TYPE=Release", "-DSDL_LIBC=ON", "-DSDL_INSTALL_DOCS=OFF", "-DSDL_TEST_LIBRARY=OFF",
                    "-DSDL_STATIC=OFF", "-DCMAKE_C_FLAGS=/guard:cf /guard:ehcont", "-DCMAKE_CXX_FLAGS=/guard:cf /guard:ehcont",
                    "-DCMAKE_SHARED_LINKER_FLAGS=/guard:cf /guard:ehcont /CETCOMPAT"], env=env, check=True)
    subprocess.run([cmake, "--build", build, "--target", "SDL3-shared", "--parallel", "6"], env=env, check=True)


if __name__ == "__main__":
    main()
