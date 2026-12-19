package com.directdesk.client;

import java.util.UUID;

/** One in-process recovery request per authenticated desktop viewer. */
public final class DesktopRecovery {
    public static final String EXTRA_TICKET = "com.directdesk.remote.DesktopRecovery";
    public static final int LOCAL_CONTROL_TIMEOUT = -105;

    private static String ticket;
    private static boolean timedOut;

    private DesktopRecovery() {}

    static synchronized String arm() {
        ticket = UUID.randomUUID().toString();
        timedOut = false;
        return ticket;
    }

    public static synchronized boolean reportTimeout(String value, boolean rendered) {
        if (ticket == null || !ticket.equals(value) || !rendered || timedOut) return false;
        timedOut = true;
        return true;
    }

    static synchronized boolean consume(String value) {
        if (ticket == null || !ticket.equals(value)) return false;
        boolean resume = timedOut;
        ticket = null;
        timedOut = false;
        return resume;
    }
}
