package com.directdesk.network;

import java.nio.ByteBuffer;

/**
 * Blocking bridge for the phone's account-scoped network engine.
 * Use an application worker thread. A successful open returns only a local forwarding endpoint.
 */
public final class PhoneNetwork {
    static {
        System.loadLibrary("directdesk_phone");
    }

    private PhoneNetwork() {}

    public static native String start(String privateDirectory, String accessToken, long expiresAtEpochMillis);
    public static native String open(String peerId);
    public static native String paths();
    public static native String streamPath(String peerId, int playerRtt);
    public static native void stop();
    public static native String sendFile(String peerId, int fd, byte[] utf8Name);
    public static native String fileStatus(String peerId);
    public static native void cancelFile(String peerId);
    public static native byte[] pollIncomingFile(String peerId);
    public static native byte[] receiveIncomingFile(String peerId, String offerId);
    public static native void declineIncomingFile(String peerId, String offerId);
    public static native String screenShareInvitation(String peerId);
    public static native long prepareScreenShare(String peerId, String invitation);
    public static native boolean approveScreenShare(long permit);
    public static native boolean enableScreenTouch(long permit);
    public static native int[] takeScreenGesture(long permit);
    public static native boolean sendScreenFrame(long permit, ByteBuffer bytes, int offset, int size,
                                                boolean config, boolean keyframe);
    public static native int screenShareStatus(long permit);
    // Encoded picture count, or -1 when this transport needs no sync frame.
    public static native long screenSyncDemand(long permit);
    public static native void stopScreenShare(long permit);

    public static boolean isLocalEndpoint(String address) {
        if (address == null || !address.matches("127\\.(12[89]|1[3-8][0-9]|19[01])\\.[0-9]{1,3}\\.[0-9]{1,3}")) {
            return false;
        }
        String[] pieces = address.split("\\.");
        return Integer.parseInt(pieces[2]) <= 255 && Integer.parseInt(pieces[3]) <= 255;
    }
}
