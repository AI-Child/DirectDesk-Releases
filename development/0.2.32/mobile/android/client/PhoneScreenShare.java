package com.directdesk.client;

import android.app.Activity;
import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.hardware.display.DisplayManager;
import android.hardware.display.VirtualDisplay;
import android.media.MediaCodec;
import android.media.MediaCodecInfo;
import android.media.MediaFormat;
import android.media.projection.MediaProjection;
import android.media.projection.MediaProjectionManager;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.IBinder;
import android.os.Looper;
import android.util.DisplayMetrics;
import android.view.Display;
import android.view.Surface;
import com.directdesk.network.PhoneNetwork;
import java.io.IOException;
import java.nio.ByteBuffer;

/** Sends one system-approved capture through the existing account network. */
public final class PhoneScreenShare extends Service {
    static final String EXTRA_CONSENT = "consent";
    static final String EXTRA_PERMIT = "screenPermit";
    static final String EXTRA_VIEWER = "screenViewer";
    static final String EXTRA_TOUCH = "screenTouchAllowed";
    static final String STOP = "com.directdesk.client.STOP_SCREEN_SHARE";
    private static final String CHANNEL = "directdesk_screen_share";
    private static final int NOTICE = 87;
    private static volatile boolean running;

    private volatile long permit;
    private volatile boolean cancelled;
    private volatile boolean touchEnabled;
    private final Handler touchHandler = new Handler(Looper.getMainLooper());
    private int touchWidth, touchHeight, touchRotation;
    private HandlerThread captureThread;
    private Handler capture;
    // Projection callbacks and encoder resources all belong to captureThread.
    private MediaProjection projection;
    private MediaCodec encoder;
    private Surface surface;
    private VirtualDisplay display;
    private boolean started;
    private boolean configSent;

    static boolean active() { return running; }

    @Override public IBinder onBind(Intent intent) { return null; }

    @SuppressWarnings("deprecation")
    @Override public int onStartCommand(Intent intent, int flags, int startId) {
        if (intent == null || STOP.equals(intent.getAction())) {
            cancelShare();
            return START_NOT_STICKY;
        }
        if (running) return START_NOT_STICKY;
        permit = intent.getLongExtra(EXTRA_PERMIT, 0);
        Intent consent = intent.getParcelableExtra(EXTRA_CONSENT);
        if (permit == 0 || consent == null) {
            cancelShare();
            return START_NOT_STICKY;
        }
        try {
            boolean touchRequested = intent.getBooleanExtra(EXTRA_TOUCH, false) && PhoneTouchService.available();
            Notification notice = notification(intent.getStringExtra(EXTRA_VIEWER), touchRequested);
            if (Build.VERSION.SDK_INT >= 29) startForeground(NOTICE, notice, ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION);
            else startForeground(NOTICE, notice);
        } catch (RuntimeException failure) {
            cancelShare();
            return START_NOT_STICKY;
        }
        running = true;
        captureThread = new HandlerThread("DirectDeskScreenEncoder");
        captureThread.start();
        capture = new Handler(captureThread.getLooper());
        boolean touchRequested = intent.getBooleanExtra(EXTRA_TOUCH, false);
        capture.post(() -> startCapture(consent, touchRequested));
        return START_NOT_STICKY;
    }

    @SuppressWarnings("deprecation")
    private void startCapture(Intent consent, boolean touchRequested) {
        if (cancelled) return;
        try {
            projection = getSystemService(MediaProjectionManager.class).getMediaProjection(Activity.RESULT_OK, consent);
            if (projection == null) throw new IOException("Missing system projection");
            projection.registerCallback(projectionCallback, capture);
            Display panel = getSystemService(DisplayManager.class).getDisplay(Display.DEFAULT_DISPLAY);
            if (panel == null) throw new IOException("Missing primary display");
            DisplayMetrics metrics = new DisplayMetrics();
            panel.getRealMetrics(metrics);
            touchWidth = metrics.widthPixels;
            touchHeight = metrics.heightPixels;
            touchRotation = panel.getRotation();
            encoder = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_VIDEO_AVC);
            MediaCodecInfo.VideoCapabilities video = encoder.getCodecInfo()
                    .getCapabilitiesForType(MediaFormat.MIMETYPE_VIDEO_AVC).getVideoCapabilities();
            float scale = Math.min(1f, Math.min(1280f / Math.max(metrics.widthPixels, metrics.heightPixels),
                    720f / Math.min(metrics.widthPixels, metrics.heightPixels)));
            int width = alignedSize(metrics.widthPixels, scale, video.getWidthAlignment());
            int height = alignedSize(metrics.heightPixels, scale, video.getHeightAlignment());
            MediaFormat format = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, width, height);
            format.setInteger(MediaFormat.KEY_COLOR_FORMAT, MediaCodecInfo.CodecCapabilities.COLOR_FormatSurface);
            format.setInteger(MediaFormat.KEY_BIT_RATE, 3_000_000);
            format.setInteger(MediaFormat.KEY_FRAME_RATE, 30);
            format.setInteger(MediaFormat.KEY_I_FRAME_INTERVAL, 1);
            encoder.setCallback(videoCallback, capture);
            encoder.configure(format, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE);
            surface = encoder.createInputSurface();
            encoder.start();
            started = true;
            display = projection.createVirtualDisplay("DirectDesk Screen Share", width, height,
                    Math.max(1, Math.round(metrics.densityDpi * scale)), DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
                    surface, null, capture);
            touchEnabled = display != null && touchRequested && PhoneTouchService.available() &&
                    PhoneTouchService.unlockedAndInteractive(this, panel) && PhoneNetwork.enableScreenTouch(permit);
            if (display == null || cancelled || !PhoneNetwork.approveScreenShare(permit)) {
                throw new IOException("Unable to start approved share");
            }
            capture.post(checkConnection);
            if (touchEnabled) touchHandler.post(pollTouch);
        } catch (IOException | RuntimeException failure) {
            cancelShare();
        }
    }

    private static int alignedSize(int pixels, float scale, int alignment) {
        return Math.max(1, (int) (pixels * scale) / alignment) * alignment;
    }

    private final MediaProjection.Callback projectionCallback = new MediaProjection.Callback() {
        @Override public void onStop() { cancelShare(); }
        @Override public void onCapturedContentResize(int width, int height) {
            if (width != touchWidth || height != touchHeight) touchEnabled = false;
        }
    };

    private final Runnable pollTouch = new Runnable() {
        @Override public void run() {
            if (cancelled || !touchEnabled || !PhoneTouchService.available()) return;
            int[] gesture = PhoneNetwork.takeScreenGesture(permit);
            if (!cancelled && gesture != null) PhoneTouchService.dispatch(gesture, touchWidth, touchHeight, touchRotation);
            touchHandler.postDelayed(this, 16);
        }
    };

    private final Runnable checkConnection = new Runnable() {
        private final ScreenSync sync = new ScreenSync();

        @Override public void run() {
            if (cancelled) return;
            int state = PhoneNetwork.screenShareStatus(permit);
            if (state >= 4) { cancelShare(); return; }
            boolean live = state == 3 && started && encoder != null;
            long missingAt = live ? PhoneNetwork.screenSyncDemand(permit) : -1;
            if (sync.request(missingAt, android.os.SystemClock.elapsedRealtime()) && !cancelled) {
                Bundle parameters = new Bundle();
                parameters.putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0);
                try { encoder.setParameters(parameters); }
                catch (RuntimeException unsupported) {
                    // The periodic keyframes remain enabled on older devices.
                }
            }
            if (!cancelled) capture.postDelayed(this, 100);
        }
    };

    private final MediaCodec.Callback videoCallback = new MediaCodec.Callback() {
        @Override public void onInputBufferAvailable(MediaCodec codec, int index) {}
        @Override public void onError(MediaCodec codec, MediaCodec.CodecException failure) { cancelShare(); }

        @Override public void onOutputFormatChanged(MediaCodec codec, MediaFormat format) {
            if (cancelled) return;
            ByteBuffer sps = format.getByteBuffer("csd-0"), pps = format.getByteBuffer("csd-1");
            if (sps == null || pps == null) return;
            int size = sps.remaining() + pps.remaining();
            if (size <= 0 || size > 64 * 1024) { cancelShare(); return; }
            ByteBuffer combined = ByteBuffer.allocateDirect(size);
            combined.put(sps.duplicate()).put(pps.duplicate());
            configSent = PhoneNetwork.sendScreenFrame(permit, combined, 0, size, true, false);
            if (!configSent) cancelShare();
        }

        @Override public void onOutputBufferAvailable(MediaCodec codec, int index, MediaCodec.BufferInfo info) {
            if (encoder != codec) return;
            try {
                if (!cancelled && info.size > 0) {
                    boolean config = (info.flags & MediaCodec.BUFFER_FLAG_CODEC_CONFIG) != 0;
                    boolean keyframe = (info.flags & MediaCodec.BUFFER_FLAG_KEY_FRAME) != 0;
                    if (!config || !configSent) {
                        ByteBuffer bytes = codec.getOutputBuffer(index);
                        if (!PhoneNetwork.sendScreenFrame(permit, bytes, info.offset, info.size, config, keyframe)) cancelShare();
                        else if (config) configSent = true;
                    }
                }
                if ((info.flags & MediaCodec.BUFFER_FLAG_END_OF_STREAM) != 0) cancelShare();
            } catch (IllegalStateException ended) {
                cancelShare();
            } finally {
                try { codec.releaseOutputBuffer(index, false); } catch (IllegalStateException ended) { cancelShare(); }
            }
        }
    };

    private void cancelShare() {
        cancelled = true;
        touchHandler.removeCallbacks(pollTouch);
        PhoneNetwork.stopScreenShare(permit);
        stopSelf();
    }

    @Override public void onDestroy() {
        cancelled = true;
        touchHandler.removeCallbacks(pollTouch);
        PhoneNetwork.stopScreenShare(permit);
        if (capture != null) {
            capture.removeCallbacks(checkConnection);
            capture.post(() -> {
                try { releaseCapture(); }
                finally { running = false; captureThread.quitSafely(); }
            });
        } else {
            running = false;
        }
        stopForeground(STOP_FOREGROUND_REMOVE);
        super.onDestroy();
    }

    private void releaseCapture() {
        try {
            if (display != null) display.release();
            if (projection != null) {
                projection.unregisterCallback(projectionCallback);
                projection.stop();
            }
        } finally {
            try {
                if (encoder != null) {
                    MediaCodec closing = encoder;
                    encoder = null;
                    try { if (started) closing.stop(); }
                    catch (IllegalStateException ignored) {}
                    finally { closing.release(); }
                }
            } finally {
                if (surface != null) surface.release();
            }
        }
    }

    private Notification notification(String viewer, boolean touchRequested) {
        NotificationManager manager = getSystemService(NotificationManager.class);
        Notification.Builder notice;
        if (Build.VERSION.SDK_INT >= 26) {
            manager.createNotificationChannel(new NotificationChannel(CHANNEL, "DirectDesk 屏幕共享", NotificationManager.IMPORTANCE_LOW));
            notice = new Notification.Builder(this, CHANNEL);
        } else {
            notice = new Notification.Builder(this);
        }
        Intent stop = new Intent(this, PhoneScreenShare.class).setAction(STOP);
        PendingIntent action = PendingIntent.getService(this, NOTICE, stop, PendingIntent.FLAG_IMMUTABLE);
        return notice.setSmallIcon(android.R.drawable.ic_menu_view).setContentTitle("DirectDesk 正在共享手机画面")
                .setContentText(viewer == null ? "可随时停止共享" :
                        (touchRequested ? "允许触控的电脑：" : "接收电脑：") + viewer)
                .setOngoing(true).addAction(new Notification.Action.Builder(null, "停止共享", action).build()).build();
    }
}
