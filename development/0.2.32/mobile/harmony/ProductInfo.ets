export const projectUrl: string = 'https://github.com/AI-Child/DirectDesk-Releases';
export const feedbackUrl: string = projectUrl + '/issues';
export interface PrivacySection { title: string; content: string; }
export const directDeskPrivacy: PrivacySection[] = [
  { title:'账号与同账号设备', content:'登录和设备发现使用 NetBird 账号服务。验证由服务商页面完成；手机使用授权凭据查询账号设备、登记本机，并核对所选电脑。服务商会处理设备标识、网络地址和在线状态。' },
  { title:'远程连接', content:'直连时，连接双方会获知对方的网络地址。无法直连时，连接可能经过中继。桌面画面和声音从电脑传到手机，手机的触控和键盘指令发给所选电脑。启用剪贴板功能会在会话中传送所复制的内容。局域网发现使用本地网络。' },
  { title:'本机资料与权限', content:'本机保存加密登录信息、配对资料与偏好。选头像时通过系统图片选择器读取你选定的图片，缩略图和昵称按账号保存于本机。退出本机账号会清除本机登录授权。' },
  { title:'更新和外部链接', content:'启动和手动检查更新时，手机先向华为应用市场查询可安装的版本，也会在需要时从 GitHub 查询开发预览。打开反馈页面后，由你决定是否公开提交内容。公开反馈请勿附上密码、配对码或私人桌面截图。' },
  { title:'可选功能', content:'扫码使用系统扫码能力。主动使用第三方背景图、上游开发者验证等可选服务时，相关服务会收到相应网络请求。' }
];

