# DirectDesk

在每台电脑上安装同一款 DirectDesk，用同一账号登录，在「我的设备」选择对方。网络组件已内置，无需另外安装 NetBird。

<!-- directdesk-downloads -->
## 下载 DirectDesk 0.2.33

| 设备 | 下载与更新 | 适用范围 |
| --- | --- | --- |
| Windows 11 x64 | [完整安装包和增量更新](https://github.com/AI-Child/DirectDesk-Releases/releases/tag/v0.2.33) | 首次安装选文件名以 `-win-x64-setup.exe` 结尾的附件。 |
| 原生鸿蒙 ARM64 | [构建 20139 和手机端源码](https://github.com/AI-Child/DirectDesk-Releases/releases/tag/harmony-v0.2.33-build.20139) | GitHub 提供未签名的开发包。已加入华为 AppTest 的用户请通过原测试组更新，无需卸载。 |
| 鸿蒙 4 兼容端 ARM64 | [构建 20139 的测试 APK](https://github.com/AI-Child/DirectDesk-Releases/releases/tag/android-v0.2.33-build.20139) | 需要系统支持安装 Android 应用。 |
<!-- /directdesk-downloads -->

## 首次连接

1. 被控电脑保持开机、联网和唤醒。登录后，确认显示「本机可接入」或「本机已就绪」。以前暂停过接入的设备，可在「更多设置」恢复。
2. 在主控端点对方的设备卡，第一次连接时在被控端核对设备名并批准配对。以后点已配对设备即可连接。要结束会话，关闭对应的远程窗口或在设备列表选「断开设备」。
3. 两台 Windows 电脑之间传文件时，在远程窗口选「发送文件给这台电脑…」，对方确认保存位置后，两端都能看到进度。

## 更新与登录

- Windows 启动时会检查更新，也可以点「更多设置 → 检查更新」。已有版本优先用匹配的增量文件，缺少中间版本时可直接用完整安装包。各版本支持的升级范围见[发布记录](https://github.com/AI-Child/DirectDesk-Releases/releases)。
- 手机版在设置里检查更新。请先看上表的包类型。开发预览包和测试 APK 有不同的签名要求。
- 更新会保留有效登录和已批准的配对。「自动登录」需要账号服务授予续期权限。若只有短期授权，到期后仍需在提示所指的设备上完成验证。
- 在 Windows 上运行 `Get-FileHash <安装包路径> -Algorithm SHA256`，可与同版附件中的校验值核对。

## 开发记录

[0.2.32 开发快照及验证范围](development/0.2.32/) · [问题反馈](https://github.com/AI-Child/DirectDesk-Releases/issues)

开发快照仅供查阅。客户端只从上方分发通道获取更新。
