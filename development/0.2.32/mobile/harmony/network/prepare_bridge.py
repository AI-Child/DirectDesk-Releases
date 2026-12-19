"""Install the ARM64 userspace controller and build its ArkTS binding for the entry module."""
import hashlib
import json
import shutil
import subprocess
from pathlib import Path


def prepare_bridge(project, ide, engine, expected_sha256):
    here = Path(__file__).parent
    with engine.open("rb") as stream:
        if hashlib.file_digest(stream, "sha256").hexdigest() != expected_sha256:
            raise ValueError("手机网络组件校验失败")
    entry = project / "entry"
    libs = entry / "libs/arm64-v8a"
    libs.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(engine, libs / engine.name)
    ndk = ide / "sdk/default/openharmony/native"
    subprocess.run([ndk / "llvm/bin/clang.exe", "--target=aarch64-linux-ohos", "--sysroot=" + str(ndk / "sysroot"),
                    "-shared", "-fPIC", "-O2", "-Werror", "-Wl,-z,defs", here / "bridge.c",
                    "-L" + str(libs), "-ldirectdesk_phone", "-lace_napi.z", "-o", libs / "libdirectdesk_wireless.so"], check=True)
    types = entry / "types/directdesk_wireless"
    types.mkdir(parents=True, exist_ok=True)
    (types / "oh-package.json5").write_text(json.dumps(dict(name="libdirectdesk_wireless.so",version="1.0.0",types="./index.d.ts")), "utf8")
    (types / "index.d.ts").write_text("""interface Network {
  start(dir: string, token: string, until: number): Promise<string>;
  open(id: string): Promise<string>;
  paths(): Promise<string>;
  streamPath(peerId: string, playerRTT: number): Promise<string>;
  stop(): Promise<string>;
  sendFile(id: string, fd: number, name: string): Promise<string>;
  fileStatus(id: string): Promise<string>;
  cancelFile(id: string): Promise<string>;
  pollFile(id: string): Promise<string>;
  receiveFile(id: string, offer: string): Promise<string>;
  declineFile(id: string, offer: string): Promise<string>;
}
declare const network: Network;
export default network;
""", "utf8")
    dep = entry / "oh-package.json5"
    pkg = json.loads(dep.read_text("utf-8-sig"))
    pkg["dependencies"]["libdirectdesk_wireless.so"] = "file:./types/directdesk_wireless"
    dep.write_text(json.dumps(pkg,ensure_ascii=False,indent=2)+"\n","utf8")

