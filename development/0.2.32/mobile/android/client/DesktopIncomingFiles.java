package com.directdesk.client;

import android.app.Activity;
import android.app.AlertDialog;
import android.os.Handler;
import android.os.Looper;
import android.widget.Toast;
import com.directdesk.network.PhoneNetwork;
import java.nio.charset.StandardCharsets;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.function.BooleanSupplier;
import org.json.JSONException;
import org.json.JSONObject;

/** A file offer only appears inside its authenticated desktop session. */
public final class DesktopIncomingFiles {
    public static final String EXTRA_PEER = "com.directdesk.remote.IncomingFilePeer";
    private static final ExecutorService FILES = Executors.newSingleThreadExecutor();
    private final Activity activity;
    private final String peer;
    private final Handler main = new Handler(Looper.getMainLooper());
    private boolean stopped, started;
    private String pending;
    private AlertDialog dialog;

    public DesktopIncomingFiles(Activity activity, String peer) {
        this.activity = activity;
        this.peer = peer;
    }

    public void start(BooleanSupplier desktopDisplayed) {
        if (started || stopped) return;
        started = true;
        schedule(desktopDisplayed);
    }

    private void schedule(BooleanSupplier desktopDisplayed) {
        if (stopped || activity.isFinishing()) return;
        main.postDelayed(() -> {
            if (stopped || activity.isFinishing()) return;
            if (!desktopDisplayed.getAsBoolean() || !activity.hasWindowFocus()) {
                schedule(desktopDisplayed);
                return;
            }
            FILES.execute(() -> {
                byte[] value = PhoneNetwork.pollIncomingFile(peer);
                main.post(() -> showOffer(value, desktopDisplayed));
            });
        }, 3500);
    }

    private void showOffer(byte[] value, BooleanSupplier desktopDisplayed) {
        if (value == null || value.length == 0) {
            schedule(desktopDisplayed);
            return;
        }
        try {
            JSONObject payload = new JSONObject(new String(value, StandardCharsets.UTF_8));
            String offer = payload.getString("id");
            if (stopped || activity.isFinishing() || !desktopDisplayed.getAsBoolean() || !activity.hasWindowFocus()) {
                FILES.execute(() -> PhoneNetwork.declineIncomingFile(peer, offer));
                schedule(desktopDisplayed);
                return;
            }
            pending = offer;
            dialog = new AlertDialog.Builder(activity).setTitle("接收电脑发送的文件")
                    .setMessage(payload.getString("name") + "\n" + payload.getLong("size") + " 字节")
                    .setNegativeButton("拒绝", (d, which) -> finishOffer(offer, false, desktopDisplayed))
                    .setPositiveButton("接收", (d, which) -> finishOffer(offer, true, desktopDisplayed))
                    .setOnCancelListener(d -> finishOffer(offer, false, desktopDisplayed)).show();
        } catch (JSONException invalid) {
            schedule(desktopDisplayed);
        }
    }

    private void finishOffer(String offer, boolean accept, BooleanSupplier desktopDisplayed) {
        if (!offer.equals(pending)) return;
        pending = null;
        dialog = null;
        final boolean allowed = accept && !stopped && desktopDisplayed.getAsBoolean();
        if (allowed) Toast.makeText(activity, "正在接收文件…", Toast.LENGTH_SHORT).show();
        FILES.execute(() -> {
            String message = null;
            if (allowed) {
                byte[] raw = PhoneNetwork.receiveIncomingFile(peer, offer);
                String result = raw == null ? "" : new String(raw, StandardCharsets.UTF_8);
                message = result.startsWith("!") ? result.substring(1) :
                        (result.isEmpty() ? "文件接收失败。" : "文件已收到，可在首页「已接收文件」另存。");
            } else {
                PhoneNetwork.declineIncomingFile(peer, offer);
            }
            String notice = message;
            main.post(() -> {
                if (!stopped && !activity.isFinishing() && notice != null) {
                    Toast.makeText(activity, notice, Toast.LENGTH_SHORT).show();
                }
                schedule(desktopDisplayed);
            });
        });
    }

    public void stop() {
        main.post(() -> {
            stopped = true;
            if (pending != null) {
                String offer = pending;
                pending = null;
                FILES.execute(() -> PhoneNetwork.declineIncomingFile(peer, offer));
            }
            if (dialog != null) {
                dialog.dismiss();
                dialog = null;
            }
        });
    }
}
