"""Prepare the DirectDesk Android controller from pinned Moonlight sources."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import zipfile


ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "mobile"))
from build_version import expected_mobile_builds, read_product_version

ANDROID = Path(__file__).parent
DEPENDENCIES = (
    ("moonlight-core-874ac9548f1bd6f095ef2b435c42cdde460e7821.zip",
     "6e19484fd51d504a6b5ad530d83e30d23aaac277d2a5b856b8445ae3a72020a7", ""),
    ("enet-aca87840b57f045a1f7f9299e4b1b9b8e2a5e2f1.zip",
     "c84d3ac2678484a4b59488866e8731fa28f768daa5c2e0902e0891f8cd4bcbf1", "enet"),
    ("nanors-b1e3c22ca0cdc0bb83e3cd6ed1a2fc77869ed99a.zip",
     "d14dc457db6268590d42ebe059a34ef57e35bef2ae8b5e415f8561e3e1fce12d", "nanors"),
)


def extract(archive, sha256, destination):
    with archive.open("rb") as stream:
        if hashlib.file_digest(stream, "sha256").hexdigest() != sha256:
            raise ValueError(f"Checksum mismatch: {archive.name}")
    destination.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(archive) as source:
        for member in source.infolist():
            if member.is_dir():
                continue
            output = destination.joinpath(*Path(member.filename).parts[1:]).resolve()
            if not output.is_relative_to(destination):
                raise ValueError("Invalid source archive path")
            output.parent.mkdir(parents=True, exist_ok=True)
            with source.open(member) as data, output.open("wb") as result:
                shutil.copyfileobj(data, result)


def replace(path, replacements):
    text = path.read_text(encoding="utf8")
    for before, after in replacements:
        if text.count(before) != 1:
            raise ValueError(f"Unexpected upstream source in {path.name}: {before[:70]}")
        text = text.replace(before, after)
    path.write_text(text, encoding="utf8")


def prepare(work, dependencies, engine, account_config=None, product_version=None):
    sys.path.insert(0, str(ROOT / "network/selfhost"))
    from client_config import check_phone_engine
    check_phone_engine(engine, account_config)
    product = read_product_version(product_version)
    build_number = expected_mobile_builds(product)["android"]
    work.mkdir(parents=True, exist_ok=False)
    extract(ROOT / "mobile/.verification/moonlight-android-v12.2-src.zip",
            "deecec113ec149f13c823022f89807b18495f30b141851d66fe8d3dc9a348d4f", work)
    app = work / "app"
    source = app / "src/main"
    core = source / "jni/moonlight-core/moonlight-common-c"
    for name, checksum, folder in DEPENDENCIES:
        extract(dependencies / name, checksum, core / folder)
    gradle = app / "build.gradle"
    replace(gradle, [
        ("compileSdk 37", "compileSdk 37\n    ndkPath providers.gradleProperty('directDeskNdk').get()"),
        ("minSdk 21", "minSdk 24\n        ndk { abiFilters 'arm64-v8a' }"),
        ('versionName "12.2"', f'versionName "{product["version"]}"'),
        ("versionCode = 315", f"versionCode = {build_number}"),
        ('applicationId "com.limelight"', 'applicationId "com.directdesk.remote"'),
        ('applicationIdSuffix ".unofficial"', ''),
        ('"Moonlight (Debug)"', '"DirectDesk"'),
        ('"Moonlight"', '"DirectDesk"'),
        ("    packaging {\n        resources {",
         "    packaging {\n"
         "        // This APK is distributed directly. Compress the native libraries for the download.\n"
         "        jniLibs { useLegacyPackaging = true }\n"
         "        resources {"),
    ])
    manifest = source / "AndroidManifest.xml"
    text = manifest.read_text(encoding="utf8")
    start = text.index('            android:name=".PcView"')
    end = text.index("        </activity>", start)
    pc = text[start:end]
    pc = re.sub(r"\s+<intent-filter>.*?</intent-filter>", "", pc, count=1, flags=re.S)
    pc = pc.replace('android:exported="true"', 'android:exported="false"')
    launcher = """        <activity android:name="com.directdesk.client.DirectDeskActivity"
            android:exported="true" android:configChanges="orientation|screenSize|smallestScreenSize|screenLayout|keyboardHidden">
            <intent-filter>
                <action android:name="android.intent.action.MAIN" />
                <category android:name="android.intent.category.LAUNCHER" />
            </intent-filter>
        </activity>
"""
    text = text[:start] + pc + "\n" + text[end:]
    end = text.index("        </activity>", start) + len("        </activity>\n")
    text = text[:end] + launcher + text[end:]
    text = text.replace('android:icon="@mipmap/ic_launcher"', 'android:icon="@drawable/directdesk_icon"')
    text = text.replace('android:allowBackup="true"', 'android:allowBackup="false"')
    for permission in ("ACCESS_NETWORK_STATE", "REQUEST_INSTALL_PACKAGES", "FOREGROUND_SERVICE",
                       "FOREGROUND_SERVICE_MEDIA_PROJECTION"):
        name = "android.permission." + permission
        if name not in text:
            text = text.replace("    <application", f'    <uses-permission android:name="{name}" />\n\n    <application', 1)
    provider = '''        <provider android:name="com.directdesk.client.UpdateFiles"
            android:authorities="${applicationId}.updates" android:exported="false"
            android:grantUriPermissions="true" />

        <service android:name="com.directdesk.client.PhoneScreenShare"
            android:exported="false" android:foregroundServiceType="mediaProjection" />

        <service android:name="com.directdesk.client.PhoneTouchService"
            android:label="DirectDesk 远程触控" android:exported="true"
            android:permission="android.permission.BIND_ACCESSIBILITY_SERVICE">
            <intent-filter>
                <action android:name="android.accessibilityservice.AccessibilityService" />
            </intent-filter>
            <meta-data android:name="android.accessibilityservice" android:resource="@xml/directdesk_phone_touch" />
        </service>

'''
    marker = "        <provider\n"
    if text.count(marker) != 1:
        raise ValueError("Unexpected Android content-provider declarations")
    text = text.replace(marker, provider + marker, 1)
    manifest.write_text(text, encoding="utf8")
    touch = source / "res/xml/directdesk_phone_touch.xml"
    touch.parent.mkdir(exist_ok=True)
    touch.write_text('''<?xml version="1.0" encoding="utf-8"?>
<accessibility-service xmlns:android="http://schemas.android.com/apk/res/android"
    android:accessibilityEventTypes="typeWindowStateChanged"
    android:accessibilityFeedbackType="feedbackGeneric"
    android:canPerformGestures="true"
    android:canRetrieveWindowContent="false" />
''', encoding="utf8")
    icon = source / "res/drawable-nodpi/directdesk_icon.png"
    icon.parent.mkdir(exist_ok=True)
    shutil.copyfile(ROOT / "mobile/harmony/branding/app_icon.png", icon)
    for folder in ("client", "network"):
        java = source / "java/com/directdesk" / folder
        java.mkdir(parents=True)
        for file in (ANDROID / folder).glob("*.java"):
            shutil.copyfile(file, java / file.name)
    if account_config is not None:
        deployment = source / "java/com/directdesk/client/AccountDeployment.java"
        replace(deployment, [
            ('"https://api.netbird.io"', json.dumps(account_config["managementURL"])),
            ('"https://login.netbird.io"', json.dumps(account_config["identityURL"])),
            ('PUBLISHABLE_KEY = "";', 'PUBLISHABLE_KEY = ' + json.dumps(account_config["publishableKey"]) + ';'),
        ])
    jni = source / "jniLibs/arm64-v8a"
    jni.mkdir(parents=True)
    shutil.copyfile(engine, jni / "libdirectdesk_phone.so")
    upstream = source / "java/com/limelight"
    add_account_stream(upstream)
    add_desktop_recovery(upstream, core)
    add_desktop_zoom(upstream)
    with (app / "proguard-rules.pro").open("a", encoding="utf8") as proguard:
        proguard.write("\n-keep class com.directdesk.network.PhoneNetwork { *; }\n")


def add_account_stream(upstream):
    replace(upstream / "utils/ServerHelper.java", [
        ("""        Intent intent = new Intent(parent, Game.class);
        intent.putExtra(Game.EXTRA_HOST,""",
         """        return createStartIntent(parent, app, computer, managerBinder.getUniqueId());
    }

    public static Intent createStartIntent(Activity parent, NvApp app, ComputerDetails computer, String clientId) {
        Intent intent = new Intent(parent, Game.class);
        intent.putExtra(Game.EXTRA_HOST,"""),
        ("intent.putExtra(Game.EXTRA_UNIQUEID, managerBinder.getUniqueId());",
         "intent.putExtra(Game.EXTRA_UNIQUEID, clientId);"),
    ])
    replace(upstream / "nvstream/NvConnection.java", [
        ("import android.content.Context;", "import android.content.Context;\nimport com.directdesk.network.PhoneNetwork;"),
        ("""                } else {
                    return quitAndLaunch(h, context);
                }""",
         """                } else {
                    if (PhoneNetwork.isLocalEndpoint(context.serverAddress.address)) {
                        context.connListener.displayMessage("电脑正在串流另一个应用，请稍后连接。");
                        return false;
                    }
                    return quitAndLaunch(h, context);
                }"""),
    ])
    replace(upstream / "nvstream/http/NvHTTP.java", [
        ("import okhttp3.OkHttpClient;", "import okhttp3.OkHttpClient;\nimport com.directdesk.network.PhoneNetwork;"),
        ("    private OkHttpClient httpClientLongConnectTimeout;", "    private final boolean accountRoute;\n    private OkHttpClient httpClientLongConnectTimeout;"),
        ("""            public void checkServerTrusted(X509Certificate[] certs, String authType) throws CertificateException {
                try {""",
         """            public void checkServerTrusted(X509Certificate[] certs, String authType) throws CertificateException {
                if (accountRoute && NvHTTP.this.serverCert != null) {
                    if (certs.length == 0 || !certs[0].equals(NvHTTP.this.serverCert)) {
                        throw new CertificateException("Certificate mismatch");
                    }
                    return;
                }
                try {"""),
        (".proxy(Proxy.NO_PROXY)", ".proxy(Proxy.NO_PROXY)\n                .followRedirects(!accountRoute)"),
        (".readTimeout(0, TimeUnit.MILLISECONDS)", ".readTimeout(accountRoute ? 90000 : 0, TimeUnit.MILLISECONDS)"),
        ('        return new HttpUrl.Builder().scheme("https").host(baseUrlHttp.host()).port(httpsPort).build();',
         '''        if (accountRoute && httpsPort != DEFAULT_HTTPS_PORT) {
            throw new IOException("Invalid desktop tunnel port");
        }
        return new HttpUrl.Builder().scheme("https").host(baseUrlHttp.host()).port(httpsPort).build();'''),
        ("        this.serverCert = serverCert;\n\n        initializeHttpState",
         "        accountRoute = PhoneNetwork.isLocalEndpoint(address.address);\n        this.serverCert = serverCert;\n\n        initializeHttpState"),
        ("if (e.getErrorCode() == 401) {\n                    // Cert validation", "if (!accountRoute && e.getErrorCode() == 401) {\n                    // Cert validation"),
        ('if (verbose && !path.equals("serverinfo")) {\n                LimeLog.info',
         'if (!accountRoute && verbose && !path.equals("serverinfo")) {\n                LimeLog.info'),
        ('if (verbose && !path.equals("serverinfo")) {\n                LimeLog.warning',
         'if (!accountRoute && verbose && !path.equals("serverinfo")) {\n                LimeLog.warning'),
    ])


def add_desktop_recovery(upstream, core):
    patches = ROOT / "engine-patches/session"
    for folder, name in ((core, "active-route-common.patch"), (core / "enet", "active-route-enet.patch")):
        cmd = ["git", "-C", str(folder), "apply"]
        patch = str(patches / name)
        subprocess.run([*cmd, "--check", patch], check=True)
        subprocess.run([*cmd, patch], check=True)
    replace(upstream / "binding/video/MediaCodecDecoderRenderer.java", [
        ("    public int getAverageEndToEndLatency() {",
         """    private volatile boolean directDeskVideoPresented;

    public boolean hasDirectDeskVideo() {
        return directDeskVideoPresented;
    }

    public int getAverageEndToEndLatency() {"""),
        ("\n                    activeWindowVideoStats.totalFramesRendered++;\n",
         "\n                    directDeskVideoPresented = true;\n                    activeWindowVideoStats.totalFramesRendered++;\n"),
        ("\n                                activeWindowVideoStats.totalFramesRendered++;\n",
         "\n                                directDeskVideoPresented = true;\n                                activeWindowVideoStats.totalFramesRendered++;\n"),
    ])
    replace(upstream / "Game.java", [
        ("import android.app.Activity;", """import android.app.Activity;
import com.directdesk.client.DesktopFileSend;
import com.directdesk.client.DesktopIncomingFiles;
import com.directdesk.client.DesktopRecovery;
import com.directdesk.client.DesktopStreamStatus;
import com.directdesk.network.PhoneNetwork;"""),
        ("        setContentView(R.layout.activity_game);",
         """        setContentView(R.layout.activity_game);
        if (PhoneNetwork.isLocalEndpoint(getIntent().getStringExtra(EXTRA_HOST))) {
            desktopFileSend = DesktopFileSend.from(this);
            String peer = getIntent().getStringExtra(DesktopIncomingFiles.EXTRA_PEER);
            if (peer != null && !peer.isEmpty()) {
                desktopIncomingFiles = new DesktopIncomingFiles(this, peer);
                desktopStreamStatus = new DesktopStreamStatus(this, peer);
            }
        }"""),
        ("""                connected = true;
                connecting = false;
                updatePipAutoEnter();""",
         """                connected = true;
                connecting = false;
                updatePipAutoEnter();
                if (desktopFileSend != null) {
                    desktopFileSend.afterFirstFrame(() -> connected,
                            () -> decoderRenderer != null && decoderRenderer.hasDirectDeskVideo());
                }
                if (desktopIncomingFiles != null) {
                    desktopIncomingFiles.start(() -> connected && decoderRenderer != null && decoderRenderer.hasDirectDeskVideo());
                    desktopStreamStatus.start(() -> connected && decoderRenderer != null && decoderRenderer.hasDirectDeskVideo());
                }"""),
        ("    private void stopConnection() {\n        if (connecting || connected) {",
         """    private DesktopFileSend desktopFileSend;
    private DesktopIncomingFiles desktopIncomingFiles;
    private DesktopStreamStatus desktopStreamStatus;

    private void stopConnection() { stopConnection(null); }

    private void stopConnection(Runnable completed) {
        if (desktopFileSend != null) desktopFileSend.stop();
        if (desktopIncomingFiles != null) desktopIncomingFiles.stop();
        if (desktopStreamStatus != null) desktopStreamStatus.stop();
        if (connecting || connected) {"""),
        ("""                    conn.stop();
                }
            }.start();
        }
    }

    @Override
    public void stageFailed""",
         """                    try {
                        conn.stop();
                    } finally {
                        if (completed != null) runOnUiThread(completed);
                    }
                }
            }.start();
        } else if (completed != null) {
            completed.run();
        }
    }

    @Override
    public void stageFailed"""),
        ("""    public void connectionTerminated(final int errorCode) {
        // Perform a connection test""",
         """    public void connectionTerminated(final int errorCode) {
        if (errorCode == DesktopRecovery.LOCAL_CONTROL_TIMEOUT &&
                PhoneNetwork.isLocalEndpoint(getIntent().getStringExtra(EXTRA_HOST)) &&
                getIntent().hasExtra(DesktopRecovery.EXTRA_TICKET)) {
            runOnUiThread(() -> finishDirectDeskTimeout(getIntent().getStringExtra(DesktopRecovery.EXTRA_TICKET)));
            return;
        }
        // Perform a connection test"""),
        ("""    @Override
    public void connectionStatusUpdate(final int connectionStatus) {""",
         """    private void finishDirectDeskTimeout(String ticket) {
        if (isFinishing() || displayedFailureDialog) return;
        displayedFailureDialog = true;
        boolean rendered = connected && decoderRenderer != null && decoderRenderer.hasDirectDeskVideo();
        getWindow().clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
        setInputGrabState(false);
        stopConnection(() -> {
            if (isFinishing()) return;
            if (DesktopRecovery.reportTimeout(ticket, rendered)) finish();
            else Dialog.displayDialog(Game.this, "连接已中断", "请返回设备列表重新连接。", true);
        });
    }

    @Override
    public void connectionStatusUpdate(final int connectionStatus) {"""),
    ])


def add_desktop_zoom(upstream):
    replace(upstream / "binding/input/touch/AbsoluteTouchContext.java", [
        ("    public void cancelTouch() {", "    public void cancelTouch() {\n        lastTouchUpTime = 0;"),
    ])
    replace(upstream / "Game.java", [
        ("import com.directdesk.client.DesktopStreamStatus;",
         "import com.directdesk.client.DesktopStreamStatus;\nimport com.directdesk.client.DesktopZoom;"),
        ("    private DesktopStreamStatus desktopStreamStatus;",
         "    private DesktopStreamStatus desktopStreamStatus;\n    private DesktopZoom desktopZoom;"),
        ("        appName = Game.this.getIntent().getStringExtra(EXTRA_APP_NAME);",
         """        appName = Game.this.getIntent().getStringExtra(EXTRA_APP_NAME);
        if (appName != null && appName.trim().matches("(?i)desktop|DirectDesk Desktop|桌面|远程桌面")) {
            desktopZoom = new DesktopZoom(streamView, backgroundTouchView, () -> {
                for (TouchContext touch : touchContextMap) if (touch != null) touch.cancelTouch();
            });
        }"""),
        ("""        return handleMotionEvent(view, event);
    }

    @Override
    public void stageStarting""",
         """        if (connected && desktopZoom != null && event.getToolType(0) == MotionEvent.TOOL_TYPE_FINGER) {
            if (desktopZoom.handle(view, event)) return true;
            if (!prefConfig.touchscreenTrackpad) {
                MotionEvent mapped = desktopZoom.mapBackgroundTouch(view, event);
                if (mapped != null) {
                    try {
                        return handleMotionEvent(streamView, mapped);
                    } finally {
                        mapped.recycle();
                    }
                }
            }
        }
        return handleMotionEvent(view, event);
    }

    @Override
    public void stageStarting"""),
    ])


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("work", type=Path)
    cli.add_argument("--archives", type=Path, required=True)
    cli.add_argument("--engine", type=Path, required=True)
    cli.add_argument("--account-config", type=Path, help="Public state/client.json from the deployment")
    cli.add_argument("--product-version", type=Path, help="Version JSON for a staged candidate")
    args = cli.parse_args()
    sys.path.insert(0, str(ROOT / "network/selfhost"))
    from client_config import load_client_config
    prepare(args.work.resolve(), args.archives.resolve(), args.engine.resolve(),
            load_client_config(args.account_config), product_version=args.product_version)
