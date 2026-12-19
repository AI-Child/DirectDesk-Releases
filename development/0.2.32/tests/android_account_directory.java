package com.directdesk.client;

import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.URL;
import java.net.URLStreamHandler;
import java.nio.charset.StandardCharsets;
import java.security.cert.Certificate;
import java.util.ArrayDeque;
import java.util.List;
import java.util.Queue;
import javax.net.ssl.HttpsURLConnection;
import org.json.JSONArray;

class AndroidAccountDirectoryTest {
    private record Reply(String host, String path, String authorization, String formPart, int code, String body) {}
    private static final Queue<Reply> replies = new ArrayDeque<>();

    public static void main(String[] args) throws Exception {
        require(AccountDirectory.renewalRetryDelay(22000, 16500) == 1833);
        require(AccountDirectory.renewalRetryDelay(22000, 21500) == 1000);
        require(AccountDirectory.renewalRetryDelay(22000, 22000) == 15000);
        require(AccountDirectory.renewalRetryDelay(60001, 15000) == 15000);
        URL.setURLStreamHandlerFactory(protocol -> {
            if (!"https".equals(protocol)) return null;
            return new URLStreamHandler() {
                @Override protected HttpsURLConnection openConnection(URL url) {
                    return stub(url, replies.remove());
                }
            };
        });
        AccountDirectory directory = new AccountDirectory();
        if (AccountDeployment.nativeLogin()) {
            assertNative(directory);
            return;
        }
        String provider = "https://login.netbird.io";
        String code = "TEST-ONLY";
        String challenge = """
                {"device_code":"sample-challenge","user_code":"TEST-ONLY","expires_in":90,"interval":3,
                 "verification_uri":"https://login.netbird.io/activate",
                 "verification_uri_complete":"https://login.netbird.io/activate?user_code=TEST-ONLY"}
                """;
        replies.add(new Reply("login.netbird.io", "/oauth/device/code", null, "offline_access", 200,
                challenge.replace(provider + "/activate?user_code=", "https://unverified.invalid/?")));
        reject(IOException.class, directory::begin);
        replies.add(new Reply("login.netbird.io", "/oauth/device/code", null, "offline_access", 200, challenge));
        AccountDirectory.DeviceLogin grant = directory.begin();
        require(grant.browserUrl.equals(provider + "/activate?user_code=" + code));
        replies.add(new Reply("login.netbird.io", "/oauth/token", null, "device_code=sample-challenge", 400,
                "{\"error\":\"authorization_pending\"}"));
        require(directory.poll(grant) == null);
        replies.add(new Reply("login.netbird.io", "/oauth/token", null, "device_code=sample-challenge", 429, ""));
        require(directory.poll(grant) == null && grant.interval == 8);
        replies.add(new Reply("login.netbird.io", "/oauth/token", null, "device_code=sample-challenge", 200,
                "{\"token_type\":\"Bearer\",\"access_token\":\"test-access\",\"refresh_token\":\"refresh-a\",\"expires_in\":180}"));
        AccountDirectory.Session legacy = directory.poll(grant);
        require(legacy.owner.isEmpty() && !legacy.ownerPending);
        replies.add(new Reply("api.netbird.io", "/api/users/current", "Bearer test-access", null, 200, "{\"id\":\"owner\"}"));
        AccountDirectory.Session original = directory.confirm(legacy);
        require(original.refresh.equals("refresh-a"));
        require(original.receivedAt == legacy.receivedAt && original.expiresAt - original.renewalAt() == 45000);
        replies.add(new Reply("api.netbird.io", "/api/users/current", "Bearer test-access", null, 401, ""));
        reject(AccountDirectory.AccessRejected.class, () -> directory.devices(original));
        replies.add(new Reply("login.netbird.io", "/oauth/token", null, "refresh_token=refresh-a", 200,
                "{\"token_type\":\"Bearer\",\"access_token\":\"test-rotated\",\"refresh_token\":\"refresh-b\",\"expires_in\":22}"));
        AccountDirectory.Session pending = directory.renew(original);
        require(pending.ownerPending && pending.owner.equals("owner") && pending.refresh.equals("refresh-b"));
        require(pending.renewalAt() - pending.receivedAt == 16500);
        reject(IOException.class, () -> directory.devices(pending));
        assertDirectoryResponseRecovery(directory, pending);
        for (int attempt = 0; attempt < 2; attempt++) {
            replies.add(new Reply("api.netbird.io", "/api/users/current", "Bearer test-rotated", null, 503, ""));
            reject(IOException.class, () -> directory.confirm(pending));
            require(directory.renew(pending) == pending);
        }
        replies.add(new Reply("api.netbird.io", "/api/users/current", "Bearer test-rotated", null, 200, "{\"id\":\"owner\"}"));
        AccountDirectory.Session rotated = directory.confirm(pending);
        require(!rotated.ownerPending && rotated.owner.equals("owner") && rotated.refresh.equals("refresh-b"));
        assertPendingCanOutlastDirectory(directory, pending);
        require(rotated.receivedAt == pending.receivedAt && rotated.renewalAt() == pending.renewalAt());
        long start = 1000000;
        require(new AccountDirectory.Session("at", "rt", start + 1000, start, "owner", false).renewalAt() == start + 750);
        require(new AccountDirectory.Session("at", "rt", start + 3600000, start, "owner", false).renewalAt() == start + 3540000);
        require(new AccountDirectory.Session("at", "", start + 1000, start, "owner", false).renewalAt() == start + 1000);
        require(new AccountDirectory.Session("at", "rt", start + 180000, 0, "owner", false).renewalAt() == start + 120000);
        replies.add(new Reply("api.netbird.io", "/api/users/current", "Bearer test-rotated", null, 200, "{\"id\":\"owner\"}"));
        String peers = """
                [
                  {"id":"allowed","user_id":"owner","hostname":"directdesk-desktop","connected":true},
                  {"id":"wrong","user_id":"other","hostname":"directdesk-foreign","connected":true},
                  {"id":"pending","user_id":"owner","hostname":"directdesk-pending","approval_required":true,"connected":true},
                  {"id":"unrelated","user_id":"owner","hostname":"other-service","connected":true},
                  {"id":"expired","user_id":"owner","hostname":"directdesk-expired","login_expired":true,"connected":true},
                  {"id":"allowed","user_id":"owner","hostname":"directdesk-duplicate","connected":true}
                ]
                """;
        replies.add(new Reply("api.netbird.io", "/api/peers", "Bearer test-rotated", null, 200, peers));
        AccountDirectory.Roster roster = directory.devices(rotated);
        require(roster.peers.size() == 2 && roster.peers.get(0).id.equals("allowed") && roster.peers.get(0).online);
        require(roster.peers.get(1).id.equals("expired") && !roster.peers.get(1).online);
        require(AccountDirectory.visiblePeers("absent", new JSONArray(peers)).isEmpty());
        var viewers = AccountDirectory.visiblePeers("owner", new JSONArray("""
                [
                  {"id":"pc","user_id":"owner","hostname":"directdesk-office","os":"Windows 11","connected":true},
                  {"id":"mobile","user_id":"owner","hostname":"directdesk-phone-mobile","os":"Android","connected":true},
                  {"id":"another","user_id":"other","hostname":"directdesk-other-pc","os":"Windows","connected":true}
                ]
                """));
        require(viewers.size() == 2 && viewers.get(0).windows && !viewers.get(1).windows);
        replies.add(new Reply("api.netbird.io", "/api/users/current", "Bearer test-rotated", null, 200, "{\"id\":\"different\"}"));
        reject(AccountDirectory.SignInRequired.class, () -> directory.confirm(pending));
        require(replies.isEmpty());
        System.out.println("PASS: pinned login URL, pending approval, rate limit, short-grant deadline, one refresh exchange across owner outages, and account-scoped devices.");
    }

    private static void assertNative(AccountDirectory directory) throws Exception {
        String host = "directdesk.example.test";
        replies.add(new Reply(host, "/auth/v1/token?grant_type=password", null, "\"email\":\"test@example.invalid\"", 200,
                "{\"token_type\":\"bearer\",\"access_token\":\"native-access\",\"refresh_token\":\"native-refresh\",\"expires_in\":22}"));
        AccountDirectory.Session first = directory.signIn(" test@example.invalid ", "temporary");
        replies.add(new Reply(host, "/api/users/current", "Bearer native-access", null, 200, "{\"id\":\"owner\"}"));
        AccountDirectory.Session owned = directory.confirm(first);
        require(owned.owner.equals("owner") && !owned.ownerPending);
        replies.add(new Reply(host, "/auth/v1/token?grant_type=refresh_token", null, "\"refresh_token\":\"native-refresh\"", 200,
                "{\"token_type\":\"bearer\",\"access_token\":\"native-rotated\",\"refresh_token\":\"native-fresh\",\"expires_in\":22}"));
        AccountDirectory.Session fresh = directory.renew(owned);
        require(fresh.ownerPending && fresh.refresh.equals("native-fresh") && fresh.owner.equals("owner"));
        assertDirectoryResponseRecovery(directory, fresh);
        assertPendingCanOutlastDirectory(directory, fresh);
        replies.add(new Reply(host, "/auth/v1/logout?scope=local", "Bearer native-rotated", "{}", 204, ""));
        directory.revoke(fresh);
        AccountDirectory.Session expiredLookup = new AccountDirectory.Session(fresh.access, fresh.refresh,
                System.currentTimeMillis() - 1, fresh.receivedAt, fresh.owner, true);
        replies.add(new Reply(host, "/auth/v1/token?grant_type=refresh_token", null, "\"refresh_token\":\"native-fresh\"", 200,
                "{\"token_type\":\"bearer\",\"access_token\":\"new-logout-access\",\"refresh_token\":\"new-logout-refresh\",\"expires_in\":22}"));
        replies.add(new Reply(host, "/auth/v1/logout?scope=local", "Bearer new-logout-access", "{}", 204, ""));
        directory.revoke(expiredLookup);
        AccountDirectory.Session revoked = new AccountDirectory.Session(fresh.access, fresh.refresh, fresh.expiresAt,
                fresh.receivedAt, fresh.owner, false);
        replies.add(new Reply(host, "/auth/v1/token?grant_type=refresh_token", null, "\"refresh_token\":\"native-fresh\"", 400,
                "{\"error_code\":\"refresh_token_not_found\"}"));
        reject(AccountDirectory.SignInRequired.class, () -> directory.renew(revoked));
        String path = "/auth/v1/token?grant_type=refresh_token";
        for (int status : new int[]{400, 401, 403, 409, 422, 429}) {
            replies.add(new Reply(host, path, null, "native-fresh", status,
                    status == 401 ? "gateway" : "{\"error\":\"invalid_grant\",\"error_code\":\"unexpected_failure\"}"));
            rejectRetryable(() -> directory.renew(revoked));
        }
        for (String code : List.of("user_banned", "user_not_found", "session_expired", "session_not_found", "refresh_token_already_used")) {
            replies.add(new Reply(host, path, null, "native-fresh", code.startsWith("user") ? 403 : 422,
                    "{\"error_code\":\"" + code + "\"}"));
            reject(AccountDirectory.SignInRequired.class, () -> directory.renew(revoked));
        }
        reject(IOException.class, directory::begin);
        require(replies.isEmpty());
        System.out.println("PASS: first-party password login, verified owner, automatic rotation and device logout.");
    }

    private static void assertPendingCanOutlastDirectory(AccountDirectory directory, AccountDirectory.Session initial) throws Exception {
        boolean nativeLogin = AccountDeployment.nativeLogin();
        String host = nativeLogin ? "directdesk.example.test" : "login.netbird.io";
        String tokenPath = nativeLogin ? "/auth/v1/token?grant_type=refresh_token" : "/oauth/token";
        AccountDirectory.Session pending = initial;
        for (int round = 1; round <= 4; round++) {
            AccountDirectory.Session expired = new AccountDirectory.Session(pending.access, pending.refresh,
                    System.currentTimeMillis() - 1, pending.receivedAt, pending.owner, true);
            reject(AccountDirectory.AccessRejected.class, () -> directory.confirm(expired));
            String nextRefresh = "outage-refresh-" + round;
            String form = nativeLogin ? "\"refresh_token\":\"" + pending.refresh + "\"" : "refresh_token=" + pending.refresh;
            replies.add(new Reply(host, tokenPath, null, form, 200,
                    "{\"token_type\":\"bearer\",\"access_token\":\"outage-access-" + round +
                    "\",\"refresh_token\":\"" + nextRefresh + "\",\"expires_in\":22}"));
            pending = directory.renew(expired);
            require(pending.ownerPending && pending.owner.equals(initial.owner) && pending.refresh.equals(nextRefresh));
            require(directory.renew(pending) == pending);
            reject(IOException.class, () -> directory.devices(expired));
        }
        replies.add(new Reply(nativeLogin ? host : "api.netbird.io", "/api/users/current",
                "Bearer " + pending.access, null, 200, "{\"id\":\"owner\"}"));
        AccountDirectory.Session recovered = directory.confirm(pending);
        require(!recovered.ownerPending && recovered.refresh.equals("outage-refresh-4") && recovered.owner.equals(initial.owner));
        System.out.println("PASS: confirmed original owner after four pending access-token expiries.");
    }

    private static void assertDirectoryResponseRecovery(AccountDirectory directory, AccountDirectory.Session pending) throws Exception {
        boolean nativeLogin = AccountDeployment.nativeLogin();
        String directoryHost = nativeLogin ? "directdesk.example.test" : "api.netbird.io";
        String issuer = nativeLogin ? directoryHost : "login.netbird.io";
        String tokenPath = nativeLogin ? "/auth/v1/token?grant_type=refresh_token" : "/oauth/token";
        String bearer = "Bearer " + pending.access;
        for (String body : List.of("{}", "<html>Unavailable</html>", "{\"id\":17}", "{\"id\":\"  \"}")) {
            replies.add(new Reply(directoryHost, "/api/users/current", bearer, null, 200, body));
            rejectRetryable(() -> directory.confirm(pending));
            require(directory.renew(pending) == pending);
        }
        replies.add(new Reply(directoryHost, "/api/users/current", bearer, null, 200, "{\"id\":\"owner\"}"));
        AccountDirectory.Session confirmed = directory.confirm(pending);
        require(confirmed.owner.equals(pending.owner) && confirmed.refresh.equals(pending.refresh));
        replies.add(new Reply(directoryHost, "/api/users/current", bearer, null, 200, "{\"id\":\"owner\"}"));
        replies.add(new Reply(directoryHost, "/api/peers", bearer, null, 200, "{\"message\":\"unavailable\"}"));
        rejectRetryable(() -> directory.devices(confirmed));
        replies.add(new Reply(issuer, tokenPath, null, null, 401, "<html>Unavailable</html>"));
        rejectRetryable(() -> directory.renew(confirmed));
        replies.add(new Reply(directoryHost, "/api/users/current", bearer, null, 200, "{\"id\":\"owner\",\"is_blocked\":true}"));
        reject(AccountDirectory.SignInRequired.class, () -> directory.confirm(pending));
        System.out.println("PASS: malformed responses are retryable, the saved renewal is reused, and blocked accounts are denied.");
    }

    private static void rejectRetryable(Checked action) throws Exception {
        try {
            action.run();
        } catch (AccountDirectory.SignInRequired rejected) {
            throw new AssertionError("a malformed response required sign-in", rejected);
        } catch (IOException expected) {
            return;
        }
        throw new AssertionError("a malformed response was accepted");
    }

    private static HttpsURLConnection stub(URL url, Reply reply) {
        require(reply.host.equals(url.getHost()) && reply.path.equals(url.getFile()) && url.getPort() == -1);
        return new HttpsURLConnection(url) {
            final ByteArrayOutputStream form = new ByteArrayOutputStream();
            @Override public OutputStream getOutputStream() { return form; }
            @Override public int getResponseCode() {
                require(java.util.Objects.equals(getRequestProperty("Authorization"), reply.authorization));
                boolean account = AccountDeployment.nativeLogin() && reply.path.startsWith("/auth/v1/");
                require(java.util.Objects.equals(getRequestProperty("apikey"), account ? AccountDeployment.PUBLISHABLE_KEY : null));
                if (account) require("application/json".equals(getRequestProperty("Content-Type")));
                require(!getInstanceFollowRedirects());
                if (reply.formPart != null) require(form.toString(StandardCharsets.UTF_8).contains(reply.formPart));
                return reply.code;
            }
            @Override public InputStream getInputStream() { return new ByteArrayInputStream(reply.body.getBytes(StandardCharsets.UTF_8)); }
            @Override public InputStream getErrorStream() { return getInputStream(); }
            @Override public void connect() {}
            @Override public void disconnect() {}
            @Override public boolean usingProxy() { return false; }
            @Override public String getCipherSuite() { return "mock"; }
            @Override public Certificate[] getLocalCertificates() { return null; }
            @Override public Certificate[] getServerCertificates() { return null; }
        };
    }

    private interface Checked { Object run() throws Exception; }

    private static void reject(Class<? extends Exception> expected, Checked action) throws Exception {
        try { action.run(); }
        catch (Exception actual) {
            if (expected.isInstance(actual)) return;
            throw actual;
        }
        throw new AssertionError("Expected " + expected);
    }

    private static void require(boolean condition) {
        if (!condition) throw new AssertionError();
    }
}
