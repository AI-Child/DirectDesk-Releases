package com.directdesk.client;

final class AndroidDesktopZoomTest {
    private static void check(float expected, float actual) {
        if (Math.abs(expected - actual) > 0.001f) throw new AssertionError(expected + " != " + actual);
    }

    public static void main(String[] args) {
        check(-180, DesktopZoom.axis(180, 180, 0, 1, 2, 360, 360));
        check(-156, DesktopZoom.axis(204, 180, -180, 2, 2, 360, 360));
        check(-360, DesktopZoom.axis(-600, 204, -156, 2, 2, 360, 360));
        check(0, DesktopZoom.axis(900, 204, -156, 2, 2, 360, 360));
        check(198, DesktopZoom.axis(430, 400, 299, 1, 2, 202, 800));
        check(-35, DesktopZoom.axis(470, 400, -105, 5, 5, 202, 800));
        check(-210, DesktopZoom.axis(-400, 470, -35, 5, 5, 202, 800));
        check(299, DesktopZoom.axis(400, 400, 198, 2, 1, 202, 800));
        System.out.println("PASS Android zoom anchoring, pan, bounds, and letterboxing");
    }
}
