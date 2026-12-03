# DirectDesk Windows 客户端

这里发布 DirectDesk 的 Windows 11 x64 安装包。控制端和被控端使用同一个 MSI。第一次安装时，在两台电脑分别打开最新版本的发布页，在 Assets 中下载名称以 `-win-x64.msi` 结尾的安装包。[查看最新版本](https://github.com/Jaythschild/DirectDesk-Releases/releases/latest)

安装后，在两台电脑的「我的设备」中登录同一个账号。在被控端开启账号共享，从控制端选择该电脑，首次连接时在被控端确认配对。

发布页提供各版本的变更说明、安装包 SHA-256 和开源组件的对应源码或获取说明。可以在 PowerShell 中运行 `Get-FileHash <安装包路径> -Algorithm SHA256`，把结果与同一版本公布的 SHA-256 比对。[查看全部版本](https://github.com/Jaythschild/DirectDesk-Releases/releases)
