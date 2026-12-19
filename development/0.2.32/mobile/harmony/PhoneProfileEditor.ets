import { common } from '@kit.AbilityKit';
import { PhotoCropButton } from './PhotoCropButton';
import { fileIo as fs } from '@kit.CoreFileKit';
import { util } from '@kit.ArkTS';
import { cryptoFramework } from '@kit.CryptoArchitectureKit';
import { AppColors } from '../common/Theme';

import { profileFields, getProfileValue, writeProfileField } from './AccountFields';

interface SavedProfile { nickname: string; avatar: string; }

function profileFile(dir: string, owner: string): string {
  const md = cryptoFramework.createMd('SHA256');
  md.updateSync({ data: new util.TextEncoder().encodeInto(owner) });
  const key = Array.from(md.digestSync().data).map((b: number) => b.toString(16).padStart(2, '0')).join('');
  return dir + '/profile-' + key + '.json';
}

@Component
export struct PhoneProfileEditor {
  @Prop @Watch('loadProfile') owner: string = '';
  @State private nickname: string = '';
  @State private avatar: string = '';
  @State private editing: boolean = false;
  @State private draftName: string = '';
  @State private draftAvatar: string = '';
  @State private status: string = '';
  private generation: number = 0;
  private ctx(): common.UIAbilityContext { return this.getUIContext().getHostContext() as common.UIAbilityContext; }
  private syncTimer: number = -1;
  private lastShared: string = '';
  aboutToAppear(): void {
    this.loadProfile();
    this.syncTimer = setInterval(() => {
      if (!this.owner || this.editing) return;
      try {
        const shared = getProfileValue(profileFields(this.ctx().filesDir,this.owner),'profile');
        if (shared && shared !== this.lastShared) this.loadProfile();
      } catch {}
    },5000);
  }
  aboutToDisappear(): void { this.generation++; clearInterval(this.syncTimer); }

  private loadProfile(): void {
    this.generation++;
    this.editing = false;
    this.nickname = '';
    this.avatar = '';
    this.draftAvatar = '';
    this.draftName = '';
    this.status = '';
    if (!this.owner) return;
    try {
      const path = profileFile(this.ctx().filesDir, this.owner);
      const shared = getProfileValue(profileFields(this.ctx().filesDir,this.owner),'profile');
      this.lastShared = shared;
      if (!shared && !fs.accessSync(path)) return;
      if (!shared && fs.statSync(path).size > 160000) throw new Error('size');
      const p = JSON.parse(shared || fs.readTextSync(path)) as SavedProfile;
      if (typeof p.nickname !== 'string' || p.nickname.length > 40 || typeof p.avatar !== 'string' ||
        (p.avatar && !p.avatar.startsWith('data:image/jpeg;base64,'))) throw new Error('profile');
      if (!shared) writeProfileField(this.ctx().filesDir,this.owner,'profile',JSON.stringify(p),true);
      this.nickname = p.nickname;
      this.avatar = p.avatar;
    } catch { this.status = '本机资料读取失败。'; }
  }
  private save(): void {
    if (!this.owner) return;
    const name = this.draftName.trim();
    if (name.length < 1 || name.length > 40 || /[\u0000-\u001f\u007f]/.test(name)) {
      this.status = '请输入 1 至 40 个字符的昵称。'; return;
    }
    try {
      const data: SavedProfile = { nickname:name, avatar:this.draftAvatar };
      const serialized = JSON.stringify(data);
      writeProfileField(this.ctx().filesDir,this.owner,'profile',serialized);
      this.lastShared = serialized;
      this.nickname = name; this.avatar = this.draftAvatar; this.editing = false; this.status = '';
    } catch { this.status = '未能保存，本次修改仍在编辑框中。'; }
  }
  @Builder
  portrait(value: string) {
    if (value) {
      Image(value).objectFit(ImageFit.Cover).width(44).height(44).borderRadius(22)
    } else {
      Text(this.nickname ? this.nickname.substring(0,1) : '我').fontColor(Color.White).fontSize(18)
        .textAlign(TextAlign.Center).width(44).height(44).borderRadius(22).backgroundColor('#5364A1')
    }
  }
  build() {
    Column({space:8}) {
      Row({space:12}) {
        this.portrait(this.editing ? this.draftAvatar : this.avatar)
        Text(this.nickname || '我的账号').fontSize(16).fontWeight(FontWeight.Medium)
          .fontColor('#152E49').layoutWeight(1).maxLines(1).textOverflow({overflow:TextOverflow.Ellipsis})
        if (!this.editing) {
          Button('编辑资料').id('phoneEditProfile').buttonStyle(ButtonStyleMode.TEXTUAL)
            .borderRadius(10).onClick(() => {
              this.draftName = this.nickname; this.draftAvatar = this.avatar; this.editing = true; this.status = '';
            })
        }
      }.width('100%')
      if (this.editing) {
        TextInput({text:this.draftName,placeholder:'昵称'}).id('phoneNickname').maxLength(40).borderRadius(10)
          .onChange((s: string) => { this.draftName = s; })
        Row({space:6}) {
          PhotoCropButton({avatar:true,onAccept:async (data:ArrayBuffer)=>{
            if (!this.editing || !this.owner || data.byteLength>110000) throw new Error('avatar');
            this.draftAvatar='data:image/jpeg;base64,'+new util.Base64Helper().encodeToStringSync(new Uint8Array(data));
          }})
          Button('取消').buttonStyle(ButtonStyleMode.TEXTUAL).onClick(() => {
            this.generation++; this.editing = false; this.status = '';
          })
          Button('保存').id('phoneSaveProfile').onClick(() => { this.save(); })
        }
        Text('同账号电脑联网后可同步昵称与头像。').fontSize(12).fontColor('#425D79')
      }
      if (this.status) { Text(this.status).fontSize(13).fontColor('#425D79') }
    }.width('100%').padding(10).borderRadius(14).backgroundColor('#FFFFFF')
  }
}
