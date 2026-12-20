"""Prepare and build the DirectDesk HarmonyOS controller from the pinned GPL source."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import zipfile

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "mobile"))
from build_version import expected_mobile_builds, read_product_version

BUNDLE = "com.directdesk.remote"
PRODUCT_VERSION = read_product_version()
VERSION = PRODUCT_VERSION["version"]
VERSION_CODE = expected_mobile_builds(PRODUCT_VERSION)["harmony"]
MEDIA_PROOF = ROOT / "evidence/harmony-native-media-recovery-056.json"


def write_json(path, data):
    path.write_text(json.dumps(data, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")


def verified(path, expected):
    with path.open("rb") as file:
        if hashlib.file_digest(file, "sha256").hexdigest() != expected:
            raise ValueError(f"构建输入校验失败：{path.name}")
    return path


def prepare(work, ide):
    proof = json.loads(MEDIA_PROOF.read_text("utf8"))
    archive = next(name for name in proof["upstreamSources"] if name.startswith("moonlight-harmony-"))
    native = verified(ROOT / proof["localOutput"], proof["sha256"])
    work.mkdir(parents=True, exist_ok=False)
    with zipfile.ZipFile(verified(ROOT / ".engine-cache" / archive, proof["upstreamSources"][archive])) as z:
        for entry in z.infolist():
            if entry.is_dir():
                continue
            parts = Path(entry.filename).parts[1:]
            if not parts or ".." in parts:
                raise ValueError("Unexpected upstream path")
            if parts[0] not in ("AppScope", "hvigor", "entry", "nativelib", "LICENSE", "OPEN_SOURCE_LICENSES.md",
                                "PRIVACY_POLICY.md", "hvigorfile.ts"):
                continue
            if parts[:4] == ("nativelib", "src", "main", "cpp") and parts[4:5] != ("types",):
                continue
            path = work.joinpath(*parts)
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(z.read(entry))
    app_file = work / "AppScope/app.json5"
    app = json.loads(app_file.read_text("utf8"))
    app["app"].update(bundleName=BUNDLE, vendor="DirectDesk", versionCode=VERSION_CODE, versionName=VERSION)
    write_json(app_file, app)
    for resource in work.rglob("string.json"):
        strings = json.loads(resource.read_text("utf-8-sig"))
        for entry in strings.get("string", []):
            if entry["name"] in ("app_name", "EntryAbility_label"):
                entry["value"] = "DirectDesk"
        write_json(resource, strings)
    page = work / "entry/src/main/ets/pages/Index.ets"
    page.write_text(page.read_text("utf8").replace("Text('Moonlight')", "Text('DirectDesk')")
                    .replace("Text('V+')", "Text($r('app.string.directdesk_version'))").replace("欢迎使用 Moonlight V+", "欢迎使用 DirectDesk")
                    .replace("Powered by AlkaidLab", "串流引擎 · Moonlight / AlkaidLab"), encoding="utf8")
    devices = work / "entry/src/main/ets/pages/PcListPageV2.ets"
    devices.write_text(devices.read_text("utf8").replace("自动发现局域网内运行 Foundation Sunshine 的电脑",
                                                        "查找同一网络内已开启桌面服务的电脑"), encoding="utf8")
    write_json(work / "oh-package.json5", {"modelVersion": "5.0.0", "name": "directdesk", "version": VERSION,
                                          "license": "GPL-3.0", "dependencies": {}})
    write_json(work / "build-profile.json5", {
        "app": {"products": [{"name": "default", "compatibleSdkVersion": "5.0.0(12)", "targetSdkVersion": "6.1.1(24)", "runtimeOS": "HarmonyOS",
                              "buildOption": {"strictMode": {"useNormalizedOHMUrl": True}}}],
                "buildModeSet": [{"name": "debug"}, {"name": "release"}]},
        "modules": [{"name": n, "srcPath": "./" + n, "targets": [{"name": "default"}]} for n in ("entry", "nativelib")]})
    write_json(work / "nativelib/build-profile.json5", {"apiType": "stageMode",
                                                       "targets": [{"name": "default", "runtimeOS": "HarmonyOS"}]})
    libs = work / "nativelib/libs/arm64-v8a"
    libs.mkdir(parents=True)
    shutil.copy2(native, libs / native.name)
    shutil.copy2(ide / "sdk/default/openharmony/native/llvm/lib/aarch64-linux-ohos/libc++_shared.so", libs)
    # Only request permissions needed by this phone controller's current streaming path.
    config = work / "entry/src/main/module.json5"
    module = json.loads(config.read_text("utf8"))
    module["module"]["requestPermissions"] = [
        item for item in module["module"]["requestPermissions"]
        if item["name"] in ("ohos.permission.INTERNET", "ohos.permission.GET_NETWORK_INFO", "ohos.permission.VIBRATE")]
    write_json(config, module)


def build(work, ide, engine, engine_sha256, account_config=None, phone_share_preview=False):
    sys.path.insert(0, str(ROOT / "network/selfhost"))
    from client_config import check_phone_engine
    check_phone_engine(verified(engine, engine_sha256), account_config)
    from network.prepare_bridge import prepare_bridge
    from screen.prepare_share import configure_share_preview, disable_share_preview
    overlays = ROOT / "mobile/harmony"
    prepare_bridge(work, ide, engine, engine_sha256)
    proof = json.loads(MEDIA_PROOF.read_text("utf8"))
    media = verified(ROOT / proof["localOutput"], proof["sha256"])
    shutil.copyfile(media, work / "nativelib/libs/arm64-v8a" / media.name)
    shutil.copyfile(overlays / "PhoneNetwork.ets", work / "entry/src/main/ets/service/network/PhoneNetwork.ets")
    app_file = work / "AppScope/app.json5"
    app = json.loads(app_file.read_text("utf8"))
    if app["app"]["bundleName"] != BUNDLE:
        raise ValueError("请选择已经准备好的 DirectDesk 工程。")
    app["app"]["entityType"] = "utility"
    module_path = work / "entry/src/main/module.json5"
    module = json.loads(module_path.read_text("utf8"))
    entry = next(a for a in module["module"]["abilities"] if a["name"] == "EntryAbility")
    home = next(skill for skill in entry["skills"] if "entity.system.home" in skill["entities"])
    home["actions"] = ["ohos.want.action.home"]
    entry["startWindowIcon"] = "$media:app_icon"
    write_json(module_path, module)
    # PNG rendition of the existing Windows shortcut artwork, with the same colors and proportions.
    for folder in ("AppScope/resources/base/media", "entry/src/main/resources/base/media"):
        base = work / folder
        for name in ("app_icon.png", "app_icon_background.png", "app_icon_foreground.png"):
            shutil.copyfile(overlays / "branding" / name, base / name)
    app["app"].update(versionCode=VERSION_CODE, versionName=VERSION)
    write_json(app_file, app)
    package_file = work / "oh-package.json5"
    package = json.loads(package_file.read_text("utf8"))
    package["version"] = VERSION
    write_json(package_file, package)
    strings_file = work / "entry/src/main/resources/base/element/string.json"
    strings = json.loads(strings_file.read_text("utf-8-sig"))
    strings["string"] = [entry for entry in strings["string"] if entry["name"] != "directdesk_version"]
    strings["string"].append({"name": "directdesk_version", "value": "v" + VERSION})
    write_json(strings_file, strings)
    # The first installed debug build used literals. Migrate its prepared checkout
    # without regenerating DevEco's device signing configuration.
    for relative, old, new in [
        ("pages/Index.ets", "Text('0.2.22')", "Text($r('app.string.directdesk_version'))"),
        ("components/PcListTitleBar.ets", " 台设备 · v0.2.22`)", " 台设备`)")]:
        path = work / "entry/src/main/ets" / relative
        contents = path.read_text("utf8")
        if old in contents:
            path.write_text(contents.replace(old, new), encoding="utf8")
    shutil.copyfile(overlays / "branding/desktop_cursor.svg", work / "entry/src/main/resources/base/media/desktop_cursor.svg")
    for component in ("SessionNetworkButton.ets", "DesktopMouseDock.ets", "PhoneFileInbox.ets"):
        shutil.copyfile(overlays / component, work / "entry/src/main/ets/components" / component)
    shutil.copyfile(overlays / "AccountLoginCode.ets", work / "entry/src/main/ets/service/network/AccountLoginCode.ets")
    for component in ("PhoneAccount.ets", "PhoneAccountStore.ets", "PhoneDeployment.ets"):
        shutil.copyfile(overlays / component, work / "entry/src/main/ets/service/network" / component)
    if account_config is not None:
        values = (("phoneManagementOrigin", "managementURL"), ("phoneIdentityOrigin", "identityURL"),
                  ("phonePublishableKey", "publishableKey"))
        deployment = work / "entry/src/main/ets/service/network/PhoneDeployment.ets"
        deployment.write_text("".join(f"export const {export}: string = {json.dumps(account_config[key])};\n"
                                       for export, key in values), encoding="utf-8")
    shutil.copyfile(overlays / "PhoneAccountPanel.ets", work / "entry/src/main/ets/components/PhoneAccountPanel.ets")
    apply = ["git", "apply", "--no-index", "--ignore-space-change", "--whitespace=nowarn"]
    stream_renewal = overlays / "stream-account-renewal.patch"
    if subprocess.run([*apply, "--reverse", "--check", stream_renewal], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", stream_renewal], cwd=work, check=True)
    compatibility = overlays / "api12-stream-components.patch"
    if subprocess.run([*apply, "--reverse", "--check", compatibility], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", compatibility], cwd=work, check=True)
    file_transfer = overlays / "desktop-file-transfer.patch"
    if subprocess.run([*apply, "--reverse", "--check", file_transfer], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", file_transfer], cwd=work, check=True)
    # Unlayer the home redesign first so earlier patches can be checked on resumed projects.
    startup_traffic_patch = overlays / "account-startup-traffic.patch"
    if subprocess.run([*apply, "--reverse", "--check", startup_traffic_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", startup_traffic_patch], cwd=work, check=True)
    resume_state_patch = overlays / "desktop-resume-state.patch"
    if subprocess.run([*apply, "--reverse", "--check", resume_state_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", resume_state_patch], cwd=work, check=True)
    startup_read_patch = overlays / "desktop-startup-read.patch"
    if subprocess.run([*apply, "--reverse", "--check", startup_read_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", startup_read_patch], cwd=work, check=True)
    tools_patch = overlays / "desktop-tools.patch"
    if subprocess.run([*apply, "--reverse", "--check", tools_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", tools_patch], cwd=work, check=True)
    zoom_patch = overlays / "desktop-zoom.patch"
    if subprocess.run([*apply, "--reverse", "--check", zoom_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", zoom_patch], cwd=work, check=True)
    mouse_patch = overlays / "desktop-mouse.patch"
    if subprocess.run([*apply, "--reverse", "--check", mouse_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", mouse_patch], cwd=work, check=True)
    start_patch = overlays / "account-desktop-start.patch"
    if subprocess.run([*apply, "--reverse", "--check", start_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", start_patch], cwd=work, check=True)
    compact_home = overlays / "compact-device-home.patch"
    if subprocess.run([*apply, "--reverse", "--check", compact_home], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", compact_home], cwd=work, check=True)
    personal_patch = overlays / "personal-home.patch"
    if subprocess.run([*apply, "--reverse", "--check", personal_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", personal_patch], cwd=work, check=True)
    product_patch = overlays / "directdesk-home-about.patch"
    if subprocess.run([*apply, "--reverse", "--check", product_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", product_patch], cwd=work, check=True)
    shutil.copyfile(overlays / "ProductInfo.ets", work / "entry/src/main/ets/common/ProductInfo.ets")
    shutil.copyfile(overlays / "CHANGELOG.md", work / "entry/src/main/resources/rawfile/CHANGELOG.md")
    connect_patch = overlays / "connect-device.patch"
    if subprocess.run([*apply, "--reverse", "--check", connect_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", connect_patch], cwd=work, check=True)
    center_patch = overlays / "center-title.patch"
    if subprocess.run([*apply, "--reverse", "--check", center_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", center_patch], cwd=work, check=True)
    for name in ("PhoneProfileEditor.ets", "AccountFields.ets", "HomeBackground.ets", "DebugAwakeSwitch.ets", "PhotoCropButton.ets"):
        shutil.copyfile(overlays / name, work / "entry/src/main/ets/components" / name)
    surface_patch = overlays / "plain-surface.patch"
    if subprocess.run([*apply, "--reverse", "--check", surface_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", surface_patch], cwd=work, check=True)
    layout_patch = overlays / "flat-home.patch"
    if subprocess.run([*apply, "--reverse", "--check", layout_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", layout_patch], cwd=work, check=True)
    update_patch = overlays / "phone-update.patch"
    if subprocess.run([*apply, "--reverse", "--check", update_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", update_patch], cwd=work, check=True)
    shutil.copyfile(overlays / "PhoneRelease.ets", work / "entry/src/main/ets/service/network/PhoneRelease.ets")
    shutil.copyfile(overlays / "PhoneUpdateButton.ets", work / "entry/src/main/ets/components/PhoneUpdateButton.ets")
    home_patch = overlays / "account-home.patch"
    if subprocess.run([*apply, "--reverse", "--check", home_patch], cwd=work, capture_output=True).returncode == 0:
        subprocess.run([*apply, "--reverse", home_patch], cwd=work, check=True)
    for patch in [overlays / name for name in ("controller-ui.patch", "session-controls.patch",
                                               "account-scan.patch", "version-header.patch", "phone-account.patch", "account-home.patch", "phone-update.patch", "flat-home.patch", "plain-surface.patch", "center-title.patch", "connect-device.patch", "directdesk-home-about.patch", "personal-home.patch", "compact-device-home.patch", "pairing-log.patch", "stream-start-timeout.patch", "account-desktop-start.patch", "account-serverinfo-timeout.patch", "stream-core-capability.patch", "desktop-mouse.patch", "desktop-tools.patch", "desktop-startup-read.patch", "desktop-resume-state.patch", "desktop-poll.patch", "account-startup-traffic.patch", "front-desktop-recovery.patch")]:
        applied = subprocess.run([*apply, "--reverse", "--check", patch], cwd=work, capture_output=True)
        if applied.returncode != 0:
            subprocess.run([*apply, "--check", patch], cwd=work, check=True)
            subprocess.run([*apply, patch], cwd=work, check=True)
    subprocess.run([*apply, file_transfer], cwd=work, check=True)
    subprocess.run([*apply, compatibility], cwd=work, check=True)
    subprocess.run([*apply, stream_renewal], cwd=work, check=True)
    subprocess.run([*apply, zoom_patch], cwd=work, check=True)
    if phone_share_preview:
        configure_share_preview(work, ide)
    else:
        disable_share_preview(work)
    config = work / "entry/src/main/ets/config"
    for name in ("DevKeySecret.ets", "GitHubOAuthConfig.ets"):
        if not (config / name).exists():
            shutil.copyfile(config / (name + ".example"), config / name)
    env = dict(os.environ, DEVECO_SDK_HOME=str(ide / "sdk"), JAVA_HOME=str(ide / "jbr"),
               PATH=os.pathsep.join([str(ide / "jbr/bin"), str(ide / "tools/node"),
                                     str(ide / "tools/ohpm/bin"), os.environ["PATH"]]))
    node = ide / "tools/node/node.exe"
    subprocess.run([node, ide / "tools/ohpm/bin/pm-cli.js", "install"], cwd=work, env=env, check=True)
    subprocess.run([node, ide / "tools/hvigor/bin/hvigorw.js", "assembleHap", "--mode", "module",
                    "-p", "module=entry@default", "-p", "product=default", "--no-daemon"], cwd=work, env=env, check=True)


def verify_share_controls(bytecode, enabled):
    # A reused project can retain the native library after an account panel
    # update removes the actual invitation and stop controls. Check the HAP.
    controls = ("openPhoneScreenShare", "acceptPhoneScreenInvitation", "stopPhoneScreenShare",
                "acceptPhoneBoardInvitation", "directDeskShareBoard", "takeBoardGesture")
    present = [key for key in controls if key.encode("ascii") in bytecode]
    if enabled and len(present) != len(controls):
        raise ValueError("手机共享界面缺少入口：" + ", ".join(k for k in controls if k not in present))
    if not enabled and present:
        raise ValueError("未启用手机画面共享的安装包包含共享入口")


def export_unsigned(work, output, phone_share_preview=False):
    source = work / "entry/build/default/outputs/default/entry-default-unsigned.hap"
    with zipfile.ZipFile(source) as bundle:
        metadata = json.loads(bundle.read("module.json"))
        if (bundle.testzip() or metadata["app"]["bundleName"] != BUNDLE or
                metadata["app"]["versionName"] != VERSION or metadata["app"]["versionCode"] != VERSION_CODE):
            raise ValueError("安装包完整性或应用信息不匹配")
        modules = {}
        expected = ["ets/modules.abc", "libs/arm64-v8a/libmoonlight_nativelib.so",
                    "libs/arm64-v8a/libc++_shared.so", "libs/arm64-v8a/libdirectdesk_phone.so", "libs/arm64-v8a/libdirectdesk_wireless.so"]
        preview_lib = "libs/arm64-v8a/libdirectdesk_screen_share.so"
        if phone_share_preview:
            expected.append(preview_lib)
            entry = next(a for a in metadata["module"]["abilities"] if a["name"] == "EntryAbility")
            grants = {p["name"] for p in metadata["module"]["requestPermissions"]}
            if ("audioRecording" not in entry.get("backgroundModes", []) or
                    "ohos.permission.KEEP_BACKGROUND_RUNNING" not in grants or
                    "ohos.permission.MICROPHONE" in grants):
                raise ValueError("手机画面共享的后台任务或麦克风权限声明不正确")
        elif preview_lib in bundle.namelist():
            raise ValueError("正式包包含手机画面预览组件")
        for name in expected:
            contents = bundle.read(name)
            if name == "ets/modules.abc":
                verify_share_controls(contents, phone_share_preview)
            if not contents or (name.endswith(".so") and
                                (contents[:4] != b"\x7fELF" or contents[18:20] != b"\xb7\x00")):
                raise ValueError("安装包组件为空或架构不匹配：" + name)
            modules[name] = hashlib.sha256(contents).hexdigest()
    output.mkdir(exist_ok=True, parents=True)
    kind = "phone-share-preview" if phone_share_preview else "arm64"
    target = output / f"DirectDesk-{VERSION}-{kind}-unsigned.hap"
    shutil.copyfile(source, target)
    write_json(output / "harmony-package.json", dict(package=target.name, size=target.stat().st_size,
               sha256=hashlib.sha256(target.read_bytes()).hexdigest(), bundle=BUNDLE, version=VERSION,
               build=VERSION_CODE, modules=modules, phoneSharePreview=phone_share_preview,
               permissions=[p["name"] for p in metadata["module"]["requestPermissions"]], signed=False))


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("work", type=Path)
    cli.add_argument("--ide", type=Path, default=Path("D:/Huawei/DevEco Studio 26"))
    cli.add_argument("--resume", action="store_true", help="Build an already prepared development checkout")
    cli.add_argument("--export-unsigned", type=Path, help="Export and verify a development HAP")
    cli.add_argument("--engine", type=Path, default=ROOT / ".build/phone-engine-test/libdirectdesk_phone.so",
                     help="Isolated build of libdirectdesk_phone.so")
    cli.add_argument("--engine-sha256", help="Expected SHA-256. Defaults to the engine build's .sha256 file")
    cli.add_argument("--account-config", type=Path, help="Public state/client.json from the deployment")
    cli.add_argument("--product-version", type=Path, help="Version JSON for a staged candidate")
    cli.add_argument("--phone-share-preview", action="store_true", help="Build the opt-in HarmonyOS phone sharing preview")
    args = cli.parse_args()
    if args.product_version:
        product = read_product_version(args.product_version)
        VERSION, VERSION_CODE = product["version"], expected_mobile_builds(product)["harmony"]
    engine = args.engine.resolve()
    digest = args.engine_sha256
    if not digest:
        receipt = engine.with_suffix(engine.suffix + ".sha256")
        if not receipt.is_file():
            cli.error("Build the phone network library first, or specify its verified SHA-256 with --engine-sha256.")
        digest = receipt.read_text(encoding="ascii").strip()
    if not args.resume:
        prepare(args.work.resolve(), args.ide)
    sys.path.insert(0, str(ROOT / "network/selfhost"))
    from client_config import load_client_config
    build(args.work.resolve(strict=True), args.ide, engine, digest, load_client_config(args.account_config), args.phone_share_preview)
    if args.export_unsigned:
        export_unsigned(args.work, args.export_unsigned, args.phone_share_preview)
