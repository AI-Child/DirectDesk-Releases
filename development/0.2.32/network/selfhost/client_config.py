"""Read the public client configuration emitted by the account operator."""
import json
import re
from urllib.parse import urlsplit


FIELDS = {"managementURL", "identityURL", "publishableKey"}
CONTROL_TRANSPORTS = {"grpc", "websocket"}
MARKER = b"DirectDesk-account-origin:"
END = b"|end-dd-origin|"


def load_client_config(path):
    if path is None:
        return None
    if path.stat().st_size > 8192:
        raise ValueError("客户端账号配置文件过大。")
    values = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(values, dict) or values.keys() not in (FIELDS, FIELDS | {"controlTransport"}):
        raise ValueError("请使用账号服务生成的 state/client.json。")
    management, identity, key = (values[name] for name in ("managementURL", "identityURL", "publishableKey"))
    if not all(isinstance(value, str) for value in (management, identity, key)):
        raise ValueError("客户端账号配置字段无效。")
    transport = values.get("controlTransport", "grpc")
    if not isinstance(transport, str) or transport not in CONTROL_TRANSPORTS:
        raise ValueError("客户端账号配置中的控制协议无效。")
    if not re.fullmatch(r"https://[A-Za-z0-9.-]{1,253}(?::[0-9]{1,5})?", management):
        raise ValueError("账号服务需要有效的 HTTPS 域名。")
    url = urlsplit(management)
    label = r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?"
    if (not re.fullmatch(label + r"(?:\." + label + r")+", url.hostname or "")
            or url.port == 0
            or identity != management + "/auth/v1"
            or not re.fullmatch(r"sb_publishable_[A-Za-z0-9_-]{1,240}", key)):
        raise ValueError("账号服务必须使用同一 HTTPS 域名和公开客户端密钥。")
    return values


def control_transport_linker_flags(config):
    if config is not None and config.get("controlTransport") == "websocket":
        return ["-X", "github.com/netbirdio/netbird/client/grpc.directdeskControlTransport=websocket"]
    return []


def phone_linker_flags(config):
    if config is None:
        return []
    return ["-X", "main.compiledPhoneDeployment=" + phone_deployment_marker(config).decode("ascii"),
            *control_transport_linker_flags(config)]


def phone_deployment_marker(config):
    origin = config["managementURL"].encode("ascii")
    transport = config.get("controlTransport", "grpc").encode("ascii")
    return MARKER + origin + b"|" + transport + END


def check_phone_engine(engine, config):
    payload = engine.read_bytes()
    markers = set(re.findall(MARKER + rb"https://[A-Za-z0-9.:-]+(?:\|(?:grpc|websocket))?" + re.escape(END),
                             payload))
    if config is None and markers:
        raise ValueError("请为已绑定账号服务的手机网络库提供原来的 state/client.json。")
    if config is not None and markers != {phone_deployment_marker(config)}:
        raise ValueError("手机应用和网络库的账号服务地址或控制协议不一致，请用同一份 state/client.json 重新构建网络库。")
