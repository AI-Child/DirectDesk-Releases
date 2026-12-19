"""Read the shared release version or a staged mobile candidate version."""

import json
from pathlib import Path
import re


def expected_mobile_builds(product):
    builds = product.get("mobileBuilds", dict.fromkeys(("harmony", "android"), product.get("mobileBuild")))
    if (not isinstance(builds, dict) or builds.keys() != {"harmony", "android"}
            or any(type(build) is not int or not 0 < build < 2**31 for build in builds.values())):
        raise ValueError("请为原生鸿蒙和鸿蒙 4 兼容版指定有效的构建号")
    return builds


def read_product_version(override=None):
    path = override or Path(__file__).resolve().parents[1] / "product-version.json"
    product = json.loads(path.read_bytes())
    version = product["version"]
    if not isinstance(version, str) or not re.fullmatch(r"\d+\.\d+\.\d+", version, re.ASCII):
        raise ValueError("DirectDesk 的版本号无效")
    expected_mobile_builds(product)
    return product
