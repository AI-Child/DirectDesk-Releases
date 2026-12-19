import { common } from '@kit.AbilityKit';
import { window } from '@kit.ArkUI';
import { preferences } from '@kit.ArkData';

export function wantsDebugAwake(ctx:common.Context):boolean {
  try { return preferences.getPreferencesSync(ctx,{name:'directdesk_display'}).getSync('debugAwake',false) as boolean; }
  catch { return false; }
}
@Component
export struct DebugAwakeSwitch {
  @State enabledHere:boolean = false;
  @State saving:boolean = false;
  @State note:string = '';
  private context():common.UIAbilityContext { return this.getUIContext().getHostContext() as common.UIAbilityContext; }
  aboutToAppear():void { this.enabledHere = wantsDebugAwake(this.context()); }
  private async change(value:boolean):Promise<void> {
    if (this.saving || value === this.enabledHere) return;
    this.saving = true;
    const before = this.enabledHere;
    try {
      const win = await window.getLastWindow(this.context());
      const prefs = preferences.getPreferencesSync(this.context(),{name:'directdesk_display'});
      await win.setWindowKeepScreenOn(value);
      try { await prefs.put('debugAwake',value); await prefs.flush(); }
      catch { await win.setWindowKeepScreenOn(before); await prefs.put('debugAwake',before); throw new Error('save'); }
      this.enabledHere = value; this.note = '';
    } catch { this.note = '常亮设置未能保存，请重试。'; }
    finally { this.saving = false; }
  }
  build() {
    Row({space:12}) {
      Column({space:3}) {
        Text('调试时保持亮屏').fontSize(16)
        Text(this.note || 'DirectDesk 在前台时生效').fontSize(12).fontColor('#506980')
      }.alignItems(HorizontalAlign.Start).layoutWeight(1)
      Toggle({type:ToggleType.Switch,isOn:this.enabledHere}).id('phoneDebugAwake')
        .accessibilityText('调试时保持亮屏').enabled(!this.saving).onChange((v:boolean) => { this.change(v); })
    }.width('100%').padding(12).borderRadius(14).backgroundColor('#FFFFFF')
  }
}
