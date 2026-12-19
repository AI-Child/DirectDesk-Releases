"""Check the update metadata and verified entry signatures of DirectDesk HAP or APP files."""

import argparse
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
from zipfile import ZipFile


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def inspect_package(package, command, work):
    work.mkdir()
    hap = package
    if package.suffix.lower() == ".app":
        # DirectDesk's AppGallery package has one entry module. Keep the outer
        # package hash and verify the inner HAP without extracting other files.
        with ZipFile(package) as archive:
            entries = [file for file in archive.infolist() if file.filename.lower().endswith(".hap")]
            if len(entries) != 1 or entries[0].filename != "entry-default.hap":
                raise ValueError("APP 必须包含唯一的 DirectDesk 主模块 entry-default.hap")
            hap = work / "entry-default.hap"
            with archive.open(entries[0]) as source, hap.open("xb") as target:
                shutil.copyfileobj(source, target)
    elif package.suffix.lower() != ".hap":
        raise ValueError("需要 DirectDesk HAP 或 APP 文件")
    with ZipFile(hap) as archive:
        metadata = json.loads(archive.read("module.json"))
    app, module = metadata["app"], metadata["module"]
    if (app["bundleName"] != "com.directdesk.remote" or type(app["versionCode"]) is not int or
            app["versionCode"] <= 0 or not isinstance(app["versionName"], str) or module.get("type") != "entry"):
        raise ValueError("需要 DirectDesk 原生鸿蒙安装包")
    package_digest = digest(package)
    fields = dict(apiReleaseType=app.get("apiReleaseType"), bundleType=app.get("bundleType"),
                  moduleType=module.get("type"), installationFree=module.get("installationFree"),
                  targetBundleName=module.get("targetBundleName", ""), targetPriority=module.get("targetPriority", 0))
    result = dict(package=package.name, sha256=package_digest, entrySha256=digest(hap) if hap != package else package_digest,
                  signatureScope="entryHap", signatureVerified=False, bundle=app["bundleName"],
                  version=app["versionName"], build=app["versionCode"],
                  minApiVersion=app.get("minAPIVersion"), targetApiVersion=app.get("targetAPIVersion"),
                  debug=app.get("debug"), updateMetadata=fields)
    chain, profile, report = (work / name for name in ("chain.cer", "profile.p7b", "verification.json"))
    signature = subprocess.run([*command, "verify-app", "-inFile", hap, "-outCertChain", chain,
                                "-outProfile", profile], capture_output=True, timeout=45)
    if signature.returncode or not (chain.is_file() and profile.is_file()):
        return result, None
    subprocess.run([*command, "verify-profile", "-inFile", profile, "-outFile", report],
                   capture_output=True, timeout=45, check=True)
    verified = json.loads(report.read_bytes())
    if verified.get("verifiedPassed") is not True:
        return result, None
    content = verified["content"]
    provision = json.loads(content) if isinstance(content, str) else content
    info = provision["bundle-info"]
    profile_type = provision["type"]
    if info["bundle-name"] != result["bundle"] or profile_type not in {"debug", "release"}:
        raise ValueError("签名配置与安装包内的应用信息不一致")
    identifier = info.get("app-identifier")
    if not isinstance(identifier, str) or not identifier:
        raise ValueError("签名配置缺少应用标识")
    result.update(signatureVerified=True, profileType=profile_type, distribution=provision.get("app-distribution-type"))
    return result, (identifier, digest(chain))


def compare(previous, candidate, ide, scratch):
    command = [ide / "jbr/bin/java.exe", "-jar", ide / "sdk/default/openharmony/toolchains/lib/hap-sign-tool.jar"]
    with tempfile.TemporaryDirectory(dir=scratch, prefix="harmony-signature-") as directory:
        work = Path(directory)
        before, before_signing = inspect_package(previous, command, work / "previous")
        after, after_signing = inspect_package(candidate, command, work / "candidate")
    identities = None
    if before_signing is not None and after_signing is not None:
        identities = dict(sameAppIdentifier=before_signing[0] == after_signing[0],
                          sameCertificateChain=before_signing[1] == after_signing[1],
                          sameProfileType=before["profileType"] == after["profileType"],
                          sameDistribution=before["distribution"] == after["distribution"])
    # Huawei checks apiReleaseType and the other package fields during updates.
    # A raw certificate-chain digest is only a comparison detail, not appId.
    fields = {}
    for key, previous_value in before["updateMetadata"].items():
        candidate_value = after["updateMetadata"][key]
        fields[key] = (previous_value == candidate_value
                       if previous_value is not None and candidate_value is not None else None)
    return dict(previous=before, candidate=after, buildIncreases=after["build"] > before["build"],
                identityComparison=identities, sameUpdateMetadata=fields, onDeviceInstallationTested=False)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("previous", type=Path)
    parser.add_argument("candidate", type=Path)
    parser.add_argument("--ide", type=Path, default=Path("D:/Huawei/DevEco Studio 26"))
    parser.add_argument("--scratch", type=Path, help="本地临时目录。提取的签名配置不会保存在核验记录中。")
    args = parser.parse_args()
    result = compare(args.previous.resolve(strict=True), args.candidate.resolve(strict=True), args.ide, args.scratch)
    print(json.dumps(result, indent=2))
