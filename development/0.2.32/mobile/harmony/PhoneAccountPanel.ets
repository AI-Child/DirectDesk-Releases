import { PhotoCropButton } from './PhotoCropButton';
import { ProfileFields, profileFields, writeProfileField, getProfileValue } from './AccountFields';
import { saveHomeBackground, restoreHomeBackground } from './HomeBackground';
import { connectPhoneNetwork, joinPhoneNetwork, leavePhoneNetwork, phonePaths, PhonePath } from '../service/network/PhoneNetwork';
import { preferences } from '@kit.ArkData';
import { PhoneProfileEditor } from './PhoneProfileEditor';
import { PhoneFileInbox } from './PhoneFileInbox';
import { common } from '@kit.AbilityKit';
import { beginPhoneLogin, checkPhoneLogin, confirmPhoneSession, phoneDevices, PhoneGrant, PhonePeer, PhoneSession, phoneRenewalAt, PHONE_DIRECTORY_AUTH_REJECTED, PHONE_DIRECTORY_FORBIDDEN, phoneLoginIsNative, signInPhone, revokePhoneSession } from '../service/network/PhoneAccount';
import { clearPhoneAccount, currentPhoneSession, savedPhoneAccount, savedPhoneAccountNeedsUnlock, savePhoneAccount } from '../service/network/PhoneAccountStore';
import { verificationPage } from '../service/network/AccountLoginCode';

@Component
export struct PhoneAccountPanel {
  @Link qrMenuOpen: boolean;
  @Prop screenWidth: number = 360;
  @Prop scanSupported: boolean = true;
  showLan: () => void = () => {};
  scanOther: () => void = () => {};
  openPeer: (peer: PhonePeer, active: () => boolean) => Promise<boolean> = async () => false;
  @State private choosingBackground: boolean = false;
  @State private fileInboxOpen: boolean = false;
  @State private sharePreviewOpen: boolean = false;
  @State private aliasId: string = '';
  @State private aliasDraft: string = '';
  @State private aliasNames: Record<string, string> = {};
  @State private paths:Record<string,PhonePath> = {};
  @State private selfId:string = '';
  private localAddress: string = '';
  private presenceTimer: number = -1;
  private readingPresence: boolean = false;
  private offlinePolls: number = 0;
  private nextRepairAt: number = 0;
  private canRepairNetwork(): boolean {
    return this.signedIn && !this.busy && !this.opening && !this.selectedId &&
      !this.fileInboxOpen && !this.sharePreviewOpen;
  }
  private async updatePresence(): Promise<void> {
    const session = this.session;
    const owner = this.ownerId;
    const generation = this.joinGeneration;
    const attempt = this.attempt;
    const idle = this.canRepairNetwork();
    if (!session || !owner || !this.localAddress || this.busy || this.readingPresence || !this.signedIn) return;
    this.readingPresence = true;
    try {
      let verifiedOwner = '';
      const peers = await phoneDevices(session, (value: string) => { verifiedOwner = value; });
      if (this.session !== session || generation !== this.joinGeneration || owner !== verifiedOwner || this.ownerId !== owner) {
        this.offlinePolls = 0;
        return;
      }
      const mine = peers.find((peer: PhonePeer) => peer.address === this.localAddress);
      if (mine && !this.selfId) this.selfId = mine.id;
      const others = peers.filter((peer: PhonePeer) => peer.address !== this.localAddress);
      if (JSON.stringify(others) !== JSON.stringify(this.devices)) {
        this.devices = others;
        this.readAliases();
      }
      // A valid directory session may outlive the native link after the app resumes.
      // Never infer a disconnect from a missing device, a rejected login or a newly assigned IP.
      if (mine && mine.id === this.selfId && mine.online) this.nextRepairAt = 0;
      if (!mine || mine.id !== this.selfId || mine.online || !mine.disconnected ||
          !idle || !this.canRepairNetwork() || attempt !== this.attempt || Date.now() < this.nextRepairAt ||
          session.ownerPending || session.until <= Date.now() + 30000) {
        this.offlinePolls = 0;
        return;
      }
      if (++this.offlinePolls < 2) return;
      this.offlinePolls = 0;
      this.nextRepairAt = Date.now() + 120000;
      this.note = '手机连接已中断，正在重新接入…';
      await leavePhoneNetwork();
      if (this.session !== session || generation !== this.joinGeneration || owner !== this.ownerId ||
          attempt !== this.attempt || !this.canRepairNetwork()) return;
      this.paths = {};
      this.localAddress = '';
      await this.join(session, generation, 5000);
    } catch (error) {
      this.offlinePolls = 0;
      if (this.session !== session || generation !== this.joinGeneration || !this.signedIn) return;
      const failure = error as Error;
      // Preserve selection on a network interruption. A refused account must
      // not leave old peers visible until the next access-token deadline.
      if (failure.name === PHONE_DIRECTORY_AUTH_REJECTED || failure.name === PHONE_DIRECTORY_FORBIDDEN ||
        failure.message === '本机账号需要重新验证。') {
        this.devices = [];
        this.paths = {};
        await this.refresh(failure);
      }
    } finally { this.readingPresence = false; }
  }
  private readingPaths:boolean = false;
  private async updatePaths():Promise<void> {
    if (!this.ownerId || this.readingPaths || !this.signedIn) return;
    const generation=this.epoch;
    this.readingPaths=true;
    try {
      const paths=await phonePaths();
      if(generation===this.epoch) this.paths=paths;
    } catch { if(generation===this.epoch) this.paths={}; }
    finally { this.readingPaths=false; }
  }
  private routeLabel(peer:PhonePeer):string {
    if (!peer.online) return '离线';
    const p=this.paths[peer.id];
    if (!p) return '在线 · 线路待测';
    return (p.route==='P2P'?'直连':'中继')+(p.ms>0?' · '+p.ms+' ms':' · 延迟待测');
  }
  private routeDescription(peer:PhonePeer):string {
    const p=this.paths[peer.id];
    if(!peer.online || !p || p.route!=='Relayed') return this.routeLabel(peer);
    const candidates=p.hasDirectCandidate?'已发现直连候选':'暂无已协商的直连候选';
    const stun=p.stunChecked>0?'，公网地址探测应答 '+p.stunAnswered+'/'+p.stunChecked:'';
    return this.routeLabel(peer)+'，'+candidates+stun;
  }
  private profileTimer: number = -1;
  private readAliases(): void {
    if (!this.ownerId) return;
    let fields:ProfileFields;
    try { fields = profileFields(this.ctx().filesDir, this.ownerId); }
    catch { return; }
    const names: Record<string,string> = {};
    this.devices.forEach((peer: PhonePeer) => { names[peer.id] = getProfileValue(fields, 'alias-' + peer.id); });
    if(this.selfId) names[this.selfId]=getProfileValue(fields,'alias-'+this.selfId);
    if (JSON.stringify(this.aliasNames) !== JSON.stringify(names)) this.aliasNames = names;
  }
  private deviceName(peer: PhonePeer): string { return this.aliasNames[peer.id] || peer.name; }
  private saveAlias(): void {
    if (!this.ownerId || (this.aliasId!==this.selfId && !this.devices.some(p => p.id === this.aliasId))) return;
    try {
      writeProfileField(this.ctx().filesDir, this.ownerId, 'alias-' + this.aliasId, this.aliasDraft.trim());
      this.readAliases(); this.aliasId = ''; this.selectedMessage = '';
    } catch { this.selectedMessage = '设备名称保存失败，请重试。'; }
  }
  private attempt: number = 0;
  private opening: string = '';
  @State private selectedId: string = '';
  @State private selectedMessage: string = '';
  @State private busy: boolean = true;
  private nativeLogin: boolean = phoneLoginIsNative();
  @State private email: string = '';
  @State private password: string = '';
  @State private signedIn: boolean = false;
  @State private qr: boolean = false;
  @State private code: string = '';
  @State private note: string = '';
  @State private restoreFailed: boolean = false;
  @State private devices: PhonePeer[] = [];
  @State private ownerId: string = '';
  @State private listMode: boolean = false;
  private layoutEdited: boolean = false;
  private session?: PhoneSession;
  private temporarySession?: PhoneSession;
  private epoch: number = 0;
  private timer: number = -1;
  private restoreTimer: number = -1;
  private retryJoinTimer:number = -1;
  private joinGeneration:number = 0;
  private renewalTimer:number = -1;
  private inFlightSession?:PhoneSession;
  private inFlightRenewal?:Promise<PhoneSession>;
  private directoryRenewedSession?: PhoneSession;
  private currentSession(s: PhoneSession, forceRenewal: boolean = false): Promise<PhoneSession> {
    if (s === this.temporarySession) {
      if (!forceRenewal && s.until > Date.now()) return Promise.resolve(s);
      return Promise.reject(new Error('本机账号需要重新验证。'));
    }
    if (this.inFlightSession === s && this.inFlightRenewal) {
      if (!forceRenewal) return this.inFlightRenewal;
      return this.inFlightRenewal.then((live: PhoneSession) => live === s ? this.currentSession(s, true) : live);
    }
    this.inFlightSession=s;
    const p=currentPhoneSession(this.ctx(),s,forceRenewal).catch(async (error: Error): Promise<PhoneSession> => {
      if (error.message !== '账号状态已改变，请重新打开设备列表。' || this.session !== s || !s.owner) throw error;
      const saved = await savedPhoneAccount(this.ctx());
      if (this.session !== s || !saved || saved.owner !== s.owner) throw error;
      return currentPhoneSession(this.ctx(), saved);
    });
    this.inFlightRenewal=p;
    const clear=():void=>{if(this.inFlightRenewal===p) this.inFlightRenewal=undefined;};
    p.then(clear,clear);
    return p;
  }
  private scheduleRenewal(s:PhoneSession):void {
    clearTimeout(this.renewalTimer);
    // A short grant stays usable until expiry. Recheck at expiry so a stale
    // device list does not imply that the phone can still connect.
    const delay=Math.min(2147000000,Math.max(0,phoneRenewalAt(s)-Date.now()));
    this.renewalTimer=setTimeout(()=>{if(this.session===s && this.signedIn)this.refresh();},delay);
  }
  private resetJoin():void {
    this.offlinePolls = 0;
    this.joinGeneration++;
    clearTimeout(this.retryJoinTimer);
  }
  private async join(session:PhoneSession, generation:number, delay:number):Promise<void> {
    if (generation!==this.joinGeneration || this.session!==session) return;
    if (session.until<=Date.now()) {
      this.note=session.refresh ? '正在恢复账号连接…' : '本机账号需要重新验证。';
      this.scheduleRenewal(session);
      return;
    }
    try {
      const local=await joinPhoneNetwork(this.ctx().filesDir,session);
      if (generation!==this.joinGeneration || this.session!==session) return;
      this.localAddress = local;
      const mine=this.devices.find((p:PhonePeer)=>p.address===local);
      if(mine)this.selfId=mine.id;
      this.devices=this.devices.filter((p:PhonePeer)=>p.address!==local);
      this.updatePaths();
      this.note=this.devices.length?'手机已接入账号网络。':'手机已接入账号网络，等待电脑上线。';
    } catch (e) {
      if (generation!==this.joinGeneration || this.session!==session) return;
      const message=(e as Error).message;
      const transient=message.includes('暂未就绪') || message.includes('暂时无法访问');
      this.note=transient ? '手机暂未连上账号网络，正在自动重试。' : message;
      if (transient) this.retryJoinTimer=setTimeout(()=>{this.join(session,generation,Math.min(delay*2,60000));},delay);
    }
  }
  private ctx(): common.UIAbilityContext {
    return this.getUIContext().getHostContext() as common.UIAbilityContext;
  }
  aboutToAppear(): void {
    this.restoreLayout();
    this.restore();
    this.profileTimer = setInterval(() => { this.readAliases(); this.updatePaths(); }, 5000);
    this.presenceTimer = setInterval(() => { this.updatePresence(); }, 25000);
  }
  private async restoreLayout(): Promise<void> {
    try {
      const prefs = await preferences.getPreferences(this.ctx(), 'directdesk_display');
      const list = await prefs.get('list', false) as boolean;
      if (!this.layoutEdited) this.listMode = list;
    } catch {}
  }
  private async changeLayout(list: boolean): Promise<void> {
    this.layoutEdited = true;
    this.listMode = list;
    try {
      const prefs = await preferences.getPreferences(this.ctx(), 'directdesk_display');
      await prefs.put('list', this.listMode);
      await prefs.flush();
    } catch { this.note = '本次排列已切换，未能保存到手机。'; }
  }
  aboutToDisappear(): void { this.cancel(); clearInterval(this.profileTimer); clearInterval(this.presenceTimer); }
  private cancel(): void {
    this.nextRepairAt = 0;
    this.resetJoin();
    clearTimeout(this.renewalTimer);
    clearTimeout(this.restoreTimer);
    this.restoreFailed = false;
    this.epoch++; this.localAddress=''; this.paths={}; this.selfId='';
    this.temporarySession = undefined;
    this.attempt++;
    this.opening = '';
    clearTimeout(this.timer);
    this.code = '';
    this.password = '';
    this.busy = false;
  }
  private async restore(attempt: number = 0): Promise<void> {
    clearTimeout(this.restoreTimer);
    const id = ++this.epoch;
    if (attempt === 0) this.busy = true;
    try {
      const saved = await savedPhoneAccount(this.ctx());
      if (id !== this.epoch) return;
      if (this.restoreFailed) this.note = '';
      this.restoreFailed = false;
      if (!saved) return;
      this.session = saved;
      this.signedIn = saved.until > Date.now() || !!saved.refresh;
      if (this.signedIn) await this.refresh();
      else this.note = '账号授权已到期，请重新登录。';
    } catch (error) {
      if (id !== this.epoch) return;
      this.restoreFailed = true;
      const needsUnlock = savedPhoneAccountNeedsUnlock(error as Error);
      this.note = needsUnlock ? '手机解锁后可恢复已保存的登录。' : '暂时无法读取已保存的登录，可点「恢复登录」重试。';
      if (needsUnlock) {
        const delay = Math.min(30000, 3000 * Math.pow(2, Math.max(0, attempt - 2)));
        this.restoreTimer = setTimeout(() => {
          if (id === this.epoch) this.restore(Math.min(6, attempt + 1));
        }, delay);
      }
    } finally { if (id === this.epoch) this.busy = false; }
  }
  private async refresh(pollFailure?: Error): Promise<void> {
    if (!this.session) return;
    const polled = this.session;
    this.resetJoin();
    const generation = this.joinGeneration;
    const id = this.epoch;
    const active = (): boolean => id === this.epoch && generation === this.joinGeneration;
    this.busy = true;
    this.attempt++; this.opening = '';
    this.selectedId = '';
    this.selectedMessage = '';
    try {
      if (pollFailure && pollFailure.name !== PHONE_DIRECTORY_AUTH_REJECTED) throw pollFailure;
      let live = await this.currentSession(this.session);
      if (!active()) return;
      this.session = live;
      const rememberOwner = (owner: string): void => { if (active()) this.ownerId = owner; };
      let items: PhonePeer[];
      try {
        if (pollFailure && live.access === polled.access) throw pollFailure;
        if (pollFailure) this.directoryRenewedSession = live;
        items = await phoneDevices(live, rememberOwner);
      } catch (e) {
        if (!active()) return;
        // A directory can lag behind the service that issued the new grant.
        // Retry with that grant until its normal renewal is due.
        if ((e as Error).name !== PHONE_DIRECTORY_AUTH_REJECTED || !live.refresh ||
          this.directoryRenewedSession?.access === live.access) throw e as Error;
        live = await this.currentSession(live, true);
        if (!active()) return;
        this.session = live;
        this.directoryRenewedSession = live;
        items = await phoneDevices(live, rememberOwner);
      }
      if (!active()) return;
      this.directoryRenewedSession = undefined;
      this.scheduleRenewal(live);
      this.devices = items; this.readAliases();
      const session = this.session;
      this.note=items.length?'正在接入账号网络…':'当前账号还没有 DirectDesk 电脑。';
      this.join(session,generation,5000);
    } catch (e) {
      if (!active()) return;
      this.devices = [];
      const failure = e as Error;
      if (failure.message === '本机账号需要重新验证。' &&
        (failure.name !== PHONE_DIRECTORY_AUTH_REJECTED || !this.session?.refresh)) {
        try { await leavePhoneNetwork(); } catch {}
        if (!active()) return;
        if (this.session !== this.temporarySession) {
          try { await clearPhoneAccount(this.ctx()); } catch {}
        }
        if (!active()) return;
        this.session = undefined;
        this.temporarySession = undefined;
        this.directoryRenewedSession = undefined;
        this.ownerId = ''; this.aliasId = ''; this.aliasNames = {};
        this.signedIn = false;
        this.note = '账号授权已到期，请重新登录。';
      } else {
        if (failure.name === PHONE_DIRECTORY_FORBIDDEN || failure.name === PHONE_DIRECTORY_AUTH_REJECTED) {
          // Stop using a denied roster. Only an explicit revocation by the
          // issuer may discard the saved renewal credential.
          this.localAddress = ''; this.paths = {}; this.selfId = '';
          try { await leavePhoneNetwork(); } catch {}
          if (!active()) return;
        }
        this.note='暂时无法读取设备，手机会自动重试。';
        clearTimeout(this.renewalTimer);
        const current = this.session;
        const remaining = current ? current.until - Date.now() : 0;
        const delay = current && !current.refresh && remaining > 0 ? Math.min(30000, remaining) : 30000;
        this.renewalTimer=setTimeout(()=>{if(id===this.epoch && this.signedIn)this.refresh();},delay);
      }
    } finally { if (active()) this.busy = false; }
  }
  private async start(qr: boolean): Promise<void> {
    this.cancel();
    const id = this.epoch;
    this.qr = qr;
    this.busy = true;
    this.note = '正在向账号服务申请登录…';
    try {
      const grant = await beginPhoneLogin();
      if (id !== this.epoch) return;
      this.code = grant.code;
      this.note = qr ? '请在另一台设备上扫码，核对验证码并确认。' : '请在账号服务页登录，核对验证码并确认。';
      this.schedule(grant,id);
      if (!qr) await this.openPage();
    } catch {
      if (id === this.epoch) { this.cancel(); this.note = '登录请求未能建立，请检查网络后重试。'; }
    }
  }
  private async submitPassword(): Promise<void> {
    if (this.busy || !this.email.trim() || !this.password) return;
    const password = this.password;
    this.cancel();
    const id = this.epoch;
    this.busy = true;
    this.note = '正在登录这台手机…';
    try {
      const session = await signInPhone(this.email, password);
      if (id !== this.epoch) {
        try { await revokePhoneSession(session); } catch {}
        return;
      }
      await this.acceptSession(session, id);
    } catch (error) {
      if (id !== this.epoch) return;
      this.note = (error as Error).message === '邮箱或密码不正确。' ?
        '邮箱或密码不正确。' : '暂时无法登录，请稍后重试。';
    } finally {
      if (id === this.epoch) this.busy = false;
    }
  }
  private async openPage(): Promise<void> {
    if (!this.code) return;
    try { await this.ctx().openLink(verificationPage(this.code)); }
    catch { this.note = '验证页未打开，可点「打开验证页」重试。'; }
  }
  private schedule(grant: PhoneGrant, id: number, delay: number = grant.interval): void {
    this.timer = setTimeout(() => { this.poll(grant,id); }, Math.max(0, Math.min(delay*1000,grant.until-Date.now())));
  }
  private async poll(grant: PhoneGrant, id: number): Promise<void> {
    if (id !== this.epoch) return;
    if (Date.now() >= grant.until) { this.cancel(); this.note = '登录码已过期，请重新登录。'; return; }
    try {
      const result = await checkPhoneLogin(grant);
      if (id !== this.epoch) return;
      if (!result.session) {
        if (result.state === 'slow') grant.interval = Math.min(grant.interval + 5,120);
        if (result.state === 'network') {
          this.note = '网络暂时中断，恢复后会继续等待本次授权。';
          this.schedule(grant,id,Math.max(10,grant.interval));
        } else {
          this.note = '正在等待账号服务确认。请核对验证码并完成授权。';
          this.schedule(grant,id);
        }
        return;
      }
      await this.acceptSession(result.session, id);
    } catch (e) {
      if (id !== this.epoch) return;
      this.cancel();
      this.note = (e as Error).message === '已取消本次授权。' ? '已取消本次授权。' : '登录未完成，请检查网络后重试。';
    }
  }
  private async acceptSession(session: PhoneSession, id: number): Promise<void> {
    this.code = '';
    this.devices = [];
    this.note = '本机已获授权，正在读取设备。';
    let persisted = true;
    try { await savePhoneAccount(this.ctx(), session); }
    catch { persisted = false; }
    if (id !== this.epoch) return;
    if (persisted) {
      this.session = session;
    } else {
      const temporary = await confirmPhoneSession({access:session.access, until:session.until});
      if (id !== this.epoch) return;
      this.temporarySession = temporary;
      this.session = temporary;
    }
    this.signedIn = true;
    await this.refresh();
    if (!persisted && id === this.epoch && this.signedIn) {
      this.note += ' 本次登录未能安全保存，重开后需要重新验证。';
    }
  }
  private async logout(): Promise<void> {
    const session = this.session;
    this.cancel();
    this.busy = true;
    try {
      await leavePhoneNetwork();
      await clearPhoneAccount(this.ctx());
      this.selectedId = '';
      this.selectedMessage = '';
      this.ownerId = ''; this.aliasId = ''; this.aliasNames = {};
      this.session = undefined;
      this.directoryRenewedSession = undefined;
      this.devices = [];
      this.signedIn = false;
      this.note = '本机已退出登录。';
      if (session) {
        try { await revokePhoneSession(session); }
        catch { this.note = '本机已退出，账号服务暂时无法确认注销。'; }
      }
    } catch { this.note = '清除本机登录失败，请重试。'; }
    finally { this.busy = false; }
  }
  private async pickDevice(peer: PhonePeer): Promise<void> {
    if (this.opening === peer.id) return;
    const attempt = ++this.attempt;
    const epoch = this.epoch;
    const active = (): boolean => this.attempt === attempt && this.epoch === epoch && this.signedIn;
    this.selectedId = peer.id;
    if (!this.session) {
      this.opening = '';
      this.selectedMessage = '本机账号需要重新验证。';
      return;
    }
    this.opening = peer.id;
    this.selectedMessage = '正在连接 ' + this.deviceName(peer) + '…';
    try {
      const ready=await this.currentSession(this.session);
      if (!active()) return;
      if (this.ownerId && ready.owner!==this.ownerId) throw new Error('设备所属账号已改变，请刷新设备。');
      this.session=ready; this.scheduleRenewal(ready);
      let live = peer;
      if (!peer.online) {
        const peers = await phoneDevices(ready);
        if (!active()) return;
        const refreshed = peers.find((p: PhonePeer) => p.id === peer.id);
        if (!refreshed || !refreshed.online) {
          this.selectedMessage = '设备已离线，请刷新设备。';
          return;
        }
        live = refreshed;
      }
      // 内置网络组件会重新读取账号设备目录并核对绑定身份。
      const endpoint = await connectPhoneNetwork(this.ctx().filesDir, this.session, live.id, active);
      if (!active() || !endpoint) return;
      const target: PhonePeer = { id:live.id, name:live.name, online:live.online, address:endpoint };
      const opened = await this.openPeer(target, active);
      if (active()) this.selectedMessage = opened ? '' : '手机暂时无法访问这台电脑的桌面服务。';
    } catch (err) {
      if (active()) this.selectedMessage = (err as Error).message || '连接失败，请刷新设备。';
    } finally { if (this.attempt === attempt) this.opening = ''; }
  }
  build() {
    Column() {
      if (this.qrMenuOpen) {
        Column({ space: 14 }) {
          Text('扫码登录').fontSize(24).fontWeight(FontWeight.Bold).fontColor('#152E49')
          if (this.nativeLogin) {
            Text('当前账号服务使用邮箱和密码登录。').fontSize(15).fontColor('#425D79')
          } else {
            this.qrChoice('出示二维码，登录这台手机', this.signedIn ? '这台手机已经登录' : '让另一台设备扫描这台手机上的码', true)
            this.qrChoice('扫一扫，帮其他设备登录', this.scanSupported ? '用这台手机扫描对方屏幕上的登录码' : '当前设备暂不支持相机扫码', false)
          }
          Button('返回').buttonStyle(ButtonStyleMode.TEXTUAL).onClick(() => { this.qrMenuOpen = false; })
        }.width('100%').alignItems(HorizontalAlign.Start)
      } else if (this.signedIn && this.fileInboxOpen) {
        PhoneFileInbox({ close: (): void => { this.fileInboxOpen = false; } });
      } else if (this.signedIn && this.choosingBackground) {
        Column({space:14}) {
          Text('首页背景').fontSize(22).fontWeight(FontWeight.Bold).fontColor('#17344F')
          PhotoCropButton({onAccept:async (data:ArrayBuffer)=>{
            await saveHomeBackground(this.ctx(),data); this.choosingBackground=false;
          }})
          Button('恢复默认蓝色').id('phoneResetBackground').width('100%').height(48).borderRadius(14)
            .backgroundColor('#EDF4FB').fontColor('#245E96').onClick(async () => {
              try { await restoreHomeBackground(this.ctx()); } catch { this.note = '未能恢复默认背景。'; }
              this.choosingBackground = false;
            })
          Button('返回').id('phoneCloseAppearance').height(48).width('100%').borderRadius(14).buttonStyle(ButtonStyleMode.TEXTUAL)
            .onClick(() => { this.choosingBackground = false; })
        }.width('100%').padding(18).borderRadius(18).backgroundColor(Color.White)
      } else if (this.signedIn && this.aliasId) {
        Column({space:16}) {
          Text('设备更名').fontSize(22).fontColor('#17344F').fontWeight(FontWeight.Bold)
          TextInput({text:this.aliasDraft,placeholder:'留空恢复设备原名'}).maxLength(40)
            .id('phoneAliasInput').onChange((value: string) => { this.aliasDraft = value; })
          Button('恢复设备原名').id('phoneAliasReset').height(44).buttonStyle(ButtonStyleMode.TEXTUAL)
            .onClick(() => { this.aliasDraft = ''; this.saveAlias(); })
          Row({space:12}) {
            Button('取消').layoutWeight(1).onClick(() => { this.aliasId = ''; })
            Button('保存').id('phoneAliasSave').layoutWeight(1).onClick(() => { this.saveAlias(); })
          }.width('100%')
          if (this.selectedMessage) { Text(this.selectedMessage).fontColor('#435F77') }
        }.width('100%').padding(20).backgroundColor(Color.White).borderRadius(18)
      } else if (this.signedIn) {
        Scroll() {
        Column({space:12}) {
        if (this.ownerId) { PhoneProfileEditor({ owner: this.ownerId }) }
          if(this.selfId) {
            Button('本机更名', {type:ButtonType.Normal}).height(34).borderRadius(12)
              .fontColor('#245E96').backgroundColor(Color.Transparent)
              .onClick(()=>{this.aliasId=this.selfId; this.aliasDraft=this.aliasNames[this.selfId] || '';})
          }
          Button('已接收文件', {type:ButtonType.Normal}).height(34).borderRadius(12)
            .fontColor('#245E96').backgroundColor(Color.Transparent)
            .onClick(() => { this.fileInboxOpen = true; })
        Row({ space: 4 }) {
          Button({ type: ButtonType.Normal }) {
            Image($r('app.media.ic_refresh')).width(20).height(20).fillColor('#234B76')
          }.width(44).height(44).borderRadius(12).padding(0).backgroundColor(Color.White)
          .id('phoneRefreshDevices').accessibilityText('刷新设备').enabled(!this.busy).onClick(() => { this.refresh(); })
          Button('背景', { type:ButtonType.Normal }).height(42).borderRadius(12).backgroundColor(Color.White)
            .fontColor('#245E96').id('phoneAppearance').onClick(() => { this.choosingBackground = true; })
          Blank()
          this.layoutChoice('卡片', false)
          this.layoutChoice('列表', true)
        }.width('100%').justifyContent(FlexAlign.End).margin({ bottom: 8 })
        GridRow({columns:this.listMode || this.screenWidth < 310 ? 1 : this.screenWidth >= 800 ? 3 : 2, gutter:10}) {
          ForEach(this.devices, (peer: PhonePeer) => {
            GridCol() { this.deviceCard(peer) }
          }, (peer: PhonePeer) => JSON.stringify([peer.id, peer.name, peer.online, peer.address, peer.kind]))
        }.width('100%')
        }.width('100%').padding({bottom:14})
        }.layoutWeight(1).width('100%').align(Alignment.Top)
        if (this.selectedMessage || this.note) {
          Text(this.selectedMessage || this.note).fontSize(13).fontColor('#284B69')
            .width('100%').padding({top:6,bottom:6,left:10,right:10}).borderRadius(12)
            .backgroundColor('#F1F7FD').margin({top:4,bottom:8})
        }
        Row({ space: 12 }) {
          Button('局域网设备', {type: ButtonType.Capsule}).id('phoneOpenLan').layoutWeight(1).height(46)
            .borderRadius(24).fontSize(16).fontColor(Color.White).backgroundColor('#245E96').onClick(this.showLan)
          Button('退出本机账号', {type: ButtonType.Capsule}).id('phoneLogout').layoutWeight(1).height(46)
            .borderRadius(24).fontSize(16).fontColor(Color.White).backgroundColor('#245E96').enabled(!this.busy).onClick(() => {
            AlertDialog.show({ title:'退出这台手机？', message:'下次使用账号设备时需要重新登录。',
              primaryButton:{ value:'取消', action:() => {} },
              secondaryButton:{ value:'退出登录', action:() => { this.logout(); } } });
          })
        }.width('100%').justifyContent(FlexAlign.Center).margin({bottom:12})
      } else if (this.code) {
        Scroll() {
          Column({ space: 12 }) {
            Text(this.qr ? '出示二维码，登录这台手机' : '登录这台手机')
              .fontSize(22).fontWeight(FontWeight.Bold).fontColor('#152E49')
            if (this.qr) {
              Column() {
                QRCode(verificationPage(this.code)).width(164).height(164).color(Color.Black).backgroundColor(Color.White)
              }.padding(16).backgroundColor(Color.White).borderRadius(16)
            }
            Text('验证码  ' + this.code).fontSize(18).fontColor('#152E49')
            if (this.note) { this.statusNote() }
            if (!this.qr) { Button('打开验证页').onClick(() => { this.openPage(); }) }
            Button('取消').buttonStyle(ButtonStyleMode.TEXTUAL).onClick(() => { this.cancel(); this.note = ''; })
          }.width('100%')
        }.width('100%')
      } else {
        Column({ space: 14 }) {
          if (this.busy) {
            LoadingProgress().width(36).height(36)
          } else if (this.nativeLogin) {
            TextInput({ placeholder: '邮箱', text: this.email }).id('phoneAccountEmail')
              .type(InputType.Email).width('90%').constraintSize({ maxWidth: 360 })
              .onChange((value: string) => { if (this.restoreFailed) this.cancel(); this.email = value; })
            TextInput({ placeholder: '密码', text: this.password }).id('phoneAccountPassword')
              .type(InputType.Password).width('90%').constraintSize({ maxWidth: 360 })
              .onChange((value: string) => { if (this.restoreFailed) this.cancel(); this.password = value; })
              .onSubmit(() => { this.submitPassword(); })
            Button('登录这台手机').id('phoneAccountPasswordLogin')
              .width(224).height(58).fontSize(20).fontWeight(FontWeight.Medium)
              .enabled(!!this.email.trim() && !!this.password).onClick(() => { this.submitPassword(); })
          } else {
            Button('登录这台手机').id('phoneAccountLogin')
              .width(224).height(58).fontSize(20).fontWeight(FontWeight.Medium)
              .onClick(() => { this.start(false); })
          }
          if (this.note) { this.statusNote() }
          if (this.restoreFailed && !this.busy) {
            Button('恢复登录').id('phoneRestoreLogin').buttonStyle(ButtonStyleMode.TEXTUAL)
              .onClick(() => { this.restore(); })
          }
          Button('局域网设备').id('phoneLoginLan').height(48).borderRadius(14).backgroundColor('#245E96').onClick(this.showLan)
        }.width('100%').alignItems(HorizontalAlign.Center)
      }
    }.width('100%').height('100%')
    .justifyContent(this.signedIn && !this.qrMenuOpen ? FlexAlign.Start : FlexAlign.Center)
    .padding({left:16,right:16,top:8,bottom:8})
  }

  @Builder
  statusNote() {
    Text(this.note).fontSize(14).fontColor('#425D79').textAlign(TextAlign.Center)
      .width('100%').padding({ top: 4, bottom: 4 })
  }

  @Builder
  qrChoice(title: string, hint: string, showCode: boolean) {
    Button({ type: ButtonType.Normal }) {
      Column({ space: 5 }) {
        Text(title).fontSize(17).fontWeight(FontWeight.Medium).fontColor('#152E49')
        Text(hint).fontSize(14).fontColor('#425D79')
      }.width('100%').alignItems(HorizontalAlign.Start)
    }.width('100%').padding(16).backgroundColor('#FFFFFF')
    .borderRadius(12).border({width:1,color:'#B9CCE1'})
    .enabled(showCode ? !this.signedIn && (!this.busy || !!this.code) : this.scanSupported)
    .id(showCode ? 'showPhoneLoginCode' : 'scanOtherLoginCode')
    .accessibilityText(title + '。' + hint)
    .onClick(() => {
      this.qrMenuOpen = false;
      if (showCode) { this.start(true); }
      else { if (this.code) { this.cancel(); this.note = ''; } this.scanOther(); }
    })
  }

  @Builder
  layoutChoice(title: string, list: boolean) {
    Button(title, { type: ButtonType.Normal }).id(list ? 'layoutList' : 'layoutCards')
      .height(40).borderRadius(10).fontSize(14).padding({left:14,right:14})
      .backgroundColor(this.listMode === list ? '#4054BF' : '#FFFFFF')
      .fontColor(this.listMode === list ? Color.White : '#425D79')
      .onClick(() => { this.changeLayout(list); })
  }

  @Builder
  deviceLabel(peer:PhonePeer) {
    Row({space:2}) {
      Text(this.deviceName(peer)).fontSize(this.listMode ? 16 : 15).fontColor('#17344F').fontWeight(FontWeight.Medium)
        .maxLines(1).textOverflow({overflow:TextOverflow.Ellipsis}).flexShrink(1)
      Button({type:ButtonType.Normal}) {
        Image($r('app.media.ic_note_pencil')).width(15).height(15).fillColor('#456B8B')
      }.width(34).height(36).padding(0).borderRadius(12).backgroundColor(Color.Transparent)
        .accessibilityText('更名 ' + this.deviceName(peer)).id('rename-' + peer.id)
        .onClick(() => { this.aliasId = peer.id; this.aliasDraft = this.aliasNames[peer.id] || ''; this.selectedMessage = ''; })
    }
  }
  @Builder
  peerStatus(peer:PhonePeer) {
    Row({space:5}) {
      Row() {}.width(6).height(6).borderRadius(3)
        .backgroundColor((!peer.online || !(this.paths[peer.id]?.ms > 0)) ? '#8799A8' : this.paths[peer.id].ms <= 60 ? '#27816A' : this.paths[peer.id].ms <= 130 ? '#A87500' : '#BB4444')
      Text(this.routeLabel(peer)).id('path-'+peer.id).accessibilityText(this.routeDescription(peer)).fontSize(12).fontColor('#405D76')
    }
  }
  @Builder
  deviceIcon(peer:PhonePeer,size:number) {
    if(peer.kind==='tv' || peer.kind==='tablet' || peer.kind==='other') {
      Row(){}.width(peer.kind==='tv'?size:size*0.76).height(peer.kind==='tablet'?size:size*0.65)
        .border({width:2,color:'#245E96'}).borderRadius(3)
    } else {
      Image(peer.kind==='phone' || (!peer.kind && peer.name.toLowerCase().startsWith('phone-')) ? $r('app.media.ic_device_mobile') : $r('app.media.ic_computer'))
        .width(size).height(size).fillColor('#245E96')
    }
  }
  @Builder
  deviceCard(peer: PhonePeer) {
    Column() {
      if (this.listMode) {
        Row({space:10}) {
          this.deviceIcon(peer,22)
          Column() { this.deviceLabel(peer) }.alignItems(HorizontalAlign.Start).layoutWeight(1)
          this.peerStatus(peer)
        }.width('100%').height(56).padding({left:12,right:14})
      } else {
        Column({space:4}) {
          Row() {
            this.deviceIcon(peer,24)
            Blank()
            this.peerStatus(peer)
          }.width('100%')
          this.deviceLabel(peer)
        }.width('100%').height(92).padding(10).alignItems(HorizontalAlign.Start)
      }
    }.id('peer-' + peer.id).accessibilityText(this.deviceName(peer) + (peer.online ? '，在线，连接' : '，离线')).width('100%').alignItems(HorizontalAlign.Start)
      .borderRadius(this.listMode ? 14 : 16).clip(true).backgroundColor(Color.White)
      .border({width:1,color:this.selectedId === peer.id ? '#245E96' : '#CBDAE6'})
      .onClick(() => this.pickDevice(peer))
  }
}
