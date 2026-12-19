package com.directdesk.client;

import android.app.Activity;
import android.app.AlertDialog;
import android.content.ClipData;
import android.content.ContentResolver;
import android.database.Cursor;
import android.net.Uri;
import android.os.Handler;
import android.os.Looper;
import android.os.ParcelFileDescriptor;
import android.os.SystemClock;
import android.provider.OpenableColumns;
import android.widget.Toast;
import com.directdesk.network.PhoneNetwork;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.function.BooleanSupplier;

/** Sends one user-selected document after the paired desktop has presented its first frame. */
public final class DesktopFileSend {
    public static final String EXTRA_FILE_PEER = "com.directdesk.remote.FilePeer";
    private final Activity activity;
    private final String peer;
    private final Uri uri;
    private final Handler main = new Handler(Looper.getMainLooper());
    private AlertDialog progress;
    private final AtomicBoolean stopped = new AtomicBoolean();
    private boolean started;

    public static DesktopFileSend from(Activity activity) {
        String peer = activity.getIntent().getStringExtra(EXTRA_FILE_PEER);
        ClipData clip = activity.getIntent().getClipData();
        if (peer == null || peer.isEmpty() || clip == null || clip.getItemCount() != 1) return null;
        Uri uri = clip.getItemAt(0).getUri();
        activity.getIntent().removeExtra(EXTRA_FILE_PEER);
        return uri == null || !"content".equals(uri.getScheme()) ? null : new DesktopFileSend(activity, peer, uri);
    }

    private DesktopFileSend(Activity activity, String peer, Uri uri) {
        this.activity = activity;
        this.peer = peer;
        this.uri = uri;
    }

    public void afterFirstFrame(BooleanSupplier connected, BooleanSupplier displayed) {
        if (started || stopped.get()) return;
        started = true;
        awaitVideo(connected, displayed, SystemClock.elapsedRealtime() + 10_000);
    }

    private void awaitVideo(BooleanSupplier connected, BooleanSupplier displayed, long until) {
        if (stopped.get() || activity.isFinishing()) return;
        if (connected.getAsBoolean() && displayed.getAsBoolean()) {
            progress = new AlertDialog.Builder(activity).setTitle("发送文件")
                    .setMessage("请在电脑上确认接收并选择保存位置。")
                    .setNegativeButton("取消", (dialog, which) -> stop()).setCancelable(false).show();
            progress.getButton(AlertDialog.BUTTON_NEGATIVE).setEnabled(false);
            new Thread(this::send, "DirectDeskFileSend").start();
            main.postDelayed(this::updateProgress, 500);
        } else if (SystemClock.elapsedRealtime() < until) {
            main.postDelayed(() -> awaitVideo(connected, displayed, until), 200);
        } else {
            Toast.makeText(activity, "电脑画面未就绪，请重新选择文件。", Toast.LENGTH_SHORT).show();
        }
    }

    private void send() {
        String message;
        try {
            ContentResolver resolver = activity.getContentResolver();
            String name;
            try (Cursor cursor = resolver.query(uri, new String[] {OpenableColumns.DISPLAY_NAME}, null, null, null)) {
                if (cursor == null || !cursor.moveToFirst()) throw new IOException();
                name = cursor.getString(0);
            }
            if (name == null || name.isEmpty()) throw new IOException();
            try (ParcelFileDescriptor file = resolver.openFileDescriptor(uri, "r")) {
                if (file == null) throw new IOException();
                if (stopped.get()) return;
                String result = PhoneNetwork.sendFile(peer, file.getFd(), name.getBytes(StandardCharsets.UTF_8));
                if (result == null) message = "无法发送所选文件，请检查文件名。";
                else if (result.startsWith("!")) message = result.substring(1);
                else message = "文件已保存到电脑。";
            }
        } catch (IOException | RuntimeException failure) {
            message = "无法读取所选文件，请选择保存在本机的文件。";
        }
        String result = message;
        main.post(() -> {
            if (!activity.isFinishing() && stopped.compareAndSet(false, true)) {
                dismissProgress();
                Toast.makeText(activity, result, Toast.LENGTH_LONG).show();
            }
        });
    }

    private void updateProgress() {
        if (stopped.get() || progress == null) return;
        String state = PhoneNetwork.fileStatus(peer);
        if (state != null && !state.isEmpty()) {
            progress.getButton(AlertDialog.BUTTON_NEGATIVE).setEnabled(true);
            String[] values = state.split("/");
            long done = Long.parseLong(values[0]);
            long size = Long.parseLong(values[1]);
            if (size > 0 && done > 0) {
                progress.setMessage(done >= size ? "正在校验文件…" : "已发送 " + (int) (100.0 * done / size) + "%");
            }
        }
        main.postDelayed(this::updateProgress, 500);
    }

    public void stop() {
        if (!stopped.compareAndSet(false, true)) return;
        PhoneNetwork.cancelFile(peer);
        main.post(this::dismissProgress);
    }

    private void dismissProgress() {
        main.removeCallbacksAndMessages(null);
        if (progress != null) progress.dismiss();
    }
}
