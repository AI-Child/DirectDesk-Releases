"""Install the opt-in HarmonyOS phone-view preview in a prepared entry module."""

import json
from pathlib import Path
import shutil
import subprocess


SOURCE = Path(__file__).resolve().parent
LIB = "libdirectdesk_screen_share.so"


def build_share_library(ide, libs, *, trace_surface=False):
    ndk = ide / "sdk/default/openharmony/native"
    subprocess.run([ndk / "llvm/bin/clang.exe", "--target=aarch64-linux-ohos",
                    "--sysroot=" + str(ndk / "sysroot"), "-std=c11", "-shared", "-fPIC", "-O2", "-Werror",
                    "-Wl,-z,defs", "-DDD_SHARE_LOG", *(["-DDD_SHARE_INPUT_TRACE"] if trace_surface else []),
                    SOURCE / "share.c", SOURCE / "encoder.c", "-L" + str(libs),
                    "-ldirectdesk_phone", "-lnative_avscreen_capture", "-lace_napi.z", "-lnative_media_core",
                    "-lnative_buffer", "-lnative_media_codecbase", "-lnative_media_venc", "-lnative_window", "-lhilog_ndk.z",
                    "-o", libs / LIB], check=True)


def configure_share_task(entry, enabled):
    path = entry / "src/main/module.json5"
    document = json.loads(path.read_text(encoding="utf-8-sig"))
    module = document["module"]
    ability = next(a for a in module["abilities"] if a["name"] == "EntryAbility")
    modes = ability.setdefault("backgroundModes", [])
    permissions = module.setdefault("requestPermissions", [])
    keep = "ohos.permission.KEEP_BACKGROUND_RUNNING"
    permissions[:] = [p for p in permissions if p.get("reason") != "$string:dd_nearby_mouse"]
    if enabled:
        if "audioRecording" not in modes:
            modes.append("audioRecording")
        if not any(p["name"] == keep for p in permissions):
            permissions.append({"name": keep})
    else:
        modes[:] = [m for m in modes if m != "audioRecording"]
        permissions[:] = [p for p in permissions if p["name"] != keep]
    path.write_text(json.dumps(document, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def configure_share_preview(project, ide, *, trace_surface=False):
    entry = project / "entry"
    configure_share_task(entry, True)
    (entry / "src/main/ets/components/NearbyMouse.ets").unlink(missing_ok=True)
    build_share_library(ide, entry / "libs/arm64-v8a", trace_surface=trace_surface)
    types = entry / "types/directdesk_screen_share"
    types.mkdir(parents=True, exist_ok=True)
    manifest = {"name": LIB, "version": "1.0.0", "types": "./index.d.ts"}
    (types / "oh-package.json5").write_text(json.dumps(manifest), encoding="utf-8")
    (types / "index.d.ts").write_text("""interface PhoneScreenShare {
  prepare(peerId: string, invitation: string): Promise<boolean>;
  pollInvitation(peerId: string): Promise<string>;
  start(width: number, height: number, boardInput: boolean): boolean;
  takeBoardGesture(): number[] | undefined;
  stop(): void;
  state(): number;
}
declare const screen: PhoneScreenShare;
export default screen;
""", encoding="utf-8")
    # An offline DevEco workspace may hold a detached copy of the local
    # declaration. Update that copy without following links to another project.
    cached = entry / "oh_modules" / LIB / "index.d.ts"
    declaration = types / "index.d.ts"
    if cached.is_file() and cached.read_bytes() != declaration.read_bytes():
        if not cached.resolve().is_relative_to(entry.resolve()) or cached.stat().st_nlink != 1:
            raise ValueError("共享模块类型声明链接到其他工程，请刷新本工程依赖")
        shutil.copyfile(declaration, cached)
    dependencies = entry / "oh-package.json5"
    package = json.loads(dependencies.read_text(encoding="utf-8-sig"))
    package["dependencies"][LIB] = "file:./types/directdesk_screen_share"
    dependencies.write_text(json.dumps(package, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    components = entry / "src/main/ets/components"
    shutil.copyfile(SOURCE / "ShareTask.ets", components / "ShareTask.ets")
    shutil.copyfile(SOURCE / "ShareBoard.ets", components / "ShareBoard.ets")
    shutil.copyfile(SOURCE / "PhoneScreenShare.ets", components / "PhoneScreenShare.ets")
    panel = components / "PhoneAccountPanel.ets"
    source = panel.read_text(encoding="utf-8")
    edits = [
        ("@Component\nexport struct PhoneAccountPanel", "import { PhoneScreenInvite, PhoneScreenShare } from './PhoneScreenShare';\n\n"
         "@Component\nexport struct PhoneAccountPanel"),
        ("  @State private fileInboxOpen: boolean = false;", "  @State private fileInboxOpen: boolean = false;\n"
         "  @State private sharePreviewOpen: boolean = false;\n"
         "  @State private shareBoardInput: boolean = false;\n"
         "  @State private invitedSharePeer: string = '';\n"
         "  @State private shareInvitation: string = '';"),
        ("      } else if (this.signedIn && this.fileInboxOpen) {",
         "      } else if (this.signedIn && this.sharePreviewOpen) {\n"
         "        PhoneScreenShare({ peers: this.devices, aliases: this.aliasNames,\n"
         "          boardInput: this.shareBoardInput,\n"
         "          invitedPeer: this.invitedSharePeer, invitation: this.shareInvitation,\n"
         "          close: (): void => { this.shareBoardInput = false; this.sharePreviewOpen = false; } });\n"
         "      } else if (this.signedIn && this.fileInboxOpen) {"),
        ("      } else if (this.signedIn) {\n        Scroll() {",
         "      } else if (this.signedIn) {\n"
         "        PhoneScreenInvite({ peers: this.devices, aliases: this.aliasNames,\n"
         "          accept: (peer: string, invitation: string, board: boolean): void => {\n"
         "            this.shareBoardInput = board;\n"
         "            this.invitedSharePeer = peer; this.shareInvitation = invitation; this.sharePreviewOpen = true;\n"
         "          } });\n        Scroll() {"),
        ("          Button('已接收文件', {type:ButtonType.Normal})",
         "          Button('共享手机画面', {type:ButtonType.Normal}).height(34).borderRadius(12)\n"
         "            .fontColor('#245E96').backgroundColor(Color.Transparent).id('openPhoneScreenShare')\n"
         "            .onClick(() => { this.invitedSharePeer = ''; this.shareInvitation = ''; this.shareBoardInput = false; this.sharePreviewOpen = true; })\n"
         "          Button('已接收文件', {type:ButtonType.Normal})"),
    ]
    for old, new in edits:
        if source.count(old) != 1:
            raise ValueError("Unexpected Harmony phone account preview insertion point")
        source = source.replace(old, new, 1)
    panel.write_text(source, encoding="utf-8")


def disable_share_preview(project):
    entry = project / "entry"
    configure_share_task(entry, False)
    (entry / "src/main/ets/components/ShareTask.ets").unlink(missing_ok=True)
    (entry / "src/main/ets/components/ShareBoard.ets").unlink(missing_ok=True)
    (entry / "src/main/ets/components/NearbyMouse.ets").unlink(missing_ok=True)
    (entry / "libs/arm64-v8a" / LIB).unlink(missing_ok=True)
    (entry / "src/main/ets/components/PhoneScreenShare.ets").unlink(missing_ok=True)
    dependencies = entry / "oh-package.json5"
    package = json.loads(dependencies.read_text(encoding="utf-8-sig"))
    if package["dependencies"].pop(LIB, None) is not None:
        dependencies.write_text(json.dumps(package, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
