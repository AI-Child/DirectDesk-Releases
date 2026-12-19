import { bundleManager, common } from '@kit.AbilityKit';
import { updateManager } from '@kit.AppGalleryKit';
import { AppColors } from '../common/Theme';
import { comparePhoneVersions, getPhoneRelease, phoneReleasePage } from '../service/network/PhoneRelease';

const marketCheckIntervalMs: number = 300000;
const automaticRetryDelaysMs: number[] = [5000, 15000, 45000];
let lastMarketCheck: number = 0;
enum MarketStatus { Unavailable, Current, UpdateAvailable }
let marketStatus: MarketStatus = MarketStatus.Unavailable;
let pendingMarketCheck: Promise<MarketStatus> | undefined;

async function checkMarketStatus(context: common.UIAbilityContext, manual: boolean): Promise<MarketStatus> {
  if (pendingMarketCheck) return pendingMarketCheck;
  if (!manual && marketStatus !== MarketStatus.Unavailable && Date.now() - lastMarketCheck < marketCheckIntervalMs) {
    return marketStatus;
  }
  const request = updateManager.checkAppUpdate(context)
    .then((result: updateManager.CheckUpdateResult): MarketStatus => {
      if (result.updateAvailable === updateManager.UpdateAvailableCode.LATER_VERSION_EXIST) return MarketStatus.UpdateAvailable;
      if (result.updateAvailable === updateManager.UpdateAvailableCode.LATER_VERSION_NOT_EXIST) return MarketStatus.Current;
      return MarketStatus.Unavailable;
    }).catch((): MarketStatus => MarketStatus.Unavailable);
  pendingMarketCheck = request;
  try {
    marketStatus = await request;
    if (marketStatus !== MarketStatus.Unavailable) lastMarketCheck = Date.now();
    return marketStatus;
  } finally { pendingMarketCheck = undefined; }
}

@Component
export struct PhoneUpdateButton {
  @Prop compact: boolean = false;
  @State private version: string = '';
  @State private checking: boolean = false;
  @State private newer: boolean = false;
  @Prop deviceStatus: string = '';
  private visible: boolean = false;
  private buildCode: number = 0;
  private automaticGeneration: number = 0;
  private retryTimer: number = -1;

  aboutToAppear(): void {
    this.visible = true;
    this.newer = marketStatus === MarketStatus.UpdateAvailable;
    const generation = ++this.automaticGeneration;
    try {
      const info = bundleManager.getBundleInfoForSelfSync(bundleManager.BundleFlag.GET_BUNDLE_INFO_DEFAULT);
      this.version = info.versionName;
      this.buildCode = info.versionCode;
    } catch { this.version = ''; this.buildCode = 0; }
    if (this.compact && this.buildCode > 0) {
      this.probeAtLaunch(generation, 0);
    }
  }
  private async probeAtLaunch(generation: number, attempt: number): Promise<void> {
    const market = await this.checkMarket(false);
    if (!this.visible || this.automaticGeneration !== generation) return;
    this.newer = market === MarketStatus.UpdateAvailable;
    if (market === MarketStatus.Unavailable && attempt < automaticRetryDelaysMs.length) {
      this.retryTimer = setTimeout(() => {
        this.retryTimer = -1;
        this.probeAtLaunch(generation, attempt + 1);
      }, automaticRetryDelaysMs[attempt]);
    }
  }
  private async checkMarket(manual: boolean): Promise<MarketStatus> {
    try {
      const ctx = this.getUIContext().getHostContext() as common.UIAbilityContext;
      return await checkMarketStatus(ctx, manual);
    } catch { return MarketStatus.Unavailable; }
  }

  private async showMarketUpdate(): Promise<boolean> {
    if (!this.visible) return false;
    try {
      const ctx = this.getUIContext().getHostContext() as common.UIAbilityContext;
      return await updateManager.showUpdateDialog(ctx) === updateManager.ShowUpdateResultCode.SHOW_DIALOG_SUCCESS;
    } catch { return false; }
  }
  aboutToDisappear(): void {
    this.visible = false;
    if (this.retryTimer >= 0) clearTimeout(this.retryTimer);
    this.retryTimer = -1;
  }

  private async openPage(url: string): Promise<void> {
    try {
      const ctx = this.getUIContext().getHostContext() as common.UIAbilityContext;
      await ctx.openLink(url);
    } catch {
      if (this.visible) AlertDialog.show({ title: '页面未能打开', message: '请检查网络后再试。', confirm: { value: '好', action: () => {} } });
    }
  }

  private async check(): Promise<void> {
    if (this.checking) return;
    this.checking = true;
    let market: MarketStatus = MarketStatus.Unavailable;
    try {
      if (!this.buildCode) throw new Error('local');
      market = await this.checkMarket(true);
      if (!this.visible) return;
      this.newer = market === MarketStatus.UpdateAvailable;
      if (this.newer) {
        if (await this.showMarketUpdate() || !this.visible) return;
        AlertDialog.show({ title: '应用市场有可用更新', message: '系统升级页面暂时未能打开。可以从应用市场的更新列表安装，或稍后重试。',
          confirm: { value: '好', action: () => {} } });
        return;
      }
      const latest = await getPhoneRelease();
      if (!this.visible) return;
      const difference = latest.build - this.buildCode;
      const versionOrder = comparePhoneVersions(latest.version, this.version);
      if ((difference <= 0 && versionOrder > 0) || (difference > 0 && versionOrder < 0)) throw new Error('channel');
      const message = '本机版本 ' + this.version + '，公开记录 ' + latest.version + '。';
      if (difference <= 0) {
        const newerLocal = difference < 0 || versionOrder < 0;
        AlertDialog.show({ title: newerLocal ? '本机版本较新' : market === MarketStatus.Current ? '已是最新版本' : '应用市场暂未确认更新状态', message: message,
          confirm: { value: '好', action: () => {} } });
      } else {
        const store = latest.distribution === 'appgallery';
        const url = store ? 'https://appgallery.huawei.com/app/' + latest.appGalleryId : phoneReleasePage(latest.version, latest.build);
        AlertDialog.show({ title: store ? '应用市场暂未向本机提供更新' : '有开发预览 ' + latest.version,
          message: message + (store ? '可以打开应用市场核对本机的可用版本。' : '该版本可以查看发布说明，手机联网安装需要应用市场签名的版本。'),
          primaryButton: { value: '稍后', action: () => {} },
          secondaryButton: { value: store ? '前往应用市场' : '查看发布说明', action: () => { this.openPage(url); } } });
      }
    } catch {
      if (this.visible) AlertDialog.show({ title: market === MarketStatus.Current ? '应用市场暂无更新' : '未能检查更新',
        message: '本机版本 ' + (this.version || '未知') + '。公开发布记录暂时无法核对。',
        confirm: { value: '好', action: () => {} } });
    } finally { this.checking = false; }
  }

  build() {
    if (this.compact) {
      Text('v' + (this.version || '—')).id('phoneHomeVersion').fontSize(11).fontColor('#49637A')
    } else {
    Row({ space: 10 }) {
      Column({ space: 3 }) {
        if (!this.compact) {
          Text('软件版本').fontSize(16).fontWeight(FontWeight.Medium).fontColor(AppColors.TextPrimary)
        }
        Text('DirectDesk  ' + (this.version || '—')).fontSize(14).fontColor(this.compact ? '#425D79' : AppColors.TextSecondary)
        if (this.deviceStatus) {
          Text(this.deviceStatus).fontSize(12).fontColor(this.compact ? '#425D79' : AppColors.TextSecondary)
        }
      }.alignItems(HorizontalAlign.Start).layoutWeight(1)
      Button(this.checking ? '正在检查…' : (this.newer ? '查看更新' : '检查更新'),
        { type: ButtonType.Normal, stateEffect: true })
        .id(this.compact ? 'phoneHomeUpdate' : 'phoneSettingsUpdate')
        .fontSize(14).fontWeight(FontWeight.Medium).fontColor(Color.White)
        .backgroundColor('#4054BF').borderRadius(8).height(44).padding({ left: 16, right: 16 })
        .enabled(!this.checking).onClick(() => { this.check(); })
    }.width('100%').padding(this.compact ? 0 : 12).borderRadius(12)
    .backgroundColor(AppColors.CardBackground)
    }
  }
}
