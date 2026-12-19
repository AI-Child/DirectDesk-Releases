package com.directdesk.client;

import android.app.Activity;
import android.graphics.Color;
import android.graphics.drawable.GradientDrawable;
import android.os.Build;
import android.os.Handler;
import android.os.Looper;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.widget.FrameLayout;
import android.widget.TextView;
import com.directdesk.network.PhoneNetwork;
import com.limelight.nvstream.jni.MoonBridge;
import java.util.concurrent.CompletableFuture;
import java.util.function.BooleanSupplier;
import org.json.JSONException;
import org.json.JSONObject;

/** Small, passive status for the account desktop's active network path. */
public final class DesktopStreamStatus {
    private final Activity activity;
    private final String peer;
    private final Handler main = new Handler(Looper.getMainLooper());
    private final TextView label;
    private long generation;
    private final Runnable poll = this::refresh;
    private BooleanSupplier displayed;

    public DesktopStreamStatus(Activity activity, String peer) {
        this.activity = activity;
        this.peer = peer;
        label = new TextView(activity);
        label.setTextSize(10);
        label.setTextColor(Color.WHITE);
        label.setPadding(dp(6), dp(3), dp(6), dp(3));
        label.setClickable(false);
        label.setFocusable(false);
        GradientDrawable background = new GradientDrawable();
        background.setColor(0xCC243747);
        background.setCornerRadius(dp(8));
        label.setBackground(background);
        label.setVisibility(View.GONE);
    }

    public void start(BooleanSupplier displayed) {
        if (this.displayed != null) return;
        this.displayed = displayed;
        FrameLayout.LayoutParams params = new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT,
                Gravity.TOP | Gravity.END);
        params.topMargin = dp(12);
        params.setMarginEnd(dp(16));
        activity.addContentView(label, params);
        refresh();
    }

    public void stop() {
        generation++;
        displayed = null;
        main.removeCallbacks(poll);
        label.setVisibility(View.GONE);
        if (label.getParent() instanceof ViewGroup) {
            ((ViewGroup) label.getParent()).removeView(label);
        }
    }

    private boolean visible() {
        return displayed != null && displayed.getAsBoolean() && !activity.isFinishing()
                && (Build.VERSION.SDK_INT < 26 || !activity.isInPictureInPictureMode());
    }

    private void refresh() {
        if (!visible()) {
            label.setVisibility(View.GONE);
            if (displayed != null && !activity.isFinishing()) main.postDelayed(poll, 1000);
            return;
        }
        long request = generation;
        CompletableFuture.supplyAsync(() -> {
            int estimated = (int) (MoonBridge.getEstimatedRttInfo() >> 32);
            int latency = estimated > 0 && estimated <= 60_000 ? estimated : 0;
            return statusText(PhoneNetwork.streamPath(peer, latency));
        })
                .whenComplete((status, error) -> main.post(() -> {
                    if (request != generation) return;
                    if (visible()) label.setText(error == null ? status : "线路检测中");
                    label.setVisibility(visible() ? View.VISIBLE : View.GONE);
                    main.postDelayed(poll, 1000);
                }));
    }

    static String statusText(String payload) {
        String name = "线路检测中";
        int latency = 0;
        if (payload != null) {
            try {
                JSONObject data = new JSONObject(payload);
                String route = data.optString("route");
                if ("direct".equals(route)) name = "直连";
                if ("relay".equals(route)) name = "中继";
                if ("direct".equals(route) || "relay".equals(route)) latency = data.optInt("ms");
            } catch (JSONException ignored) {}
        }
        return latency > 0 ? name + " · " + latency + " ms" : name;
    }

    private int dp(int value) {
        return Math.round(value * activity.getResources().getDisplayMetrics().density);
    }
}
