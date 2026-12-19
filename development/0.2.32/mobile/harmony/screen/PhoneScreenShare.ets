import { display } from '@kit.ArkUI';
import { hilog } from '@kit.PerformanceAnalysisKit';
import screen from 'libdirectdesk_screen_share.so';
import { PhonePeer } from '../service/network/PhoneAccount';

@Component
export struct PhoneScreenInvite {
  @Prop peers: PhonePeer[] = [];
  @Prop aliases: Record<string, string> = {};
  accept: (peer: string, invitation: string) => void = () => {};
  @State private peerId: string = '';
  @State private invitation: string = '';
  private nextPeer: number = 0;
  private checking: boolean = false;
  private timer: number = -1;
  private visible: boolean = false;

  aboutToAppear(): void {
    this.visible = true;
    this.timer = setInterval(() => { this.poll(); }, 1500);
    this.poll();
  }

  aboutToDisappear(): void {
    this.visible = false;
    clearInterval(this.timer);
  }

  private async poll(): Promise<void> {
    if (!this.visible || this.checking) return;
    const computers = this.peers.filter((peer: PhonePeer) => peer.online && peer.kind === 'computer');
    if (this.peerId && !computers.some((peer: PhonePeer) => peer.id === this.peerId)) {
      this.peerId = '';
      this.invitation = '';
    }
    if (!computers.length) return;
    const peer = computers[this.nextPeer % computers.length];
    this.nextPeer = (this.nextPeer + 1) % computers.length;
    this.checking = true;
    try {
      const invitation = await screen.pollInvitation(peer.id);
      if (!this.visible || !this.peers.some((current: PhonePeer) => current.online && current.id === peer.id)) return;
      if (invitation) {
        this.invitation = invitation;
        this.peerId = peer.id;
      } else if (this.peerId === peer.id) {
        this.peerId = '';
        this.invitation = '';
      }
    } catch {} finally { this.checking = false; }
  }

  build() {
    if (this.peerId && this.invitation) {
      Button('共享画面给「' + (this.aliases[this.peerId] ||
        this.peers.find((peer: PhonePeer) => peer.id === this.peerId)?.name || '电脑') + '」')
        .id('acceptPhoneScreenInvitation').height(44).borderRadius(12).width('100%')
        .onClick(() => { this.accept(this.peerId, this.invitation); })
    }
  }
}

@Component
export struct PhoneScreenShare {
  @Prop peers: PhonePeer[] = [];
  @Prop aliases: Record<string, string> = {};
  @Prop invitedPeer: string = '';
  @Prop invitation: string = '';
  close: () => void = () => {};
  @State private activePeer: string = '';
  @State private status: string = '';
  @State private live: boolean = false;
  @State private testStep: number = -1;
  private readonly testColors: string[] = ['#14234C', '#F5B74A', '#F1F5FA'];
  private nextTestStep: number = 0;
  private generation: number = 0;
  private timer: number = -1;

  aboutToAppear(): void {
    if (!this.invitedPeer || !this.invitation) return;
    const peer = this.peers.find((item: PhonePeer) => item.id === this.invitedPeer && item.online);
    if (peer) this.share(peer, this.invitation);
    else this.status = '邀请已结束，请在电脑重新选择手机。';
  }

  aboutToDisappear(): void { this.stop(); }

  private stop(): void {
    this.generation++;
    clearInterval(this.timer);
    screen.stop();
    this.activePeer = '';
    this.live = false;
    this.testStep = -1;
  }

  private check(): void {
    const state = screen.state();
    if (state === 1) this.status = '等待在鸿蒙共享提示上确认。';
    else if (state === 2) this.status = '正在连接接收电脑。';
    else if (state === 3) {
      this.live = true;
      this.status = '正在共享给 ' + this.activePeer;
      if (this.testStep >= 0 && Date.now() >= this.nextTestStep) {
        this.nextTestStep = Date.now() + 1000;
        this.testStep++;
        hilog.info(0, 'DirectDeskPreview', 'test color step=%{public}d', this.testStep);
      }
    }
    else {
      this.stop();
      this.status = state === 5 ? '共享连接未能继续，请检查电脑上的接收窗口。' : '共享已结束。';
    }
  }

  private async share(peer: PhonePeer, invitation: string = ''): Promise<void> {
    if (this.activePeer || !peer.online) return;
    const generation = ++this.generation;
    this.activePeer = this.aliases[peer.id] || peer.name;
    this.status = '正在核对接收电脑。';
    try {
      const prepared = await screen.prepare(peer.id, invitation);
      if (generation !== this.generation) return;
      const panel = display.getDefaultDisplaySync();
      const scale = Math.min(1, 1280 / Math.max(panel.width, panel.height), 720 / Math.min(panel.width, panel.height));
      const width = Math.max(2, 2 * Math.floor(panel.width * scale / 2));
      const height = Math.max(2, 2 * Math.floor(panel.height * scale / 2));
      if (!prepared || !screen.start(width, height)) throw new Error('screen-share-start');
      this.status = '等待在鸿蒙共享提示上确认。';
      this.timer = setInterval((): void => { this.check(); }, 300);
    } catch {
      if (generation === this.generation) {
        this.stop();
        this.status = invitation ? '邀请已结束，请在电脑重新选择手机。' :
          '未能开始共享，请确认电脑在线并已打开接收窗口。';
      }
    }
  }

  build() {
    Column({ space: 12 }) {
      Text('共享手机画面').fontSize(22).fontWeight(FontWeight.Bold).fontColor('#17344F')
      Text('先在电脑选择这台手机，再选接收电脑。开始共享需要在手机上确认。')
        .fontSize(14).fontColor('#425D79').width('100%')
      if (this.activePeer) {
        Button('停止共享').id('stopPhoneScreenShare').width('100%').height(44)
          .onClick(() => { this.stop(); this.status = '共享已结束。'; })
        if (this.live) {
          Button(this.testStep < 0 ? '显示测试色块' : '隐藏测试色块').id('phoneScreenTestPattern')
            .buttonStyle(ButtonStyleMode.TEXTUAL).onClick(() => {
              this.testStep = this.testStep < 0 ? 0 : -1;
              this.nextTestStep = Date.now() + 1000;
            })
        }
        if (this.testStep >= 0) {
          Text('画面测试 ' + this.testStep).fontSize(20).fontColor(this.testStep % 3 === 0 ? Color.White : '#15283E')
            .textAlign(TextAlign.Center).width('100%').height(128).borderRadius(12)
            .backgroundColor(this.testColors[this.testStep % 3])
        }
      } else {
        ForEach(this.peers.filter((peer: PhonePeer) => peer.online && peer.kind === 'computer'), (peer: PhonePeer) => {
          Button(this.aliases[peer.id] || peer.name).id('receivePhoneScreen-' + peer.id).width('100%').height(44)
            .onClick(() => { this.share(peer); })
        }, (peer: PhonePeer) => peer.id)
      }
      if (this.status) { Text(this.status).fontSize(14).fontColor('#425D79').width('100%') }
      Button('返回').buttonStyle(ButtonStyleMode.TEXTUAL).onClick(this.close)
    }.width('100%').padding(18).backgroundColor(Color.White).borderRadius(18)
  }
}
