package com.directdesk.client;

import android.graphics.Matrix;
import android.view.MotionEvent;
import android.view.View;

/** Applies phone-side zoom without resizing or replacing the video surface. */
public final class DesktopZoom {
    private final View video;
    private final View viewport;
    private final Runnable cancelRemoteTouch;
    private boolean ownsGesture;
    private boolean keyboardGesture;
    private boolean remoteGesture;
    private boolean waitForDown;
    private float distance;
    private float focusX;
    private float focusY;

    public DesktopZoom(View video, View viewport, Runnable cancelRemoteTouch) {
        this.video = video;
        this.viewport = viewport;
        this.cancelRemoteTouch = cancelRemoteTouch;
        video.setPivotX(0);
        video.setPivotY(0);
        View.OnLayoutChangeListener resize = (view, left, top, right, bottom, oldLeft, oldTop, oldRight, oldBottom) -> {
            if (left != oldLeft || top != oldTop || right != oldRight || bottom != oldBottom) {
                if (remoteGesture) this.cancelRemoteTouch.run();
                waitForDown |= remoteGesture || ownsGesture || keyboardGesture;
                remoteGesture = ownsGesture = keyboardGesture = false;
                reset();
            }
        };
        video.addOnLayoutChangeListener(resize);
        viewport.addOnLayoutChangeListener(resize);
    }

    private void reset() {
        distance = 0;
        video.setScaleX(1);
        video.setScaleY(1);
        video.setTranslationX(0);
        video.setTranslationY(0);
    }

    public boolean handle(View source, MotionEvent event) {
        if (event.getToolType(0) != MotionEvent.TOOL_TYPE_FINGER) return false;
        int action = event.getActionMasked();
        if (action == MotionEvent.ACTION_DOWN) {
            ownsGesture = false;
            keyboardGesture = false;
            waitForDown = false;
            remoteGesture = true;
            distance = 0;
        }
        if (waitForDown) return true;
        if (action == MotionEvent.ACTION_POINTER_DOWN && event.getPointerCount() == 3) {
            keyboardGesture = true;
            remoteGesture = false;
        }
        if (keyboardGesture) {
            // Leave the existing three-finger keyboard gesture in charge until all fingers lift.
            if (action == MotionEvent.ACTION_UP || action == MotionEvent.ACTION_CANCEL) {
                keyboardGesture = false;
                ownsGesture = false;
            }
            return false;
        }
        if (event.getPointerCount() >= 2 && !ownsGesture && action == MotionEvent.ACTION_POINTER_DOWN) {
            cancelRemoteTouch.run();
            remoteGesture = false;
            ownsGesture = true;
        }
        if (action == MotionEvent.ACTION_UP || action == MotionEvent.ACTION_CANCEL) remoteGesture = false;
        if (!ownsGesture) return false;
        if (event.getPointerCount() == 2 && (action == MotionEvent.ACTION_MOVE || action == MotionEvent.ACTION_POINTER_DOWN)) {
            // MotionEvent arrives in the transformed view's local coordinates.
            // Convert back to the fixed parent before comparing successive points.
            float sourceScale = source == video ? video.getScaleX() : 1;
            float x = source.getX() + (event.getX(0) + event.getX(1)) * sourceScale / 2;
            float y = source.getY() + (event.getY(0) + event.getY(1)) * sourceScale / 2;
            float span = (float)Math.hypot(event.getX(0) - event.getX(1), event.getY(0) - event.getY(1)) * sourceScale;
            if (span > 1 && distance > 1 && action == MotionEvent.ACTION_MOVE) {
                float previous = video.getScaleX();
                float next = Math.max(1, Math.min(10, previous * span / distance));
                float left = axis(x, focusX, video.getX(), previous, next, video.getWidth(), viewport.getWidth());
                float top = axis(y, focusY, video.getY(), previous, next, video.getHeight(), viewport.getHeight());
                video.setScaleX(next);
                video.setScaleY(next);
                video.setTranslationX(next == 1 ? 0 : left - video.getLeft());
                video.setTranslationY(next == 1 ? 0 : top - video.getTop());
            }
            distance = span;
            focusX = x;
            focusY = y;
        } else {
            distance = 0;
        }
        if (action == MotionEvent.ACTION_UP || action == MotionEvent.ACTION_CANCEL) {
            ownsGesture = false;
            if (video.getScaleX() < 1.05f) reset();
        }
        return true;
    }

    // Hold the same point under the old midpoint while translating to the new one.
    static float axis(float currentFocus, float previousFocus, float origin, float oldScale,
                      float newScale, int videoSize, int viewportSize) {
        float content = videoSize * newScale;
        if (content <= viewportSize) return (viewportSize - content) / 2;
        float nextOrigin = currentFocus - (previousFocus - origin) * newScale / oldScale;
        return Math.max(viewportSize - content, Math.min(0, nextOrigin));
    }

    public MotionEvent mapBackgroundTouch(View source, MotionEvent event) {
        float scale = video.getScaleX();
        if (source == video || scale == 1) return null;
        MotionEvent local = MotionEvent.obtain(event);
        Matrix toVideo = new Matrix();
        toVideo.setTranslate((source.getX() - video.getX()) / scale, (source.getY() - video.getY()) / scale);
        toVideo.preScale(1 / scale, 1 / scale);
        local.transform(toVideo);
        return local;
    }
}
