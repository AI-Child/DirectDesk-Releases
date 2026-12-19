package com.directdesk.client;

import android.app.Activity;
import android.content.Intent;
import com.directdesk.network.PhoneNetwork;
import com.limelight.binding.PlatformBinding;
import com.limelight.computers.IdentityManager;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.NvApp;
import com.limelight.nvstream.http.NvHTTP;
import com.limelight.nvstream.http.PairingManager;
import com.limelight.utils.ServerHelper;
import java.io.File;
import java.io.IOException;
import java.security.cert.X509Certificate;
import java.util.List;
import java.util.function.BooleanSupplier;
import java.util.function.Consumer;

final class DesktopConnection {
    static String startNetwork(Activity activity, AccountDirectory.Session session) throws IOException {
        File directory = new File(activity.getNoBackupFilesDir(), "account-network");
        String result = PhoneNetwork.start(directory.getAbsolutePath(), session.access, session.expiresAt);
        if ("!reauth".equals(result)) throw new AccountDirectory.SignInRequired();
        if (result == null || result.startsWith("!")) throw new IOException("暂时无法接入账号网络，请刷新设备。");
        return result;
    }

    static Intent prepare(Activity activity, AccountStore store, String owner, AccountDirectory.Peer peer,
                          boolean allowPairing, BooleanSupplier active, Consumer<String> showPin) throws Exception {
        String local = PhoneNetwork.open(peer.id);
        if ("!reauth".equals(local)) throw new AccountDirectory.SignInRequired();
        if (!PhoneNetwork.isLocalEndpoint(local)) throw new IOException("这台电脑暂时无法连接，请刷新设备后重试。");
        if (!active.getAsBoolean()) return null;

        ComputerDetails.AddressTuple address = new ComputerDetails.AddressTuple(local, 47989);
        String clientId = new IdentityManager(activity).getUniqueId();
        AccountStore.Pairing pin = store.pairing(owner, peer.id);
        if (pin == null && !allowPairing) throw new IOException("配对资料已失效，请重新选择设备。");
        var crypto = PlatformBinding.getCryptoProvider(activity);
        NvHTTP host = new NvHTTP(address, 0, clientId, pin == null ? null : pin.cert, crypto);
        String info = host.getServerInfo(true);
        ComputerDetails details = host.getComputerDetails(info);
        if (!active.getAsBoolean()) return null;
        if (pin == null) {
            String code = PairingManager.generatePinString();
            showPin.accept(code);
            PairingManager pairing = host.getPairingManager();
            if (pairing.pair(info, code) != PairingManager.PairState.PAIRED || pairing.getPairedCert() == null) {
                throw new IOException("首次配对未完成，请在被控电脑上核对验证码。");
            }
            if (!active.getAsBoolean()) return null;
            X509Certificate certificate = pairing.getPairedCert();
            pin = new AccountStore.Pairing(details.uuid, certificate);
            host = new NvHTTP(address, details.httpsPort, clientId, pin.cert, crypto);
            ComputerDetails verified = host.getComputerDetails(true);
            if (!details.uuid.equals(verified.uuid) || verified.pairState != PairingManager.PairState.PAIRED) {
                throw new IOException("无法确认首次配对后的电脑身份。");
            }
            if (!active.getAsBoolean()) return null;
            store.savePairing(owner, peer.id, pin);
            details = verified;
        } else if (!pin.uuid.equals(details.uuid) || details.pairState != PairingManager.PairState.PAIRED) {
            throw new IOException("无法确认原来配对的电脑。");
        }
        details.activeAddress = address;
        details.serverCert = pin.cert;
        List<NvApp> apps = host.getAppList();
        if (!active.getAsBoolean()) return null;
        for (NvApp app : apps) {
            if (!app.getAppName().trim().matches("(?i)Desktop|DirectDesk Desktop|桌面|远程桌面")) continue;
            if (details.runningGameId != 0 && details.runningGameId != app.getAppId()) {
                throw new IOException("电脑正在串流另一个应用，请稍后连接。");
            }
            return ServerHelper.createStartIntent(activity, app, details, clientId);
        }
        throw new IOException("电脑当前未提供桌面串流。");
    }
}
