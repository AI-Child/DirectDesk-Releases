package com.directdesk.client;

final class AccountDeployment {
    static final String MANAGEMENT = "https://api.netbird.io";
    static final String IDENTITY = "https://login.netbird.io";
    static final String PUBLISHABLE_KEY = "";

    private AccountDeployment() {}

    static boolean nativeLogin() {
        return !PUBLISHABLE_KEY.isEmpty();
    }
}
