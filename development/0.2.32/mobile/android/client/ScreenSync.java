package com.directdesk.client;

// Owned by the capture handler. Match the native HarmonyOS encoder policy.
final class ScreenSync {
    private long lastPicture = -1;
    private long requestedAt;

    boolean request(long missingAt, long nowMs) {
        if (missingAt < 0) {
            lastPicture = -1;
            return false;
        }
        if (lastPicture == missingAt || (lastPicture >= 0 && nowMs - requestedAt < 1000)) return false;
        lastPicture = missingAt;
        requestedAt = nowMs;
        return true;
    }
}
