# DirectDesk 0.2.32 组件源码快照

本目录记录 Windows 内置网络、串流引擎补丁、原生鸿蒙与鸿蒙 4 兼容端的开发进展。它不包含 Windows 桌面外壳、设备签名、账号数据或可安装程序。安装请回到[下载区](../../README.md)。

| 组件 | 本次变化 | 仍需验证 |
| --- | --- | --- |
| 同账号登录 | 鸿蒙端区分读回原会话和实际续期。并发请求共享一次续期，保留账号归属检查和退出时的撤销处理。 | 真实账号跨过授权到期、重启及升级后仍可用。只有短期授权的账号仍可能需要本人验证。 |
| Windows 网络与串流 | 调整直连和中继的切换判断，区分串流往返延迟和后台线路探测，补充建立连接超时后的恢复。 | 跨网络持续串流、多设备并发和实际延迟，尚无稳定 4 毫秒的结论。 |
| 手机控制电脑 | 增加双指缩放、平移、边界约束和缩放后的点击位置换算。 | 折叠屏切换及真实远程输入。 |
| 电脑查看手机 | 继续处理手机共享画面首帧和状态提示。 | 系统授权后的真机画面与输入，含熄屏状态。 |

## 源码与复核

- [Windows 组件来源、上游代码和许可](https://github.com/AI-Child/DirectDesk-Releases/releases/tag/v0.2.31) 中的 `DirectDesk-stream-engine-sources.zip` 包含上游版本说明和基础补丁。此处 `engine-patches/session` 与 `network/embedded` 是开发中的组件。
- [手机源码、依赖和许可](https://github.com/AI-Child/DirectDesk-Releases/releases/tag/harmony-v0.2.31-build.20064) 见 `DirectDesk-0.2.31-mobile-sources.zip`。本目录提供后续开发使用的文本源码，图标及第三方依赖沿用基线包。各上游项目保留原许可。
- `candidate.json` 仅记录开发构建号。正式客户端更新信息位于仓库根目录。使用本目录的构建脚本时，将候选配置作为版本文件参数传入。
- 安装 Node.js 和 DevEco Studio，设置 `DEVECO_SDK_HOME` 指向 SDK 目录后，在此目录运行 `node tests/harmony_phone_login.cjs`。测试使用模拟账号和存储，覆盖并发续期、临时故障、授权撤销和退出。双指手势测试分别使用已应用补丁的鸿蒙工程和 Android SDK。
- `SHA256SUMS.txt` 列出快照文件的 SHA-256。按 Git 原始文件内容核对，注意本地换行转换。
