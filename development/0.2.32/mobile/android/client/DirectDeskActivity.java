package com.directdesk.client;

import android.app.Activity;
import android.app.AlertDialog;
import android.content.ClipData;
import android.content.Intent;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.media.projection.MediaProjectionManager;
import android.media.projection.MediaProjectionConfig;
import android.net.Uri;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.provider.Settings;
import android.text.InputType;
import android.view.ViewGroup;
import android.widget.Button;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;
import com.directdesk.network.PhoneNetwork;
import com.limelight.BuildConfig;
import com.limelight.PcView;
import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.Executors;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

public final class DirectDeskActivity extends Activity {
    private static final int PICK_FILE = 81;
    private static final int SAVE_RECEIVED = 82;
    private static final int CONSENT_SHARE = 83;
    private static final ScheduledExecutorService WORK = Executors.newSingleThreadScheduledExecutor();
    private static final ExecutorService SCREEN_INVITES = Executors.newSingleThreadExecutor();
    private final AtomicInteger generation = new AtomicInteger();
    private final AccountDirectory directory = new AccountDirectory();
    private AccountStore store;
    private AccountDirectory.Session session;
    private String rosterRenewedAccess;
    private ScheduledFuture<?> renewal;
    private long networkAuthorizedUntil;
    private volatile boolean destroyed;
    private String recoveryTicket;
    private String recoveryOwner;
    private AccountDirectory.Peer recoveryPeer;
    private String fileOwner;
    private AccountDirectory.Peer filePeer;
    private File exportFile;
    private LinearLayout content;
    private TextView status;
    private LinearLayout cards;
    private Button login;
    private Button refresh;
    private Button logout;
    private Button cancel;
    private Button updateButton;
    private Button screenShare;
    private Button screenInvite;
    private final Handler inviteHandler = new Handler(Looper.getMainLooper());
    private final Runnable pollInvite = this::checkScreenInvitation;
    private AccountDirectory.Peer invitedViewer;
    private String invitation;
    private boolean inviteForeground;
    private boolean inviteChecking;
    private int nextInviteViewer;
    private final List<AccountDirectory.Peer> screenViewers = new ArrayList<>();
    private String screenShareOwner;
    private String screenShareViewer;
    private long screenSharePermit;
    private boolean screenShareTouch;
    private PhoneUpdates updates;
    private boolean controlsBusy;

    @Override public void onCreate(Bundle saved) {
        super.onCreate(saved);
        store = new AccountStore(this);
        buildHome();
        requestRefresh(true);
    }

    @Override protected void onDestroy() {
        updates.close();
        clearRecovery();
        cancelPendingScreenShare();
        destroyed = true;
        generation.incrementAndGet();
        WORK.execute(this::cancelRenewal);
        super.onDestroy();
    }

    @Override protected void onResume() {
        super.onResume();
        updates.foreground(true);
        inviteForeground = true;
        inviteHandler.post(pollInvite);
    }

    @Override protected void onPause() {
        inviteForeground = false;
        inviteHandler.removeCallbacks(pollInvite);
        showScreenInvitation(null, null);
        updates.foreground(false);
        super.onPause();
    }

    @Override protected void onPostResume() {
        super.onPostResume();
        boolean reconnect = DesktopRecovery.consume(recoveryTicket);
        String owner = recoveryOwner;
        AccountDirectory.Peer peer = recoveryPeer;
        clearRecovery();
        if (reconnect && owner != null && peer != null) connect(owner, peer, true);
    }

    private void clearRecovery() {
        DesktopRecovery.consume(recoveryTicket);
        recoveryTicket = null;
        recoveryOwner = null;
        recoveryPeer = null;
    }

    private void buildHome() {
        ScrollView scroll = new ScrollView(this);
        scroll.setFillViewport(true);
        content = new LinearLayout(this);
        content.setOrientation(LinearLayout.VERTICAL);
        content.setPadding(dp(22), dp(26), dp(22), dp(18));
        content.setBackground(new GradientDrawable(GradientDrawable.Orientation.TOP_BOTTOM,
                new int[] {0xffe0edff, 0xfff7fbff}));
        scroll.addView(content);
        setContentView(scroll);

        TextView title = text("我的设备", 26);
        title.setTypeface(Typeface.DEFAULT, Typeface.BOLD);
        content.addView(title);
        content.addView(text("DirectDesk  v" + BuildConfig.VERSION_NAME, 12));
        status = text("", 15);
        status.setAccessibilityLiveRegion(TextView.ACCESSIBILITY_LIVE_REGION_POLITE);
        status.setPadding(0, dp(16), 0, dp(10));
        content.addView(status);
        cards = new LinearLayout(this);
        cards.setOrientation(LinearLayout.VERTICAL);
        content.addView(cards);
        login = button("登录这台手机", this::beginLogin);
        refresh = button("刷新设备", () -> requestRefresh(false));
        Button lan = button("局域网设备", () -> startActivity(new Intent(this, PcView.class)));
        Button inbox = button("已接收文件", this::showReceivedFiles);
        Button settings = button("设置", this::showSettings);
        updateButton = button("检查更新", () -> updates.clicked());
        updates = new PhoneUpdates(this, updateButton, settings);
        logout = button("退出本机账号", this::logout);
        cancel = button("取消", this::cancel);
        screenShare = button("共享手机画面", this::chooseScreenViewer);
        screenShare.setVisibility(Button.GONE);
        screenInvite = button("接受画面共享邀请", this::openScreenInvitation);
        screenInvite.setVisibility(Button.GONE);
        content.addView(screenInvite, content.indexOfChild(cards));
        for (Button button : new Button[] {login, refresh, lan, inbox, screenShare, settings, logout, cancel}) content.addView(button);
        cancel.setVisibility(Button.GONE);
    }

    private void showSettings() {
        LinearLayout fields = new LinearLayout(this);
        fields.setOrientation(LinearLayout.VERTICAL);
        fields.setPadding(dp(22), dp(10), dp(22), 0);
        fields.addView(text("DirectDesk  v" + BuildConfig.VERSION_NAME, 14));
        fields.addView(updateButton);
        fields.addView(button("远程触控权限", this::openTouchSettings));
        AlertDialog dialog = new AlertDialog.Builder(this).setTitle("设置").setView(fields)
                .setPositiveButton("关闭", null).create();
        dialog.setOnDismissListener(ignored -> fields.removeView(updateButton));
        dialog.show();
    }

    private void openTouchSettings() {
        new AlertDialog.Builder(this).setTitle("远程触控权限")
                .setMessage("在系统的辅助功能设置中启用「DirectDesk 远程触控」。每次接受电脑邀请时，仍由你选择是否允许触控。")
                .setPositiveButton("打开系统设置", (dialog, answer) -> {
                    try { startActivity(new Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS)); }
                    catch (RuntimeException failure) { status.setText("无法打开系统的辅助功能设置。"); }
                }).setNegativeButton("关闭", null).show();
    }

    private void beginLogin() {
        if (AccountDeployment.nativeLogin()) {
            showPasswordLogin();
            return;
        }
        int op = begin("正在准备登录…");
        WORK.execute(() -> {
            try {
                AccountDirectory.DeviceLogin grant = directory.begin();
                post(op, () -> {
                    status.setText("请在账号验证页核对验证码 " + grant.code);
                    try {
                        startActivity(new Intent(Intent.ACTION_VIEW, Uri.parse(grant.browserUrl)));
                    } catch (RuntimeException error) {
                        generation.incrementAndGet();
                        signedOut("无法打开账号验证页。");
                    }
                });
                scheduleLogin(op, grant);
            } catch (Exception error) {
                fail(op, "暂时无法打开登录，请重试。");
            }
        });
    }

    private void showPasswordLogin() {
        LinearLayout fields = new LinearLayout(this);
        fields.setOrientation(LinearLayout.VERTICAL);
        fields.setPadding(dp(22), dp(10), dp(22), 0);
        EditText email = new EditText(this);
        email.setHint("邮箱");
        email.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_EMAIL_ADDRESS);
        EditText password = new EditText(this);
        password.setHint("密码");
        password.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD);
        fields.addView(email);
        fields.addView(password);
        AlertDialog dialog = new AlertDialog.Builder(this).setTitle("登录这台手机").setView(fields)
                .setNegativeButton("取消", null).setPositiveButton("登录", null).create();
        dialog.setOnShowListener(ignored -> dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener(button -> {
            String identifier = email.getText().toString().trim();
            String secret = password.getText().toString();
            if (identifier.isEmpty()) { email.setError("请填写邮箱"); return; }
            if (secret.isEmpty()) { password.setError("请填写密码"); return; }
            password.setText("");
            dialog.dismiss();
            int op = begin("正在登录这台手机…");
            WORK.execute(() -> {
                try {
                    if (!active(op)) return;
                    AccountDirectory.Session accepted = directory.signIn(identifier, secret);
                    if (!active(op)) {
                        try { directory.revoke(accepted); } catch (Exception ignoredError) {}
                        return;
                    }
                    store.save(accepted);
                    session = accepted;
                    refreshRoster(op);
                } catch (Exception error) {
                    report(op, error);
                }
            });
        }));
        dialog.show();
    }

    private void scheduleLogin(int op, AccountDirectory.DeviceLogin grant) {
        WORK.schedule(() -> {
            if (!active(op)) return;
            try {
                AccountDirectory.Session accepted;
                try {
                    accepted = directory.poll(grant);
                } catch (java.net.SocketTimeoutException | java.net.UnknownHostException error) {
                    scheduleLogin(op, grant);
                    return;
                }
                if (!active(op)) return;
                if (accepted == null) {
                    scheduleLogin(op, grant);
                    return;
                }
                store.save(accepted);
                session = accepted;
                refreshRoster(op);
            } catch (Exception error) {
                report(op, error);
            }
        }, grant.interval, TimeUnit.SECONDS);
    }

    private void requestRefresh(boolean restore) {
        int op = begin(restore ? "正在恢复账号…" : "正在读取设备…");
        WORK.execute(() -> {
            try {
                if (restore) session = store.load();
                if (!active(op)) return;
                if (session == null) {
                    post(op, () -> signedOut("登录后可连接同账号的电脑。"));
                    return;
                }
                refreshRoster(op);
            } catch (Exception error) {
                report(op, error);
            }
        });
    }

    private void refreshRoster(int op) {
        if (destroyed || !active(op)) return;
        try {
            showRoster(op);
        } catch (Exception error) {
            if (destroyed || !active(op)) return;
            if (session == null || !(error instanceof IOException) || error instanceof AccountDirectory.SignInRequired) {
                report(op, error);
                return;
            }
            fail(op, "暂时无法读取设备，手机会自动重试。");
            cancelRenewal();
            long delay = AccountDirectory.renewalRetryDelay(networkAuthorizedUntil, System.currentTimeMillis());
            renewal = WORK.schedule(() -> {
                renewal = null;
                refreshRoster(op);
            }, delay, TimeUnit.MILLISECONDS);
        }
    }

    private void showRoster(int op) throws Exception {
        ensureSession();
        AccountDirectory.Roster roster;
        try {
            roster = directory.devices(session);
        } catch (AccountDirectory.AccessRejected expired) {
            if (!active(op)) return;
            // The directory can lag behind a successful token exchange.
            // A repeated rejection must not consume another refresh grant.
            if (session.access.equals(rosterRenewedAccess)) throw expired;
            renew();
            roster = directory.devices(session);
        }
        if (!active(op)) return;
        rosterRenewedAccess = null;
        AccountDirectory.Roster validated = roster;
        post(op, () -> render(validated, "", "正在接入账号网络…"));
        String local = startAuthorizedNetwork();
        scheduleRenewal();
        post(op, () -> render(validated, local, "选择一台在线电脑。"));
    }

    private void ensureSession() throws Exception {
        if (session == null) throw new AccountDirectory.SignInRequired();
        if (session.ownerPending) {
            renew();
            return;
        }
        if (session.owner.isEmpty() && session.expiresAt > System.currentTimeMillis()) {
            try {
                saveSession(directory.confirm(session));
            } catch (AccountDirectory.AccessRejected expired) {
                renew();
                return;
            }
        }
        if (System.currentTimeMillis() >= session.renewalAt()) renew();
    }

    private void renew() throws Exception {
        AccountDirectory.Session rotated = directory.renew(session);
        rosterRenewedAccess = rotated.access;
        if (rotated != session) saveSession(rotated);
        saveSession(directory.confirm(session));
    }

    private void saveSession(AccountDirectory.Session next) throws Exception {
        session = next;
        store.save(next);
    }

    private String startAuthorizedNetwork() throws Exception {
        if (session == null || session.ownerPending || session.owner.isEmpty()) throw new AccountDirectory.SignInRequired();
        if (session.expiresAt <= System.currentTimeMillis()) {
            if (session.refresh.isEmpty()) throw new AccountDirectory.SignInRequired();
            throw new IOException("正在续期账号授权，请稍后重试。");
        }
        String local = DesktopConnection.startNetwork(this, session);
        networkAuthorizedUntil = session.expiresAt;
        return local;
    }

    private void cancelRenewal() {
        if (renewal != null) renewal.cancel(false);
        renewal = null;
    }

    private void scheduleRenewal() {
        cancelRenewal();
        if (destroyed || session == null) return;
        // With no refresh grant, renewalAt() is the expiry and ensureSession()
        // will report sign-in required without contacting the token endpoint.
        long delay = Math.max(0L, session.renewalAt() - System.currentTimeMillis());
        AccountDirectory.Session expected = session;
        renewal = WORK.schedule(() -> keepSession(expected), delay, TimeUnit.MILLISECONDS);
    }

    private void keepSession(AccountDirectory.Session expected) {
        renewal = null;
        if (destroyed || session != expected) return;
        int op = generation.get();
        try {
            ensureSession();
            if (!active(op) || destroyed) return;
            startAuthorizedNetwork();
            scheduleRenewal();
        } catch (AccountDirectory.SignInRequired expired) {
            report(op, expired);
        } catch (Exception transientFailure) {
            long now = System.currentTimeMillis();
            if (networkAuthorizedUntil != 0 && networkAuthorizedUntil <= now) {
                PhoneNetwork.stop();
                networkAuthorizedUntil = 0;
            }
            AccountDirectory.Session retry = session;
            if (active(op) && !destroyed && retry != null) {
                long delay = AccountDirectory.renewalRetryDelay(networkAuthorizedUntil, now);
                renewal = WORK.schedule(() -> keepSession(retry), delay, TimeUnit.MILLISECONDS);
            }
        }
    }

    private void render(AccountDirectory.Roster roster, String local, String message) {
        cards.removeAllViews();
        screenViewers.clear();
        showScreenInvitation(null, null);
        screenShareOwner = roster.owner;
        for (AccountDirectory.Peer peer : roster.peers) {
            if (peer.address.equals(local)) continue;
            if (!local.isEmpty() && peer.online && peer.windows) screenViewers.add(peer);
            Button card = button(peer.name + (peer.online ? "   在线" : "   离线"), () -> connect(roster.owner, peer, false));
            card.setEnabled(!local.isEmpty() && peer.online);
            LinearLayout row = new LinearLayout(this);
            row.addView(card, new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
            if (card.isEnabled()) {
                row.addView(button("发送文件", () -> pickFile(roster.owner, peer)),
                        new LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT));
            }
            cards.addView(row);
        }
        status.setText(cards.getChildCount() == 0 ? "当前账号下暂无其他 DirectDesk 设备。" : message);
        updateControls(true, local.isEmpty());
    }

    private void chooseScreenViewer() {
        if (PhoneScreenShare.active()) {
            new AlertDialog.Builder(this).setTitle("正在共享手机画面")
                    .setPositiveButton("停止共享", (dialog, which) -> {
                        stopService(new Intent(this, PhoneScreenShare.class));
                        status.setText("共享已停止。");
                    }).setNegativeButton("返回", null).show();
            return;
        }
        if (controlsBusy || screenSharePermit != 0) return;
        if (screenViewers.isEmpty()) {
            status.setText("当前暂无在线接收电脑，请先刷新设备。");
            return;
        }
        List<AccountDirectory.Peer> viewers = new ArrayList<>(screenViewers);
        String owner = screenShareOwner;
        String[] names = new String[viewers.size()];
        for (int i = 0; i < names.length; i++) names[i] = viewers.get(i).name;
        new AlertDialog.Builder(this).setTitle("先在电脑上选择这台手机，再选接收电脑")
                .setItems(names, (dialog, index) -> prepareScreenShare(owner, viewers.get(index), null, false))
                .setNegativeButton("取消", null).show();
    }

    private void checkScreenInvitation() {
        if (!inviteForeground || destroyed) return;
        inviteHandler.postDelayed(pollInvite, 1500);
        if (inviteChecking || screenShareOwner == null || screenViewers.isEmpty() || controlsBusy ||
                screenSharePermit != 0 || PhoneScreenShare.active()) return;
        AccountDirectory.Peer viewer = screenViewers.get(nextInviteViewer % screenViewers.size());
        nextInviteViewer = (nextInviteViewer + 1) % screenViewers.size();
        String owner = screenShareOwner;
        int op = generation.get();
        inviteChecking = true;
        SCREEN_INVITES.execute(() -> {
            String offer = PhoneNetwork.screenShareInvitation(viewer.id);
            runOnUiThread(() -> {
                inviteChecking = false;
                if (!inviteForeground || !active(op) || !owner.equals(screenShareOwner)) return;
                if (offer != null && !offer.isEmpty()) showScreenInvitation(viewer, offer);
                else if (invitedViewer != null && viewer.id.equals(invitedViewer.id)) showScreenInvitation(null, null);
            });
        });
    }

    private void showScreenInvitation(AccountDirectory.Peer viewer, String offer) {
        invitedViewer = viewer;
        invitation = offer;
        if (viewer != null) screenInvite.setText("共享画面给「" + viewer.name + "」");
        screenInvite.setVisibility(viewer == null ? Button.GONE : Button.VISIBLE);
    }

    private void openScreenInvitation() {
        if (invitedViewer == null || screenShareOwner == null || controlsBusy || screenSharePermit != 0 ||
                PhoneScreenShare.active()) return;
        AccountDirectory.Peer viewer = invitedViewer;
        String offer = invitation;
        String owner = screenShareOwner;
        showScreenInvitation(null, null);
        AlertDialog.Builder dialog = new AlertDialog.Builder(this)
                .setTitle("共享给「" + viewer.name + "」")
                .setNeutralButton("取消", null)
                .setNegativeButton("仅查看画面", (view, answer) -> prepareScreenShare(owner, viewer, offer, false));
        if (PhoneTouchService.available()) {
            dialog.setMessage("允许触控后，这台电脑可点击或滑动当前亮屏且未锁定的手机。你可以随时停止共享。")
                    .setPositiveButton("允许触控", (view, answer) -> prepareScreenShare(owner, viewer, offer, true));
        } else {
            dialog.setMessage("可共享画面。需要接受电脑触控时，可以先在系统辅助功能设置中授权。")
                    .setPositiveButton("设置触控", (view, answer) -> openTouchSettings());
        }
        dialog.show();
    }

    private void prepareScreenShare(String owner, AccountDirectory.Peer viewer, String offer, boolean allowTouch) {
        if (controlsBusy || screenSharePermit != 0 || PhoneScreenShare.active()) return;
        int op = begin("正在核对接收电脑…");
        WORK.execute(() -> {
            try {
                ensureSession();
                if (!active(op)) return;
                if (!owner.equals(session.owner)) throw new AccountDirectory.SignInRequired();
                startAuthorizedNetwork();
                scheduleRenewal();
                if (!active(op)) return;
                long permit = PhoneNetwork.prepareScreenShare(viewer.id, offer);
                if (permit == 0) {
                    fail(op, offer == null ? "未能确认接收电脑，请刷新设备。" : "邀请已结束，请在电脑重新选择手机。");
                    return;
                }
                runOnUiThread(() -> {
                    if (!active(op) || isFinishing()) {
                        PhoneNetwork.stopScreenShare(permit);
                        return;
                    }
                    screenSharePermit = permit;
                    screenShareViewer = viewer.name;
                    try {
                        MediaProjectionManager manager = getSystemService(MediaProjectionManager.class);
                        screenShareTouch = allowTouch && PhoneTouchService.available();
                        Intent prompt = screenShareTouch && android.os.Build.VERSION.SDK_INT >= 34
                                ? manager.createScreenCaptureIntent(MediaProjectionConfig.createConfigForDefaultDisplay())
                                : manager.createScreenCaptureIntent();
                        startActivityForResult(prompt, CONSENT_SHARE);
                    } catch (RuntimeException failure) {
                        cancelPendingScreenShare();
                        fail(op, "无法打开系统共享确认页面。");
                    }
                });
            } catch (Exception failure) { report(op, failure); }
        });
    }

    private void cancelPendingScreenShare() {
        if (screenSharePermit != 0) PhoneNetwork.stopScreenShare(screenSharePermit);
        screenSharePermit = 0;
        screenShareViewer = null;
        screenShareTouch = false;
    }

    private void connect(String owner, AccountDirectory.Peer peer, boolean reconnect) {
        connect(owner, peer, reconnect, null);
    }

    private void pickFile(String owner, AccountDirectory.Peer peer) {
        if (controlsBusy || filePeer != null) return;
        fileOwner = owner;
        filePeer = peer;
        Intent picker = new Intent(Intent.ACTION_OPEN_DOCUMENT).addCategory(Intent.CATEGORY_OPENABLE).setType("*/*");
        try {
            startActivityForResult(picker, PICK_FILE);
        } catch (RuntimeException failure) {
            fileOwner = null;
            filePeer = null;
            status.setText("未能打开系统文件选择器。");
        }
    }

    @Override protected void onActivityResult(int request, int result, Intent data) {
        super.onActivityResult(request, result, data);
        if (request == CONSENT_SHARE) {
            long permit = screenSharePermit;
            String viewer = screenShareViewer;
            boolean allowTouch = screenShareTouch;
            screenSharePermit = 0;
            screenShareViewer = null;
            screenShareTouch = false;
            if (permit == 0) return;
            updateControls(true, false);
            if (result != RESULT_OK || data == null) {
                PhoneNetwork.stopScreenShare(permit);
                status.setText("已取消共享。");
                return;
            }
            Intent start = new Intent(this, PhoneScreenShare.class).putExtra(PhoneScreenShare.EXTRA_CONSENT, data)
                    .putExtra(PhoneScreenShare.EXTRA_PERMIT, permit).putExtra(PhoneScreenShare.EXTRA_VIEWER, viewer)
                    .putExtra(PhoneScreenShare.EXTRA_TOUCH, allowTouch);
            try {
                if (android.os.Build.VERSION.SDK_INT >= 26) startForegroundService(start);
                else startService(start);
                status.setText("已确认共享，请在接收电脑查看画面。");
            } catch (RuntimeException failure) {
                PhoneNetwork.stopScreenShare(permit);
                status.setText("系统未能启动共享。");
            }
            return;
        }
        if (request == SAVE_RECEIVED) {
            File selected = exportFile;
            exportFile = null;
            Uri location = data == null ? null : data.getData();
            if (result == RESULT_OK && selected != null && location != null && "content".equals(location.getScheme())) {
                new Thread(() -> exportReceivedFile(selected, location), "DirectDeskFileExport").start();
            }
            return;
        }
        if (request != PICK_FILE) return;
        String owner = fileOwner;
        AccountDirectory.Peer peer = filePeer;
        fileOwner = null;
        filePeer = null;
        Uri uri = data == null ? null : data.getData();
        if (result == RESULT_OK && owner != null && peer != null && uri != null &&
                "content".equals(uri.getScheme())) connect(owner, peer, false, uri);
    }

    private void showReceivedFiles() {
        File root = new File(getNoBackupFilesDir(), "account-network/received");
        List<File> files = new ArrayList<>();
        File[] dirs = root.listFiles(file -> file.isDirectory() && file.getName().matches("file-[0-9]+"));
        if (dirs != null) {
            for (File dir : dirs) {
                File[] children = dir.listFiles(File::isFile);
                if (children != null) for (File file : children) files.add(file);
            }
        }
        files.sort((left, right) -> Long.compare(right.lastModified(), left.lastModified()));
        if (files.isEmpty()) {
            new AlertDialog.Builder(this).setTitle("已接收文件").setMessage("没有已接收的文件。")
                    .setPositiveButton("关闭", null).show();
            return;
        }
        CharSequence[] names = new CharSequence[files.size()];
        for (int i = 0; i < files.size(); i++) names[i] = files.get(i).getName();
        new AlertDialog.Builder(this).setTitle("选择要另存的文件").setItems(names, (dialog, which) -> {
            exportFile = files.get(which);
            Intent picker = new Intent(Intent.ACTION_CREATE_DOCUMENT).addCategory(Intent.CATEGORY_OPENABLE)
                    .setType("application/octet-stream").putExtra(Intent.EXTRA_TITLE, exportFile.getName());
            try {
                startActivityForResult(picker, SAVE_RECEIVED);
            } catch (RuntimeException failure) {
                exportFile = null;
                status.setText("未能打开系统文件选择器。");
            }
        }).setNegativeButton("关闭", null).show();
    }

    private void exportReceivedFile(File source, Uri target) {
        String message;
        try (FileInputStream input = new FileInputStream(source);
             OutputStream output = getContentResolver().openOutputStream(target, "wt")) {
            if (output == null) throw new IOException();
            byte[] buffer = new byte[64 * 1024];
            int count;
            while ((count = input.read(buffer)) >= 0) output.write(buffer, 0, count);
            message = "已保存到所选位置。";
        } catch (IOException | RuntimeException failure) {
            message = "未能另存。原文件仍在已接收文件中。";
        }
        String result = message;
        runOnUiThread(() -> { if (!destroyed) status.setText(result); });
    }

    private void connect(String owner, AccountDirectory.Peer peer, boolean reconnect, Uri file) {
        int op = begin((reconnect ? "正在重新连接 " : "正在连接 ") + peer.name + "…");
        WORK.execute(() -> {
            try {
                ensureSession();
                if (!active(op)) return;
                if (!owner.equals(session.owner)) throw new AccountDirectory.SignInRequired();
                startAuthorizedNetwork();
                scheduleRenewal();
                if (!active(op)) return;
                Intent stream = DesktopConnection.prepare(this, store, owner, peer, !reconnect, () -> active(op),
                        code -> post(op, () -> status.setText("首次配对。请在 " + peer.name + " 上输入 " + code)));
                if (stream != null) post(op, () -> {
                    updateControls(true, false);
                    status.setText("选择一台在线电脑。");
                    recoveryTicket = DesktopRecovery.arm();
                    recoveryOwner = owner;
                    recoveryPeer = peer;
                    stream.putExtra(DesktopRecovery.EXTRA_TICKET, recoveryTicket);
                    stream.putExtra(DesktopIncomingFiles.EXTRA_PEER, peer.id);
                    if (file != null) {
                        stream.putExtra(DesktopFileSend.EXTRA_FILE_PEER, peer.id);
                        stream.setClipData(ClipData.newRawUri("DirectDesk", file));
                        stream.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION);
                    }
                    try {
                        startActivity(stream);
                    } catch (RuntimeException failure) {
                        clearRecovery();
                        fail(op, "无法打开远程画面，请重试。");
                    }
                });
            } catch (Exception error) {
                report(op, error);
            }
        });
    }

    private void logout() {
        cancelPendingScreenShare();
        stopService(new Intent(this, PhoneScreenShare.class));
        int op = begin("正在退出账号…");
        WORK.execute(() -> {
            try {
                cancelRenewal();
                AccountDirectory.Session previous = session;
                store.clearSession();
                session = null;
                rosterRenewedAccess = null;
                PhoneNetwork.stop();
                networkAuthorizedUntil = 0;
                boolean revoked = true;
                try { directory.revoke(previous); } catch (Exception ignored) { revoked = false; }
                String message = revoked ? "本机已退出登录。" : "本机已退出，账号服务暂时无法确认注销。";
                post(op, () -> signedOut(message));
            } catch (IOException error) {
                fail(op, "退出本机账号失败，请重试。");
            }
        });
    }

    private void cancel() {
        clearRecovery();
        cancelPendingScreenShare();
        generation.incrementAndGet();
        cards.removeAllViews();
        updateControls(login.getVisibility() != Button.VISIBLE, false);
        status.setText("操作已取消。");
    }

    private void report(int op, Exception error) {
        if (error instanceof AccountDirectory.SignInRequired) {
            if (active(op)) {
                cancelRenewal();
                session = null;
                rosterRenewedAccess = null;
                PhoneNetwork.stop();
                networkAuthorizedUntil = 0;
                try { store.clearSession(); } catch (IOException ignored) { }
            }
            post(op, () -> signedOut("账号授权已到期，请重新登录。"));
        } else {
            // Only display messages owned by DirectDesk instead of HTTP URLs or provider responses.
            String errorText = error instanceof IOException && error.getMessage() != null
                    && error.getMessage().matches("[\\p{IsHan}0-9·，。！： ]{1,80}")
                    ? error.getMessage() : "操作未完成，请刷新设备后重试。";
            fail(op, errorText);
        }
    }

    private void fail(int op, String message) {
        post(op, () -> {
            status.setText(message);
            updateControls(session != null, false);
        });
    }

    private void signedOut(String message) {
        cards.removeAllViews();
        screenViewers.clear();
        showScreenInvitation(null, null);
        screenShareOwner = null;
        cancelPendingScreenShare();
        status.setText(message);
        updateControls(false, false);
    }

    private int begin(String message) {
        clearRecovery();
        int next = generation.incrementAndGet();
        controlsBusy = true;
        status.setText(message);
        login.setEnabled(false);
        refresh.setEnabled(false);
        logout.setEnabled(false);
        screenShare.setEnabled(false);
        cancel.setVisibility(Button.VISIBLE);
        return next;
    }

    private boolean active(int op) {
        return generation.get() == op;
    }

    private void post(int op, Runnable callback) {
        runOnUiThread(() -> { if (active(op) && !isFinishing()) callback.run(); });
    }

    private void updateControls(boolean signedIn, boolean busy) {
        controlsBusy = busy;
        login.setVisibility(signedIn ? Button.GONE : Button.VISIBLE);
        login.setEnabled(!busy);
        refresh.setVisibility(signedIn ? Button.VISIBLE : Button.GONE);
        refresh.setEnabled(!busy);
        logout.setVisibility(signedIn ? Button.VISIBLE : Button.GONE);
        logout.setEnabled(!busy);
        screenShare.setVisibility(signedIn ? Button.VISIBLE : Button.GONE);
        screenShare.setEnabled(!busy);
        cancel.setVisibility(busy ? Button.VISIBLE : Button.GONE);
    }

    private TextView text(String value, int size) {
        TextView view = new TextView(this);
        view.setText(value);
        view.setTextSize(size);
        view.setTextColor(0xff142f50);
        return view;
    }

    private Button button(String label, Runnable action) {
        Button button = new Button(this);
        button.setText(label);
        button.setAllCaps(false);
        button.setTextColor(ColorStateList.valueOf(0xff163957));
        GradientDrawable surface = new GradientDrawable();
        surface.setColor(0xfff8fbff);
        surface.setCornerRadius(dp(14));
        surface.setStroke(dp(1), 0xffc6d8ee);
        button.setBackground(surface);
        LinearLayout.LayoutParams layout = new LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.WRAP_CONTENT);
        layout.bottomMargin = dp(10);
        button.setLayoutParams(layout);
        button.setMinHeight(dp(48));
        button.setOnClickListener(view -> {
            if (!controlsBusy || button == cancel) action.run();
        });
        return button;
    }

    private int dp(int size) {
        return Math.round(size * getResources().getDisplayMetrics().density);
    }
}
