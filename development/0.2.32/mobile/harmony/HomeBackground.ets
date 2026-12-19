import { common } from '@kit.AbilityKit';
import { fileIo as fs } from '@kit.CoreFileKit';
import { fileUri } from '@kit.CoreFileKit';
import { preferences } from '@kit.ArkData';

const key = 'directdeskHomePhoto';
let version = 0;
export async function saveHomeBackground(ctx:common.UIAbilityContext,data:ArrayBuffer):Promise<void> {
  const seq=++version;
  const prefs = await preferences.getPreferences(ctx,'directdesk_display');
  const previous = await prefs.get(key,'') as string;
  if (seq !== version) return;
  const next = previous === 'home-a.jpg' ? 'home-b.jpg' : 'home-a.jpg';
  const path = ctx.filesDir+'/'+next;
  const file = fs.openSync(path,fs.OpenMode.CREATE|fs.OpenMode.WRITE_ONLY|fs.OpenMode.TRUNC);
  try {
    if (fs.writeSync(file.fd,data) !== data.byteLength) throw new Error('图片保存不完整');
    fs.fsyncSync(file.fd);
  } finally { fs.closeSync(file); }
  await prefs.put(key,next); await prefs.flush();
  AppStorage.setOrCreate(key,fileUri.getUriFromPath(path));
}
export async function restoreHomeBackground(ctx:common.UIAbilityContext):Promise<void> {
  ++version;
  const prefs = await preferences.getPreferences(ctx,'directdesk_display');
  await prefs.delete(key); await prefs.flush();
  AppStorage.setOrCreate(key,'');
}
@Component
export struct HomeBackground {
  @StorageLink('directdeskHomePhoto') photo: string = '';
  async aboutToAppear():Promise<void> {
    const ctx = this.getUIContext().getHostContext() as common.UIAbilityContext;
    const seq = version;
    try {
      const prefs = await preferences.getPreferences(ctx,'directdesk_display');
      const name = await prefs.get(key,'') as string;
      if (seq === version && ['home-a.jpg','home-b.jpg'].includes(name) && fs.accessSync(ctx.filesDir+'/'+name)) {
        this.photo = fileUri.getUriFromPath(ctx.filesDir+'/'+name);
      }
    } catch {}
  }
  build() {
    Stack() {
      Column().width('100%').height('100%').linearGradient({angle:152,colors:[['#EFF6FD',0],['#C8DEF2',1]]})
      if (this.photo) { Image(this.photo).width('100%').height('100%').objectFit(ImageFit.Cover).opacity(0.55) }
    }.width('100%').height('100%').hitTestBehavior(HitTestMode.None)
  }
}
