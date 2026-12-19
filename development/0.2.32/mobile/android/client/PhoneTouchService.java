package com.directdesk.client;

import android.accessibilityservice.AccessibilityService;
import android.accessibilityservice.GestureDescription;
import android.app.KeyguardManager;
import android.content.Context;
import android.content.Intent;
import android.graphics.Path;
import android.graphics.Point;
import android.hardware.display.DisplayManager;
import android.os.PowerManager;
import android.view.Display;
import android.view.accessibility.AccessibilityEvent;

/** Performs only live, explicitly authorized touch gestures. */
public final class PhoneTouchService extends AccessibilityService {
    private static volatile PhoneTouchService connected;
    private boolean dispatching;

    static boolean available() { return connected != null; }

    @Override protected void onServiceConnected() { connected = this; }

    @Override public boolean onUnbind(Intent intent) {
        if (connected == this) connected = null;
        return super.onUnbind(intent);
    }

    @Override public void onDestroy() {
        if (connected == this) connected = null;
        super.onDestroy();
    }

    @Override public void onAccessibilityEvent(AccessibilityEvent event) {}
    @Override public void onInterrupt() {}

    static boolean unlockedAndInteractive(Context context, Display panel) {
        PowerManager power = context.getSystemService(PowerManager.class);
        KeyguardManager keyguard = context.getSystemService(KeyguardManager.class);
        return power != null && keyguard != null && panel != null && panel.getState() == Display.STATE_ON &&
                power.isInteractive() && !keyguard.isKeyguardLocked();
    }

    @SuppressWarnings("deprecation")
    static void dispatch(int[] gesture, int width, int height, int rotation) {
        PhoneTouchService service = connected;
        if (service == null || service.dispatching || gesture == null || gesture.length != 5 || width < 2 || height < 2) return;
        DisplayManager displays = service.getSystemService(DisplayManager.class);
        Display panel = displays == null ? null : displays.getDisplay(Display.DEFAULT_DISPLAY);
        if (!unlockedAndInteractive(service, panel) || panel.getRotation() != rotation) return;
        Point size = new Point();
        panel.getRealSize(size);
        if (size.x != width || size.y != height) return;
        for (int i = 0; i < 4; i++) {
            if (gesture[i] < 0 || gesture[i] > 10000) return;
        }
        if (gesture[4] < 40 || gesture[4] > 800) return;

        float startX = (width - 1) * (gesture[0] / 10000f), startY = (height - 1) * (gesture[1] / 10000f);
        float endX = (width - 1) * (gesture[2] / 10000f), endY = (height - 1) * (gesture[3] / 10000f);
        Path path = new Path();
        path.moveTo(startX, startY);
        if (startX != endX || startY != endY) path.lineTo(endX, endY);
        GestureDescription description = new GestureDescription.Builder()
                .addStroke(new GestureDescription.StrokeDescription(path, 0, gesture[4])).build();
        service.dispatching = service.dispatchGesture(description, new GestureResultCallback() {
            @Override public void onCompleted(GestureDescription completed) { service.dispatching = false; }
            @Override public void onCancelled(GestureDescription cancelled) { service.dispatching = false; }
        }, null);
    }
}
