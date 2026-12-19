package com.directdesk.client;

import java.io.ByteArrayOutputStream;
import java.io.EOFException;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.InterruptedIOException;
import java.io.RandomAccessFile;
import java.net.HttpURLConnection;
import java.net.SocketException;
import java.net.URL;
import java.net.UnknownHostException;
import java.nio.channels.FileLock;
import java.nio.channels.OverlappingFileLockException;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.function.BooleanSupplier;
import java.util.regex.Pattern;
import org.json.JSONException;
import org.json.JSONObject;

final class AndroidRelease {
    private static final String FEED = "https://api.github.com/repositories/1481600405/contents/android-update.json?ref=main";
    private static final String ALTERNATE_FEED = "https://raw.githubusercontent.com/AI-Child/DirectDesk-Releases/main/android-update.json";
    private static final String DOWNLOAD = "https://github.com/AI-Child/DirectDesk-Releases/releases/download/android-v";
    private static final Pattern VERSION = Pattern.compile("(0|[1-9][0-9]{0,4})\\.(0|[1-9][0-9]{0,4})\\.(0|[1-9][0-9]{0,4})");
    private static final Pattern SHA256 = Pattern.compile("[0-9a-f]{64}");

    final String version;
    final int build;
    final long size;
    final String digest;
    final String asset;
    final String downloadUrl;

    private AndroidRelease(String bundle, String version, int build, long size, String digest) {
        this.version = version;
        this.build = build;
        this.size = size;
        this.digest = digest;
        String suffix = bundle.endsWith(".debug") ? "-debug.apk" : ".apk";
        asset = "DirectDesk-" + version + "-build" + build + "-harmony4" + suffix;
        downloadUrl = DOWNLOAD + version + "-build." + build + "/" + asset;
    }

    static AndroidRelease parse(String payload, String installedBundle, String installedVersion, int installedBuild)
            throws JSONException {
        JSONObject data = new JSONObject(payload);
        String bundle = data.getString("bundle"), version = data.getString("version"), hash = data.getString("sha256");
        if (!bundle.equals(installedBundle)) return null;
        int comparison = compareVersions(version, installedVersion);
        long build = integer(data, "build"), size = integer(data, "size");
        if (build <= 0 || build > Integer.MAX_VALUE || size <= 0 || size > 256L * 1024 * 1024 || !SHA256.matcher(hash).matches())
            throw new JSONException("Invalid release");
        if (comparison < 0 || build <= installedBuild) return null;
        return new AndroidRelease(bundle, version, (int) build, size, hash);
    }

    private static long integer(JSONObject data, String key) throws JSONException {
        Object value = data.get(key);
        if (!(value instanceof Integer) && !(value instanceof Long)) throw new JSONException("Invalid " + key);
        return ((Number) value).longValue();
    }

    static int compareVersions(String left, String right) throws JSONException {
        if (!VERSION.matcher(left).matches() || !VERSION.matcher(right).matches()) throw new JSONException("Invalid version");
        String[] a = left.split("\\."), b = right.split("\\.");
        for (int i = 0; i < a.length; i++) {
            int order = Integer.compare(Integer.parseInt(a[i]), Integer.parseInt(b[i]));
            if (order != 0) return order;
        }
        return 0;
    }

    static AndroidRelease latest(String bundle, String version, int build) throws IOException, JSONException {
        String payload;
        try {
            payload = readFeed(FEED, "application/vnd.github.raw+json");
        } catch (IOException primary) {
            int status = primary instanceof FeedHttpFailure ? ((FeedHttpFailure) primary).status : 0;
            boolean limited = status == 403 || status == 429;
            if (!limited && status != 404 && !retryable(primary)) throw primary;
            try {
                payload = readFeed(ALTERNATE_FEED, "application/json");
            } catch (IOException alternate) {
                if (limited) throw primary;
                throw alternate;
            }
        }
        return parse(payload, bundle, version, build);
    }

    private static String readFeed(String address, String accept) throws IOException {
        HttpURLConnection request = connect(address, accept, 0, true);
        try {
            int code = request.getResponseCode();
            if (code != 200) throw new FeedHttpFailure(code);
            try (InputStream in = request.getInputStream(); ByteArrayOutputStream bytes = new ByteArrayOutputStream()) {
                byte[] buffer = new byte[4096];
                for (int count; (count = in.read(buffer)) != -1;) {
                    if (bytes.size() + count > 32768) throw new IOException("Invalid release metadata size");
                    bytes.write(buffer, 0, count);
                }
                return new String(bytes.toByteArray(), StandardCharsets.UTF_8);
            }
        } finally { request.disconnect(); }
    }

    File download(File directory, BooleanSupplier allowed) throws IOException {
        return download(directory, allowed, (url, offset) -> connect(url, "application/octet-stream", offset));
    }

    interface DownloadConnection {
        HttpURLConnection get(String url, long offset) throws IOException;
    }

    private enum DownloadResult { FULL, RESUMED, RANGE_REJECTED }

    File download(File directory, BooleanSupplier allowed, DownloadConnection connection) throws IOException {
        if (!directory.isDirectory() && !directory.mkdirs()) throw new IOException("Update cache unavailable");
        try (RandomAccessFile access = new RandomAccessFile(new File(directory, "download.lock"), "rw");
             FileLock lock = access.getChannel().tryLock()) {
            if (lock == null) throw new IOException("Update download already in progress");
            File target = new File(directory, asset);
            if (!allowed.getAsBoolean()) throw new IOException("Update paused");
            if (matches(target)) return target;
            File partial = partialFile(directory);
            clearInvalidFile(target);
            if (partial.length() > size) clearInvalidFile(partial);
            long offset = partial.length();
            DownloadResult result = offset == size ? DownloadResult.RESUMED
                    : downloadRemaining(partial, offset, allowed, connection);
            if (result == DownloadResult.RANGE_REJECTED) {
                clearInvalidFile(partial);
                result = downloadRemaining(partial, 0, allowed, connection);
            }
            if (!verifyPartial(partial, allowed)) {
                // A resumed response can have valid range headers and a damaged cached prefix.
                // Replace that prefix once. A bad full response always fails verification.
                if (result != DownloadResult.RESUMED) throw new IOException("Update did not pass verification");
                downloadRemaining(partial, 0, allowed, connection);
                if (!verifyPartial(partial, allowed)) throw new IOException("Update did not pass verification");
            }
            if (!allowed.getAsBoolean() || !partial.renameTo(target)) throw new IOException("Could not save verified update");
            return target;
        } catch (OverlappingFileLockException busy) {
            throw new IOException("Update download already in progress", busy);
        }
    }

    private File partialFile(File directory) {
        return new File(directory, asset + "." + digest + ".part");
    }

    boolean hasPartial(File directory) {
        long bytes = partialFile(directory).length();
        return bytes > 0 && bytes <= size;
    }

    private boolean verifyPartial(File file, BooleanSupplier allowed) throws IOException {
        if (!allowed.getAsBoolean()) throw new IOException("Update paused");
        if (matches(file)) return true;
        clearInvalidFile(file);
        return false;
    }

    private DownloadResult downloadRemaining(File partial, long offset, BooleanSupplier allowed, DownloadConnection connection) throws IOException {
        if (!allowed.getAsBoolean()) throw new IOException("Update paused");
        HttpURLConnection request = connection.get(downloadUrl, offset);
        try {
            int code = request.getResponseCode();
            if (code == 416 && offset > 0) return DownloadResult.RANGE_REJECTED;
            if (code != 200 && code != 206) throw responseFailure(code, "Update download unavailable");
            if (code == 200) {
                offset = 0;
            } else if (offset == 0 || !contentRange(offset).equals(request.getHeaderField("Content-Range"))) {
                throw new IOException("Invalid update download range");
            }
            String encoding = request.getHeaderField("Content-Encoding");
            long length = request.getHeaderFieldLong("Content-Length", -1);
            if ((encoding != null && !encoding.equalsIgnoreCase("identity")) || (length >= 0 && length != size - offset))
                throw new IOException("Unexpected update response length or encoding");
            try (InputStream in = request.getInputStream(); FileOutputStream out = new FileOutputStream(partial, offset > 0)) {
                copyRemaining(in, out, size - offset, allowed);
            } catch (UnexpectedUpdateBytes oversized) {
                clearInvalidFile(partial);
                throw oversized;
            }
            return offset > 0 ? DownloadResult.RESUMED : DownloadResult.FULL;
        } finally { request.disconnect(); }
    }

    private String contentRange(long offset) {
        return "bytes " + offset + "-" + (size - 1) + "/" + size;
    }

    private static void clearInvalidFile(File file) throws IOException {
        if (file.exists() && !file.delete()) throw new IOException("Cannot clear invalid update cache file");
    }

    private static final class UnexpectedUpdateBytes extends IOException {
        UnexpectedUpdateBytes() { super("Unexpected update size"); }
    }

    boolean matches(File path) throws IOException {
        if (!path.isFile() || path.length() != size) return false;
        try (InputStream in = new FileInputStream(path)) {
            MessageDigest hash = messageDigest();
            byte[] buffer = new byte[65536];
            for (int count; (count = in.read(buffer)) != -1;) hash.update(buffer, 0, count);
            return digest.equals(hex(hash.digest()));
        }
    }

    private static void copyRemaining(InputStream in, FileOutputStream out, long expected, BooleanSupplier allowed)
            throws IOException {
        byte[] buffer = new byte[65536];
        while (allowed.getAsBoolean()) {
            int count = in.read(buffer);
            if (count == -1) break;
            if (!allowed.getAsBoolean()) break;
            if (count > expected) throw new UnexpectedUpdateBytes();
            out.write(buffer, 0, count);
            expected -= count;
        }
        if (!allowed.getAsBoolean()) throw new IOException("Update paused");
        if (expected != 0) throw new TemporaryFailure("Incomplete update response");
    }

    private static IOException responseFailure(int code, String message) {
        return code == 408 || code == 429 || (code >= 500 && code < 600)
                ? new TemporaryFailure(message) : new IOException(message);
    }

    static boolean retryable(Exception error) {
        if (error instanceof FeedHttpFailure) {
            int status = ((FeedHttpFailure) error).status;
            return status == 408 || (status >= 500 && status < 600);
        }
        return error instanceof TemporaryFailure || error instanceof InterruptedIOException || error instanceof EOFException
                || error instanceof SocketException || error instanceof UnknownHostException;
    }

    private static final class TemporaryFailure extends IOException {
        private TemporaryFailure(String message) { super(message); }
    }

    private static final class FeedHttpFailure extends IOException {
        private final int status;
        private FeedHttpFailure(int status) {
            super("Release metadata unavailable (HTTP " + status + ")");
            this.status = status;
        }
    }

    private static HttpURLConnection connect(String address, String accept, long offset) throws IOException {
        return connect(address, accept, offset, false);
    }

    private static HttpURLConnection connect(String address, String accept, long offset, boolean feed) throws IOException {
        URL url = new URL(address);
        for (int attempt = 0; attempt < 5; attempt++) {
            if (!trusted(url, feed)) throw new IOException("Unrecognized download address");
            HttpURLConnection request = (HttpURLConnection) url.openConnection();
            request.setInstanceFollowRedirects(false);
            request.setUseCaches(false);
            request.setConnectTimeout(8000);
            request.setReadTimeout(12000);
            request.setRequestProperty("Accept", accept);
            request.setRequestProperty("Accept-Encoding", "identity");
            if (offset > 0) request.setRequestProperty("Range", "bytes=" + offset + "-");
            request.setRequestProperty("User-Agent", "DirectDesk-Android");
            int code;
            try { code = request.getResponseCode(); }
            catch (IOException error) { request.disconnect(); throw error; }
            if (code != 301 && code != 302 && code != 303 && code != 307 && code != 308) return request;
            String location = request.getHeaderField("Location");
            request.disconnect();
            if (location == null) throw new IOException("Invalid release redirect");
            url = new URL(url, location);
        }
        throw new IOException("Too many release redirects");
    }

    static boolean trusted(URL url) {
        return trusted(url, false);
    }

    private static boolean trusted(URL url, boolean feed) {
        if (!"https".equals(url.getProtocol()) || url.getUserInfo() != null || (url.getPort() != -1 && url.getPort() != 443))
            return false;
        switch (url.getHost()) {
            case "raw.githubusercontent.com": return feed;
            case "api.github.com":
            case "github.com":
            case "objects.githubusercontent.com":
            case "release-assets.githubusercontent.com": return true;
            default: return false;
        }
    }

    private static MessageDigest messageDigest() {
        try { return MessageDigest.getInstance("SHA-256"); }
        catch (NoSuchAlgorithmException error) { throw new AssertionError(error); }
    }

    private static String hex(byte[] bytes) {
        char[] digits = "0123456789abcdef".toCharArray();
        char[] result = new char[bytes.length * 2];
        for (int i = 0; i < bytes.length; i++) {
            result[i * 2] = digits[(bytes[i] & 0xff) >>> 4];
            result[i * 2 + 1] = digits[bytes[i] & 15];
        }
        return new String(result);
    }
}
