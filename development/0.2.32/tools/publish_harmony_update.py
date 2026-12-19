"""Publish the mobile update channel only after the matching downloads are public."""
import argparse
import base64
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import zipfile

ROOT = Path(__file__).resolve().parents[1]
REPO = "repositories/1481600405"
CHANNEL = REPO + "/contents/harmony-update.json"
sys.path.insert(0, str(ROOT / "mobile"))
from build_version import expected_mobile_builds, read_product_version

def read(path):
    return json.loads(subprocess.check_output(["gh", "api", path]))

def write_git(method, endpoint, payload):
    data = subprocess.check_output(["gh", "api", "--method", method, REPO + endpoint, "--input", "-"],
                                   input=json.dumps(payload).encode())
    return json.loads(data)


def read_channels(revision):
    return {name: json.loads(base64.b64decode(read(f"{REPO}/contents/{name}?ref={revision}")["content"]))
            for name in ("harmony-update.json", "android-update.json")}


START = "<!-- directdesk-downloads -->"
END = "<!-- /directdesk-downloads -->"


def read_guide(revision):
    item = read(f"{REPO}/contents/README.md?ref={revision}")
    return base64.b64decode(item["content"]).decode("utf-8")


def update_guide(guide, channels):
    if guide.count(START) != 1 or guide.count(END) != 1 or guide.index(START) >= guide.index(END):
        raise ValueError("请核对仓库首页的下载区标记，保留其他说明")
    native, android = channels["harmony-update.json"], channels["android-update.json"]
    version = native["version"]
    if version != android["version"]:
        raise ValueError("两个手机版本不一致")
    root = "https://github.com/AI-Child/DirectDesk-Releases/releases/tag"
    note = {"developer": "未签名的开发预览包，需自行配置调试签名，无法直接在手机上安装。",
            "appgallery": "通过客户端检查更新，按提示前往华为应用市场安装。"}[native["distribution"]]
    apk = "测试 APK" if android["bundle"].endswith(".debug") else "APK"
    block = f"""## 下载 DirectDesk {version}

| 设备 | 下载与更新 | 适用范围 |
| --- | --- | --- |
| Windows 11 x64 | [完整安装包和增量更新]({root}/v{version}) | 首次安装选文件名以 `-win-x64-setup.exe` 结尾的附件。 |
| 原生鸿蒙 ARM64 | [构建 {native['build']} 和手机端源码]({root}/harmony-v{version}-build.{native['build']}) | {note} |
| 鸿蒙 4 兼容端 ARM64 | [构建 {android['build']} 的{apk}]({root}/android-v{version}-build.{android['build']}) | 需要系统支持安装 Android 应用。 |"""
    return guide.split(START)[0] + START + "\n" + block + "\n" + END + guide.split(END)[1]


def publish_pair(version, builds, native, android, android_asset):
    """Advance both phone update feeds in one non-forced GitHub commit."""
    channels = {
        "harmony-update.json": dict(bundle=native["bundle"], version=version, build=builds["harmony"],
                                    distribution="appgallery", appGalleryId=native["appGalleryId"]),
        "android-update.json": dict(bundle=android["bundle"], version=version, build=builds["android"],
                                    size=android_asset["size"], sha256=android_asset["digest"].removeprefix("sha256:")),
    }
    head = read(REPO + "/git/ref/heads/main")["object"]["sha"]
    current = read_channels(head)
    if any(old["build"] >= channels[name]["build"] and old != channels[name] for name, old in current.items()):
        raise ValueError("手机公开更新通道已有相同或更高构建，无法覆盖")
    guide = read_guide(head)
    updated = update_guide(guide, channels)
    if current == channels and guide == updated:
        return head
    parent = read(REPO + "/git/commits/" + head)
    entries = [dict(path=name, mode="100644", type="blob", content=json.dumps(channel, indent=2) + "\n")
               for name, channel in channels.items()]
    if updated != guide:
        entries.append(dict(path="README.md", mode="100644", type="blob", content=updated))
    tree = write_git("POST", "/git/trees", {"base_tree": parent["tree"]["sha"], "tree": entries})
    commit = write_git("POST", "/git/commits", {"tree": tree["sha"], "parents": [head],
                       "message": f"发布 DirectDesk {version} 两个手机更新通道"})["sha"]
    advanced = write_git("PATCH", "/git/refs/heads/main", {"sha": commit, "force": False})
    if advanced["object"]["sha"] != commit or read_channels(commit) != channels or read_guide(commit) != updated:
        raise ValueError("手机更新通道或仓库首页与预期不一致")
    return commit


def verify_package(path, asset, version, build):
    with path.open("rb") as stream:
        digest = "sha256:" + hashlib.file_digest(stream, "sha256").hexdigest()
    if digest != asset.get("digest") or path.stat().st_size != asset["size"]:
        raise ValueError("安装包与 GitHub 发布附件不一致")
    with zipfile.ZipFile(path) as package:
        app = json.loads(package.read("module.json"))["app"]
    if (app.get("bundleName"), app.get("versionName"), app.get("versionCode")) != (
        "com.directdesk.remote", version, build
    ):
        raise ValueError("安装包内的应用、产品版本或构建号与更新通道不一致")


def publish(build, local_package=None, product_version=None):
    product = read_product_version(product_version)
    if product_version is not None and build != expected_mobile_builds(product)["harmony"]:
        raise ValueError("手机构建号与待发布的版本文件不一致")
    version = product["version"]
    tag = f"harmony-v{version}-build.{build}"
    windows_tag = f"v{version}"
    windows_release = read(REPO + "/releases/tags/" + windows_tag)
    release = read(REPO + "/releases/tags/" + tag)
    package = f"DirectDesk-{version}-arm64-unsigned.hap"
    asset = next((a for a in release["assets"] if a["name"] == package and a["state"] == "uploaded"), None)
    # Windows can move to a newer maintenance release while this build is being verified.
    if (windows_release["tag_name"] != windows_tag or windows_release["draft"] or windows_release["prerelease"]
            or release["tag_name"] != tag or release["draft"] or not asset):
        raise ValueError("The public downloads for this product version are not ready")
    if local_package is not None:
        verify_package(local_package, asset, version, build)
    else:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / package
            with path.open("wb") as output:
                subprocess.run(["gh", "api", REPO + "/releases/assets/" + str(asset["id"]),
                                "-H", "Accept: application/octet-stream"], stdout=output, check=True)
            verify_package(path, asset, version, build)
    channel = dict(bundle="com.directdesk.remote", version=version, build=build, distribution="developer")
    content = (json.dumps(channel, indent=2) + "\n").encode()
    body = {"message":f"发布鸿蒙 {version} 更新通道（构建 {build}）", "content":base64.b64encode(content).decode()}
    items = read(REPO + "/contents")
    if any(item["name"] == "harmony-update.json" for item in items):
        current = read(CHANNEL)
        old = json.loads(base64.b64decode(current["content"]))
        if old == channel:
            return
        if old.get("distribution") == "appgallery":
            raise ValueError("原生鸿蒙已使用应用市场联网更新，不能重新指向开发预览")
        if old["build"] >= build:
            raise ValueError("A newer or conflicting mobile build is already public")
        body["sha"] = current["sha"]
    subprocess.run(["gh","api","--method","PUT",CHANNEL,"--silent","--input","-"],input=json.dumps(body).encode(),check=True)
    if json.loads(base64.b64decode(read(CHANNEL)["content"])) != channel:
        raise ValueError("Published channel did not match the release")

if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("build",type=int)
    parser.add_argument("--package", type=Path, help="核验本地 HAP 与已上传附件一致，节省重复下载")
    parser.add_argument("--product-version", type=Path, help="已验收手机构建的版本文件")
    args = parser.parse_args()
    publish(args.build, args.package, args.product_version)
