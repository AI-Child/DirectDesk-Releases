package com.directdesk.client;

import android.content.Context;
import android.content.SharedPreferences;
import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import android.util.Base64;
import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.KeyStore;
import java.security.MessageDigest;
import java.security.cert.CertificateFactory;
import java.security.cert.X509Certificate;
import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;
import org.json.JSONException;
import org.json.JSONObject;

final class AccountStore {
    private static final String KEY_NAME = "DirectDesk.Account.v1";
    private static final String SESSION = AccountDeployment.nativeLogin()
            ? "encryptedSession:" + AccountDeployment.IDENTITY : "encryptedSession";
    private static final int IV_SIZE = 12;
    private final SharedPreferences prefs;

    AccountStore(Context context) {
        prefs = context.getSharedPreferences("directdesk_account", Context.MODE_PRIVATE);
    }

    AccountDirectory.Session load() throws GeneralSecurityException, IOException, JSONException {
        String stored = prefs.getString(SESSION, "");
        if (stored.isEmpty()) return null;
        byte[] bytes = Base64.decode(stored, Base64.NO_WRAP);
        if (bytes.length <= IV_SIZE + 16 || bytes.length > 196608) throw new IOException("登录信息无法读取。");
        byte[] iv = new byte[IV_SIZE];
        ByteBuffer.wrap(bytes).get(iv);
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.DECRYPT_MODE, key(false), new GCMParameterSpec(128, iv));
        JSONObject data = new JSONObject(new String(cipher.doFinal(bytes, IV_SIZE, bytes.length - IV_SIZE),
                StandardCharsets.UTF_8));
        String access = data.getString("access");
        String refresh = data.getString("refresh");
        long expiresAt = data.getLong("expiresAt");
        String owner = data.optString("owner");
        if (!AccountDirectory.validToken(access, 32000) || (!refresh.isEmpty() && !AccountDirectory.validToken(refresh, 32768))
                || expiresAt <= 0 || owner.length() > 256) throw new IOException("保存的登录信息无效。");
        return new AccountDirectory.Session(access, refresh, expiresAt, data.optLong("receivedAt"), owner, data.optBoolean("ownerPending"));
    }

    void save(AccountDirectory.Session session) throws GeneralSecurityException, IOException, JSONException {
        JSONObject data = new JSONObject().put("access", session.access)
                .put("refresh", session.refresh).put("expiresAt", session.expiresAt).put("receivedAt", session.receivedAt)
                .put("owner", session.owner).put("ownerPending", session.ownerPending);
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.ENCRYPT_MODE, key(true));
        byte[] iv = cipher.getIV();
        if (iv.length != IV_SIZE) throw new GeneralSecurityException("Unexpected GCM IV length");
        byte[] encrypted = cipher.doFinal(data.toString().getBytes(StandardCharsets.UTF_8));
        String encoded = Base64.encodeToString(ByteBuffer.allocate(iv.length + encrypted.length)
                .put(iv).put(encrypted).array(), Base64.NO_WRAP);
        if (!prefs.edit().putString(SESSION, encoded).commit()) throw new IOException("登录信息保存失败。");
    }

    void clearSession() throws IOException {
        if (!prefs.edit().remove(SESSION).commit()) throw new IOException("退出登录失败，请重试。");
    }

    private static SecretKey key(boolean create) throws GeneralSecurityException, IOException {
        KeyStore store = KeyStore.getInstance("AndroidKeyStore");
        store.load(null);
        SecretKey current = (SecretKey) store.getKey(KEY_NAME, null);
        if (current != null) return current;
        if (!create) throw new GeneralSecurityException("Account key is unavailable");
        KeyGenerator generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
        generator.init(new KeyGenParameterSpec.Builder(KEY_NAME, KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setRandomizedEncryptionRequired(true)
                .setKeySize(256).build());
        return generator.generateKey();
    }

    static final class Pairing {
        final String uuid;
        final X509Certificate cert;

        Pairing(String uuid, X509Certificate cert) {
            this.uuid = uuid;
            this.cert = cert;
        }
    }

    Pairing pairing(String owner, String peer) throws GeneralSecurityException, JSONException {
        String raw = prefs.getString(pairingKey(owner, peer), "");
        if (raw.isEmpty()) return null;
        JSONObject item = new JSONObject(raw);
        byte[] der = Base64.decode(item.getString("certificate"), Base64.NO_WRAP);
        X509Certificate cert = (X509Certificate) CertificateFactory.getInstance("X.509")
                .generateCertificate(new ByteArrayInputStream(der));
        return new Pairing(item.getString("uuid"), cert);
    }

    void savePairing(String owner, String peer, Pairing pairing) throws GeneralSecurityException, JSONException, IOException {
        String value = new JSONObject().put("uuid", pairing.uuid)
                .put("certificate", Base64.encodeToString(pairing.cert.getEncoded(), Base64.NO_WRAP)).toString();
        if (!prefs.edit().putString(pairingKey(owner, peer), value).commit()) {
            throw new IOException("未能保存首次配对。");
        }
    }

    private static String pairingKey(String owner, String peer) throws GeneralSecurityException {
        byte[] digest = MessageDigest.getInstance("SHA-256")
                .digest((owner.length() + ":" + owner + peer).getBytes(StandardCharsets.UTF_8));
        return "desktop_" + Base64.encodeToString(digest, Base64.URL_SAFE | Base64.NO_WRAP | Base64.NO_PADDING);
    }
}
