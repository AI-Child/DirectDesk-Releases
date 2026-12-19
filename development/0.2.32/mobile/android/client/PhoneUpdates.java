package com.directdesk.client;

import android.app.Activity;
import android.content.Intent;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.content.pm.Signature;
import android.net.ConnectivityManager;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.net.Uri;
import android.os.Build;
import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.provider.Settings;
import android.widget.Button;
import android.widget.Toast;
import com.limelight.BuildConfig;
import java.io.File;
import java.io.IOException;
import java.util.Arrays;
import java.util.HashSet;
import java.util.Objects;
import java.util.Set;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

final class PhoneUpdates {
    private static final long CHECK_INTERVAL_MS = 30 * 60 * 1000L;
    private static final long[] RETRY_DELAYS_MS = {2_000L, 8_000L, 30_000L};
    private final Activity activity;
    private final Button button;
    private final Button settings;
    private final ExecutorService worker = Executors.newSingleThreadExecutor();
    private final File cache;
    private final ConnectivityManager connectivity;
    private final Handler main = new Handler(Looper.getMainLooper());
    private final Runnable retry = this::runAutomaticStep;
    private final ConnectivityManager.NetworkCallback networkCallback = new ConnectivityManager.NetworkCallback() {
        @Override public void onAvailable(Network network) { scheduleNetworkCheck(); }
        @Override public void onLost(Network network) { scheduleNetworkCheck(); }
        @Override public void onCapabilitiesChanged(Network network, NetworkCapabilities capabilities) { scheduleNetworkCheck(); }
    };
    private volatile boolean foreground;
    private volatile boolean closed;
    private volatile Network automaticNetwork;
    private Network onlineNetwork;
    private long lastCheck = -1;
    private int retryAttempt;
    private boolean monitoring;
    private boolean networkChangedWhileWorking;
    private boolean working;
    private boolean requestingPermission;
    private AndroidRelease release;
    private File ready;

    PhoneUpdates(Activity activity, Button button, Button settings) {
        this.activity = activity;
        this.button = button;
        this.settings = settings;
        cache = new File(activity.getCacheDir(), "directdesk-updates");
        connectivity = activity.getSystemService(ConnectivityManager.class);
    }

    void foreground(boolean value) {
        foreground = value;
        if (!value) {
            stopMonitoring();
            return;
        }
        if (closed) return;
        if (connectivity != null && !monitoring) {
            try {
                connectivity.registerDefaultNetworkCallback(networkCallback);
                monitoring = true;
            } catch (RuntimeException ignored) {
                // Manual downloads and the foreground check remain available.
            }
        }
        refreshNetwork();
        if (requestingPermission) {
            requestingPermission = false;
            if (canInstall()) install();
            return;
        }
        if (working) networkChangedWhileWorking = true;
        else runAutomaticStep();
    }

    private void stopMonitoring() {
        resetRetry();
        if (monitoring) {
            connectivity.unregisterNetworkCallback(networkCallback);
            monitoring = false;
        }
        automaticNetwork = null;
        onlineNetwork = null;
        networkChangedWhileWorking = false;
    }

    private void scheduleNetworkCheck() {
        activity.runOnUiThread(() -> {
            if (!foreground || closed) return;
            Network oldOnline = onlineNetwork;
            Network oldAutomatic = automaticNetwork;
            refreshNetwork();
            if (Objects.equals(oldOnline, onlineNetwork) && Objects.equals(oldAutomatic, automaticNetwork)) return;
            resetRetry();
            if (onlineNetwork == null) return;
            if (working) networkChangedWhileWorking = true;
            else runAutomaticStep();
        });
    }

    private void refreshNetwork() {
        Network active = connectivity == null ? null : connectivity.getActiveNetwork();
        NetworkCapabilities capabilities = active == null ? null : connectivity.getNetworkCapabilities(active);
        boolean online = capabilities != null && capabilities.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED);
        onlineNetwork = online ? active : null;
        automaticNetwork = online && capabilities.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED) ? active : null;
    }

    private void runAutomaticStep() {
        if (!foreground || closed || working || onlineNetwork == null || requestingPermission) return;
        if (ready == null && (lastCheck < 0 || SystemClock.elapsedRealtime() - lastCheck >= CHECK_INTERVAL_MS)) {
            check(false);
        } else if (release != null && ready == null && automaticNetwork != null) {
            download(false);
        }
    }

    private void resetRetry() {
        main.removeCallbacks(retry);
        retryAttempt = 0;
    }

    private void retryAfterFailure(boolean manual, Exception error) {
        if (manual || !foreground || closed || onlineNetwork == null || retryAttempt >= RETRY_DELAYS_MS.length
                || !AndroidRelease.retryable(error)) return;
        main.removeCallbacks(retry);
        main.postDelayed(retry, RETRY_DELAYS_MS[retryAttempt++]);
    }

    void close() {
        closed = true;
        stopMonitoring();
        worker.shutdownNow();
    }

    void clicked() {
        if (closed || working) return;
        resetRetry();
        if (ready != null) install();
        else if (release != null) download(true);
        else check(true);
    }

    private void check(boolean manual) {
        lastCheck = SystemClock.elapsedRealtime();
        begin("正在检查更新…");
        worker.execute(() -> {
            try {
                AndroidRelease latest = AndroidRelease.latest(activity.getPackageName(), BuildConfig.VERSION_NAME, BuildConfig.VERSION_CODE);
                finish(() -> {
                    resetRetry();
                    release = latest;
                    if (latest == null) {
                        if (manual) message("当前暂无适用的新版本。");
                    } else if (foreground && automaticNetwork != null) {
                        download(false);
                    }
                });
            } catch (Exception error) {
                finish(() -> {
                    lastCheck = -1;
                    retryAfterFailure(manual, error);
                    if (manual) message("暂时无法检查更新，请稍后重试。");
                });
            }
        });
    }

    private void download(boolean manual) {
        AndroidRelease selected = release;
        Network startingNetwork = automaticNetwork;
        begin("正在下载 " + selected.version + "…");
        worker.execute(() -> {
            try {
                File apk = selected.download(cache, () -> foreground && !closed
                        && (manual || startingNetwork != null && startingNetwork.equals(automaticNetwork)));
                verifyArchive(apk, selected);
                finish(() -> { resetRetry(); ready = apk; });
            } catch (Exception error) {
                finish(() -> {
                    retryAfterFailure(manual, error);
                    if (manual && foreground) message(selected.hasPartial(cache) ? "下载暂时中断，已保留进度。" : "更新未能下载或校验，请重试。");
                });
            }
        });
    }

    private boolean canInstall() {
        return Build.VERSION.SDK_INT < 26 || activity.getPackageManager().canRequestPackageInstalls();
    }

    private void install() {
        if (ready == null || working || closed) return;
        File candidate = ready;
        AndroidRelease selected = release;
        begin("正在校验安装包…");
        worker.execute(() -> {
            try {
                if (!selected.matches(candidate)) throw new IOException("Update cache contents changed");
                verifyArchive(candidate, selected);
                finish(() -> {
                    if (!foreground) return;
                    try {
                        if (!canInstall()) {
                            activity.startActivity(new Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                                    Uri.parse("package:" + activity.getPackageName())));
                            requestingPermission = true;
                            return;
                        }
                        Uri uri = new Uri.Builder().scheme("content").authority(activity.getPackageName() + ".updates")
                                .appendPath(candidate.getName()).build();
                        Intent intent = new Intent(Intent.ACTION_VIEW).setDataAndType(uri, "application/vnd.android.package-archive");
                        activity.startActivity(intent.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION));
                    } catch (RuntimeException error) {
                        message("系统暂时无法打开安装界面。");
                    }
                });
            } catch (Exception error) {
                finish(() -> { ready = null; message("安装包校验失败，请重新下载。"); });
            }
        });
    }

    @SuppressWarnings("deprecation")
    private void verifyArchive(File apk, AndroidRelease selected) throws IOException, PackageManager.NameNotFoundException {
        PackageManager packages = activity.getPackageManager();
        int flags = Build.VERSION.SDK_INT >= 28 ? PackageManager.GET_SIGNING_CERTIFICATES : PackageManager.GET_SIGNATURES;
        PackageInfo installed = packages.getPackageInfo(activity.getPackageName(), flags);
        PackageInfo candidate = packages.getPackageArchiveInfo(apk.getAbsolutePath(), flags);
        if (candidate == null || !activity.getPackageName().equals(candidate.packageName)
                || !selected.version.equals(candidate.versionName) || versionCode(candidate) != selected.build
                || versionCode(candidate) <= versionCode(installed)) throw new IOException("Incompatible update");
        Set<Signature> original = signers(installed), incoming = signers(candidate);
        if (original.isEmpty() || !original.equals(incoming)) throw new IOException("Unrecognized signing certificate");
    }

    @SuppressWarnings("deprecation")
    private static long versionCode(PackageInfo info) {
        return Build.VERSION.SDK_INT >= 28 ? info.getLongVersionCode() : info.versionCode;
    }

    @SuppressWarnings("deprecation")
    private static Set<Signature> signers(PackageInfo info) {
        Signature[] entries = Build.VERSION.SDK_INT >= 28
                ? info.signingInfo == null ? null : info.signingInfo.getApkContentsSigners()
                : info.signatures;
        return entries == null ? new HashSet<>() : new HashSet<>(Arrays.asList(entries));
    }

    private void begin(String label) {
        working = true;
        button.setEnabled(false);
        button.setText(label);
    }

    private void finish(Runnable result) {
        activity.runOnUiThread(() -> {
            if (closed) return;
            working = false;
            result.run();
            if (!working && networkChangedWhileWorking) {
                networkChangedWhileWorking = false;
                runAutomaticStep();
            }
            settings.setText(release == null ? "设置" : "设置 · 有更新");
            if (!working) {
                button.setEnabled(true);
                button.setText(ready != null ? "安装 " + release.version : release != null ?
                        (release.hasPartial(cache) ? "继续下载 " : "下载 ") + release.version : "检查更新");
            }
        });
    }

    private void message(String text) {
        Toast.makeText(activity, text, Toast.LENGTH_SHORT).show();
    }
}
