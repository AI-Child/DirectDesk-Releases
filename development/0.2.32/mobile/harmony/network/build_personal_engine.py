"""Build the phone userspace network library for HarmonyOS or Android."""
import argparse
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT / 'network/embedded'))
from build import env_for, unpack_pinned, apply_client_patch, MODULE, VERSION
sys.path.insert(0, str(ROOT / 'network/selfhost'))
from client_config import load_client_config, phone_linker_flags, check_phone_engine


def build_engine(work, compiler, ndk, output, platform="harmony", account_config=None):
    env = env_for(compiler)
    archive = Path(env["GOMODCACHE"]) / "cache/download" / MODULE / "@v" / (VERSION + ".zip")
    with tempfile.TemporaryDirectory(dir=ROOT / ".build", prefix="harmony-route-") as tmp:
        source = Path(tmp)
        unpack_pinned(archive, source)
        apply_client_patch(source, env)
        # Use the same patched WireGuard implementation on both platforms.
        mod = (work / "directdesk-compat.mod").read_text(encoding="utf8")
        (source / "directdesk-compat.mod").write_text(mod + "\nreplace github.com/netbirdio/wireguard-go => ./directdesk-deps/wireguard-go\n",encoding="utf8")
        shutil.copyfile(work / "directdesk-compat.sum", source / "directdesk-compat.sum")
        compile_engine(source, compiler, ndk, output, platform, account_config)

def compile_engine(work, compiler, ndk, output, platform, account_config=None):
    target = work / 'client/directdeskphonecontroller'
    target.mkdir(exist_ok=True)
    for source, name in [(Path(__file__).with_name('phone.go'), 'phone.go'),
                         (Path(__file__).with_name('phone_grant.go'), 'phone_grant.go'),
                         (Path(__file__).with_name('phone_file.go'), 'phone_file.go'),
                         (Path(__file__).with_name('phone_file_receive.go'), 'phone_file_receive.go'),
                         (Path(__file__).with_name('phone_video_send.go'), 'phone_video_send.go'),
                         (ROOT / 'network/embedded/desktop_startup.go', 'desktop_startup.go'),
                         (Path(__file__).with_name('exports.go'), 'main.go'),
                         (ROOT / 'network/embedded/stream.go', 'stream.go'),
                         (ROOT / 'network/embedded/rtt.go', 'rtt.go'),
                         (ROOT / 'network/embedded/personal_sync.go', 'personal_sync.go')]:
        shutil.copyfile(source, target / name)
    for name in ('device_auth.go','paired_route.go','peer_path.go','route_quality.go','route_health.go','standby_probe.go','path_recovery.go',
                 'path_recovery_fresh.go','file_wire.go','file_inbox.go','phone_video.go','phone_video_source.go'):
        shutil.copyfile(ROOT / 'network/embedded' / name, target / name)
    output.parent.mkdir(exist_ok=True, parents=True)
    env = env_for(compiler)
    env.update(GOARCH='arm64', CGO_ENABLED='1')
    if platform == 'android':
        llvm = ndk / 'toolchains/llvm/prebuilt/windows-x86_64'
        shutil.copyfile(ROOT / 'mobile/android/network/phone_jni.c', target / 'phone_jni.c')
        env.update(GOOS='android',
                   CC=f'"{llvm}/bin/clang.exe" --target=aarch64-linux-android24',
                   CXX=f'"{llvm}/bin/clang++.exe" --target=aarch64-linux-android24')
        prepare_android_discovery(work, env)
        overlay_args = []
    else:
        shutil.copyfile(Path(__file__).with_name('ohos_interfaces.go'), target / 'ohos_interfaces.go')
        env.update(GOOS='linux',
                   CC=f'"{ndk}/llvm/bin/clang.exe" --target=aarch64-linux-ohos "--sysroot={ndk}/sysroot"',
                   CXX=f'"{ndk}/llvm/bin/clang++.exe" --target=aarch64-linux-ohos "--sysroot={ndk}/sysroot"')
        overlay_args = ['-overlay=' + str(write_harmony_overlay(work, output.parent))]
    linker = " ".join(["-s", "-w", *phone_linker_flags(account_config)])
    subprocess.run([compiler, 'build', *overlay_args, '-modfile='+str(work/'directdesk-compat.mod'), '-mod=readonly', '-p', '4',
                    '-trimpath', '-buildmode=c-shared', '-ldflags='+linker, '-o', output,
                    './client/directdeskphonecontroller'], cwd=work, env=env, check=True)
    check_phone_engine(output, account_config)


def write_harmony_overlay(work, build_dir):
    upstream = work / 'client/internal/stdnet/discover_pion.go'
    original = upstream.read_text(encoding='utf8')
    marker = 'func (d pionDiscover) iFaces() ([]*transport.Interface, error) {'
    if original.count(marker) != 1:
        raise RuntimeError('Unexpected upstream interface discovery implementation')
    adapter = build_dir / 'discover_harmony.go'
    adapter.write_text(original.replace(marker,
        'var PlatformInterfaces func() ([]*transport.Interface, error)\n\n' +
        marker + '\n\tif PlatformInterfaces != nil { return PlatformInterfaces() }'),encoding='utf8')
    overlay = build_dir / 'harmony-overlay.json'
    overlay.write_text(json.dumps({'Replace': {str(upstream):str(adapter)}}),encoding='utf8')
    return overlay


def prepare_android_discovery(work, env):
    upstream = Path(env['GOMODCACHE']) / 'github.com/wlynxg/anet@v0.0.5'
    package = work / 'directdesk-deps/anet'
    shutil.copytree(upstream, package, copy_function=shutil.copyfile)
    adapter = package / 'interface_android.go'
    source = adapter.read_text(encoding='utf8')
    cache_update = '\tif len(ift) != 0 {\n\t\tzoneCache.update(ift, true)\n\t\tzoneCacheX.update(ift, true)\n\t}\n'
    cache_start = '// An ipv6ZoneCache represents a cache holding partial network'
    cache_end = '// If the ifindex is zero, interfaceTable'
    if source.count(cache_update) != 2 or source.count(cache_start) != 1 or source.count(cache_end) != 1:
        raise RuntimeError('Unexpected version of Android network discovery')
    # Keep interface discovery while letting Go manage its own IPv6 zone cache.
    source = source.replace(cache_update, '').replace('\t"sync"\n', '').replace('\t"time"\n', '')
    source = source[:source.index(cache_start)] + source[source.index(cache_end):]
    adapter.write_text(source, encoding='utf8')
    with (work / 'directdesk-compat.mod').open('a', encoding='utf8') as mod:
        mod.write('\nreplace github.com/wlynxg/anet => ./directdesk-deps/anet\n')


if __name__ == '__main__':
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument('--platform', choices=('harmony', 'android'), default='harmony')
    cli.add_argument('--work', type=Path, default=ROOT/'.build/phone-account-024/upstream')
    cli.add_argument('--go', type=Path, default=Path('D:/CodexScratch/DirectDesk-go-musl-arm64-027/bin/go.exe'))
    cli.add_argument('--ndk', type=Path)
    cli.add_argument('--output', type=Path)
    cli.add_argument('--account-config', type=Path, help='Public state/client.json from the deployment')
    args = cli.parse_args()
    if args.platform == 'android' and (args.ndk is None or args.output is None):
        cli.error('Android requires --ndk and --output')
    ndk = args.ndk or Path('D:/Huawei/DevEco Studio 26/sdk/default/openharmony/native')
    output = args.output or ROOT/'.build/phone-engine-test/libdirectdesk_phone.so'
    output = output.resolve()
    build_engine(args.work.resolve(), args.go.resolve(), ndk.resolve(), output, args.platform,
                 load_client_config(args.account_config))
    with output.open("rb") as stream:
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
    output.with_suffix(output.suffix + ".sha256").write_text(digest + "\n", encoding="ascii")
