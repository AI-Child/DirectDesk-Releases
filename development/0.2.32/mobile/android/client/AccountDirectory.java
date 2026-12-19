package com.directdesk.client;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.URL;
import java.net.URLEncoder;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Set;
import javax.net.ssl.HttpsURLConnection;
import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

final class AccountDirectory {
    private static final String ISSUER = AccountDeployment.IDENTITY;
    private static final String DIRECTORY = AccountDeployment.MANAGEMENT + "/api";
    private static final String CLIENT = "client_id=OmCFAucnUDoXEN8Hcm4fOR7H0LtqHLUP";

    static class SignInRequired extends IOException {
        SignInRequired() { super("账号授权已到期，请重新登录。"); }
    }

    static final class AccessRejected extends IOException {
        AccessRejected() { super("账号网络暂未验证成功。"); }
    }

    static long renewalRetryDelay(long validUntil, long now) {
        long remaining = validUntil - now;
        return remaining > 0 ? Math.min(15000L, Math.max(1000L, remaining / 3)) : 15000L;
    }

    static final class DeviceLogin {
        final String secret;
        final String code;
        final String browserUrl;
        final long expiresAt;
        int interval;

        DeviceLogin(String secret, String code, String browserUrl, long expiresAt, int interval) {
            this.secret = secret;
            this.code = code;
            this.browserUrl = browserUrl;
            this.expiresAt = expiresAt;
            this.interval = interval;
        }
    }

    static final class Session {
        final String access;
        final String refresh;
        final long expiresAt;
        final long receivedAt;
        final String owner;
        final boolean ownerPending;

        Session(String access, String refresh, long expiresAt, long receivedAt, String owner, boolean ownerPending) {
            this.access = access;
            this.refresh = refresh;
            this.expiresAt = expiresAt;
            this.receivedAt = receivedAt;
            this.owner = owner;
            this.ownerPending = ownerPending;
        }

        long renewalAt() {
            if (refresh.isEmpty()) return expiresAt;
            long lead = receivedAt > 0 && receivedAt < expiresAt ? Math.min(60000L, (expiresAt - receivedAt) / 4) : 60000L;
            return expiresAt - lead;
        }
    }

    static final class Peer {
        final String id;
        final String name;
        final String address;
        final boolean online;
        final boolean windows;

        Peer(String id, String name, String address, boolean online, boolean windows) {
            this.id = id;
            this.name = name;
            this.address = address;
            this.online = online;
            this.windows = windows;
        }
    }

    static final class Roster {
        final String owner;
        final List<Peer> peers;

        Roster(String owner, List<Peer> peers) {
            this.owner = owner;
            this.peers = peers;
        }
    }

    DeviceLogin begin() throws IOException {
        if (AccountDeployment.nativeLogin()) throw new IOException("当前账号服务使用客户端密码登录。");
        Reply reply = request(ISSUER + "/oauth/device/code",
                CLIENT + "&scope=openid%20offline_access&audience=" + encode("https://app.wiretrustee.com/"), null);
        if (reply.status != 200) throw new IOException("账号服务未能生成登录码。");
        JSONObject data = reply.object();
        String secret = data.optString("device_code");
        String code = data.optString("user_code");
        int lifetime = data.optInt("expires_in");
        int interval = data.optInt("interval", 5);
        String browserUrl = ISSUER + "/activate?user_code=" + code;
        if (!validToken(secret, 4096) || secret.equals(code) || code.length() < 4 || code.length() > 20
                || !code.matches("[A-Z0-9]+(-[A-Z0-9]+)*")
                || !data.optString("verification_uri").equals(ISSUER + "/activate")
                || !data.optString("verification_uri_complete").equals(browserUrl)
                || lifetime < 1 || lifetime > 1800 || interval < 1 || interval > 120) {
            throw new IOException("账号服务返回了无效的登录码。");
        }
        return new DeviceLogin(secret, code, browserUrl, System.currentTimeMillis() + lifetime * 1000L, interval);
    }

    Session signIn(String email, String password) throws IOException, JSONException {
        if (!AccountDeployment.nativeLogin()) throw new IOException("当前账号服务不支持客户端密码登录。");
        String identifier = email.trim();
        if (identifier.isEmpty() || identifier.length() > 254 || password.isEmpty() || password.length() > 1024) {
            throw new IOException("请填写有效的邮箱和密码。");
        }
        JSONObject body = new JSONObject().put("email", identifier).put("password", password);
        Reply reply = request(ISSUER + "/token?grant_type=password", body.toString(), null, true);
        if (reply.status == 400 || reply.status == 401) throw new IOException("邮箱或密码不正确。");
        if (reply.status != 200) throw new IOException("暂时无法登录，请稍后重试。");
        Session session = parseSession(reply.object(), "");
        if (session.refresh.isEmpty()) throw new IOException("账号服务未签发续期授权。");
        return session;
    }

    void revoke(Session session) throws IOException, JSONException {
        if (!AccountDeployment.nativeLogin() || session == null) return;
        Session active = session;
        if (active.expiresAt <= System.currentTimeMillis()) {
            active = renew(new Session(session.access, session.refresh, session.expiresAt,
                    session.receivedAt, session.owner, false));
        }
        Reply reply = request(ISSUER + "/logout?scope=local", "{}", active.access, true);
        if (reply.status != 204 && reply.status != 200 && reply.status != 401) {
            throw new IOException("账号服务暂时无法确认退出。");
        }
    }

    Session poll(DeviceLogin grant) throws IOException {
        if (System.currentTimeMillis() >= grant.expiresAt) throw new IOException("登录码已过期。");
        Reply reply = request(ISSUER + "/oauth/token",
                CLIENT + "&grant_type=" + encode("urn:ietf:params:oauth:grant-type:device_code")
                        + "&device_code=" + encode(grant.secret), null);
        if (reply.status >= 500 || reply.status == 408) return null;
        if (reply.status == 429) {
            grant.interval = Math.min(120, grant.interval + 5);
            return null;
        }
        JSONObject data = reply.object();
        if (reply.status == 200) return parseSession(data, "");
        String error = data.optString("error");
        if ("slow_down".equals(error)) {
            grant.interval = Math.min(120, grant.interval + 5);
            return null;
        }
        if ("authorization_pending".equals(error)) return null;
        throw new IOException("登录请求已结束，请重新登录。");
    }

    Session renew(Session current) throws IOException, JSONException {
        // Reuse the rotated access token for owner confirmation while it is
        // usable. If the directory outage outlasts it, rotate the saved grant.
        if (current.ownerPending && current.expiresAt > System.currentTimeMillis()) return current;
        if (!validToken(current.refresh, 32768)) throw new SignInRequired();
        boolean nativeLogin = AccountDeployment.nativeLogin();
        Reply reply = nativeLogin ? request(ISSUER + "/token?grant_type=refresh_token",
                new JSONObject().put("refresh_token", current.refresh).toString(), null, true) :
                request(ISSUER + "/oauth/token", CLIENT + "&grant_type=refresh_token&refresh_token=" + encode(current.refresh), null);
        if (reply.status == 400 || reply.status == 401 || (nativeLogin && (reply.status == 403 || reply.status == 422))) {
            JSONObject result = reply.object();
            String error = result.optString("error");
            String code = result.optString("error_code");
            boolean denied = nativeLogin && !code.isEmpty()
                    ? "refresh_token_not_found".equals(code) || "refresh_token_already_used".equals(code)
                        || "session_not_found".equals(code) || "session_expired".equals(code)
                        || "user_banned".equals(code) || "user_not_found".equals(code)
                    : "invalid_grant".equals(error) || "access_denied".equals(error);
            if (denied) throw new SignInRequired();
        }
        if (reply.status != 200) throw new IOException("续期服务暂时不可用，请刷新设备。");
        Session next = parseSession(reply.object(), current.refresh);
        return new Session(next.access, next.refresh, next.expiresAt, next.receivedAt, current.owner, true);
    }

    Roster devices(Session current) throws IOException {
        if (current.ownerPending) throw new IOException("正在确认账号，请稍后刷新。");
        String id = confirmedOwner(current);
        Reply peers = directory("/peers", current);
        try {
            return new Roster(id, visiblePeers(id, new JSONArray(peers.body)));
        } catch (JSONException malformed) {
            throw new IOException("账号服务返回了无法读取的设备列表。", malformed);
        }
    }

    Session confirm(Session current) throws IOException {
        return new Session(current.access, current.refresh, current.expiresAt, current.receivedAt, confirmedOwner(current), false);
    }

    private String confirmedOwner(Session current) throws IOException {
        JSONObject owner = directory("/users/current", current).object();
        Object value = owner.opt("id");
        if (!(value instanceof String id) || id.trim().isEmpty() || id.length() > 256) {
            throw new IOException("账号服务暂未返回有效的账号信息。");
        }
        if (owner.optBoolean("is_blocked") || owner.optBoolean("pending_approval")
                || (!current.owner.isEmpty() && !current.owner.equals(id))) {
            throw new SignInRequired();
        }
        return id;
    }

    static List<Peer> visiblePeers(String owner, JSONArray directory) {
        List<Peer> peers = new ArrayList<>();
        Set<String> seen = new HashSet<>();
        for (int index = 0; index < directory.length(); index++) {
            JSONObject item = directory.optJSONObject(index);
            if (item == null || !owner.equals(item.optString("user_id")) || item.optBoolean("approval_required")) continue;
            String id = item.optString("id");
            String hostname = item.optString("hostname");
            if (id.isEmpty() || id.length() > 256 || !hostname.toLowerCase(Locale.ROOT).startsWith("directdesk-")
                    || hostname.length() <= 11 || !seen.add(id)) continue;
            String name = hostname.substring(11);
            String os = item.optString("os").toLowerCase(Locale.ROOT);
            boolean windows = os.contains("windows") || (os.isEmpty() && !name.toLowerCase(Locale.ROOT).startsWith("phone-"));
            peers.add(new Peer(id, name, item.optString("ip"),
                    item.optBoolean("connected") && !item.optBoolean("login_expired"), windows));
        }
        return peers;
    }

    private static Reply directory(String path, Session session) throws IOException {
        if (System.currentTimeMillis() >= session.expiresAt) throw new AccessRejected();
        Reply reply = request(DIRECTORY + path, null, session.access);
        if (reply.status == 401) throw new AccessRejected();
        if (reply.status != 200) throw new IOException("暂时无法读取设备列表，请重试。");
        return reply;
    }

    private static Session parseSession(JSONObject data, String previous) throws IOException {
        String access = data.optString("access_token");
        String refresh = data.optString("refresh_token", previous);
        long seconds = data.optLong("expires_in");
        if (!"bearer".equalsIgnoreCase(data.optString("token_type")) || !validToken(access, 32000)
                || (!refresh.isEmpty() && !validToken(refresh, 32768))
                || seconds < 1 || seconds > Integer.MAX_VALUE) {
            throw new IOException("账号服务返回了无效的授权。");
        }
        long receivedAt = System.currentTimeMillis();
        return new Session(access, refresh, receivedAt + seconds * 1000L, receivedAt, "", false);
    }

    static boolean validToken(String value, int max) {
        if (value.isEmpty() || value.length() > max) return false;
        for (int i = 0; i < value.length(); i++) {
            char ch = value.charAt(i);
            if (ch < 33 || ch > 126) return false;
        }
        return true;
    }

    private static String encode(String value) throws IOException {
        return URLEncoder.encode(value, "UTF-8");
    }

    private static Reply request(String url, String form, String access) throws IOException {
        return request(url, form, access, false);
    }

    private static Reply request(String url, String form, String access, boolean nativeLogin) throws IOException {
        HttpsURLConnection connection = (HttpsURLConnection) new URL(url).openConnection();
        connection.setInstanceFollowRedirects(false);
        connection.setUseCaches(false);
        connection.setConnectTimeout(10000);
        connection.setReadTimeout(12000);
        connection.setRequestProperty("Accept", "application/json");
        if (nativeLogin) connection.setRequestProperty("apikey", AccountDeployment.PUBLISHABLE_KEY);
        if (access != null) connection.setRequestProperty("Authorization", "Bearer " + access);
        try {
            if (form != null) {
                byte[] payload = form.getBytes(StandardCharsets.UTF_8);
                connection.setRequestMethod("POST");
                connection.setDoOutput(true);
                connection.setFixedLengthStreamingMode(payload.length);
                connection.setRequestProperty("Content-Type",
                        nativeLogin ? "application/json" : "application/x-www-form-urlencoded");
                try (OutputStream out = connection.getOutputStream()) { out.write(payload); }
            }
            int status = connection.getResponseCode();
            int max = access == null ? 65536 : 8388608;
            try (InputStream in = status == 200 ? connection.getInputStream() : connection.getErrorStream()) {
                if (in == null) return new Reply(status, "");
                ByteArrayOutputStream data = new ByteArrayOutputStream();
                byte[] buffer = new byte[8192];
                int count;
                while ((count = in.read(buffer)) != -1) {
                    if (data.size() > max - count) throw new IOException("账号服务的响应超过大小限制。");
                    data.write(buffer, 0, count);
                }
                return new Reply(status, new String(data.toByteArray(), StandardCharsets.UTF_8));
            }
        } finally {
            connection.disconnect();
        }
    }

    private static final class Reply {
        final int status;
        final String body;

        Reply(int status, String body) {
            this.status = status;
            this.body = body;
        }

        JSONObject object() throws IOException {
            try {
                return new JSONObject(body);
            } catch (JSONException malformed) {
                throw new IOException("账号服务返回了无法读取的信息。", malformed);
            }
        }
    }
}
