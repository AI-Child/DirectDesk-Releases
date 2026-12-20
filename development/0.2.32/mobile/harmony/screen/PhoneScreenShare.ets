import { display } from '@kit.ArkUI';
import { common } from '@kit.AbilityKit';
import { ShareTask } from './ShareTask';
import { ShareBoard } from './ShareBoard';
import { hilog } from '@kit.PerformanceAnalysisKit';
import screen from 'libdirectdesk_screen_share.so';
import { PhonePeer } from '../service/network/PhoneAccount';

@Component
export struct PhoneScreenInvite {
  @Prop peers: PhonePeer[] = [];
  @Prop aliases: Record<string, string> = {};
  accept: (peer: string, invitation: string, board: boolean) => void = () => {};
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
    const peer = computers.find((item: PhonePeer) => item.id === this.peerId) ??
      computers[this.nextPeer % computers.length];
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
      Column({ space: 6 }) {
        Text('「' + (this.aliases[this.peerId] ||
          this.peers.find((peer: PhonePeer) => peer.id === this.peerId)?.name || '电脑') + '」请求查看手机画面')
          .fontSize(15).fontColor('#163550').fontWeight(FontWeight.Medium)
        Button('仅共享画面').id('acceptPhoneScreenInvitation').height(42).borderRadius(12).width('100%')
          .onClick(() => { this.accept(this.peerId, this.invitation, false); })
        Button('共享画面并允许本次操作测试区').id('acceptPhoneBoardInvitation').height(40).borderRadius(12)
          .width('100%').backgroundColor('#E4F1FF').fontColor('#155EA6').fontSize(14)
          .onClick(() => { this.accept(this.peerId, this.invitation, true); })
      }.padding(12).borderRadius(16).backgroundColor(Color.White).width('100%')
    }
  }
}

@Component
export struct PhoneScreenShare {
  @Prop peers: PhonePeer[] = [];
  @Prop aliases: Record<string, string> = {};
  @Prop invitedPeer: string = '';
  @Prop invitation: string = '';
  @Prop boardInput: boolean = false;
  close: () => void = () => {};
  @State private activePeer: string = '';
  @State private status: string = '';
  @State private live: boolean = false;
  @State private testStep: number = -1;
  private readonly testColors: string[] = ['#14234C', '#F5B74A', '#F1F5FA'];
  private nextTestStep: number = 0;
  private generation: number = 0;
  private recordingTask?: ShareTask;
  @State private taskNote: string = '';
  private timer: number = -1;
  private board?: ShareBoard;
  @State private boardActive: boolean = false;
  private boardTimer: number = -1;
  @State private boardLabel: string = '';
  @State private boardX: number = 0.5;
  @State private boardY: number = 0.2;
  @State private boardCount: number = 0;

  private checkBoard(): void {
    const board = this.board;
    if (!board || !this.live || !this.boardActive) return;
    try {
      const gesture = screen.takeBoardGesture();
      if (!gesture) return;
      const panel = display.getDefaultDisplaySync();
      if (!board.sameDisplay(panel.width, panel.height, panel.rotation)) {
        this.stop();
        this.status = '屏幕尺寸或方向改变，已停止本次测试。请重新连接。';
        return;
      }
      const rect = this.getUIContext().getComponentUtils().getRectangleById('directDeskShareBoard');
      const move = board.move(gesture, rect.screenOffset.x, rect.screenOffset.y, rect.size.width, rect.size.height);
      if (!move) return;
      this.boardX = move.x;
      this.boardY = move.y;
      this.boardCount++;
      this.boardLabel = (move.dragged ? '拖动' : '点按') + ' · ' + this.boardCount;
      hilog.info(0, 'DirectDeskPreview', 'board action=%{public}d', this.boardCount);
    } catch {
      // A detached component or invalid layout must never receive a gesture.
      this.stop();
      this.status = '无法核对测试区位置，已停止共享。';
    }
  }

  aboutToAppear(): void {
    if (!this.invitedPeer || !this.invitation) return;
    const peer = this.peers.find((item: PhonePeer) => item.id === this.invitedPeer && item.online);
    if (peer) this.share(peer, this.invitation);
    else this.status = '邀请已结束，请在电脑重新选择手机。';
  }

  aboutToDisappear(): void { this.stop(); }

  private stop(): void {
    this.generation++;
    clearInterval(this.boardTimer);
    this.boardTimer = -1;
    this.board?.close();
    this.board = undefined;
    this.boardActive = false;
    this.boardCount = 0;
    this.boardLabel = '';
    this.boardX = 0.5;
    this.boardY = 0.2;
    clearInterval(this.timer);
    screen.stop();
    this.recordingTask?.close();
    this.recordingTask = undefined;
    this.taskNote = '';
    this.activePeer = '';
    this.live = false;
    this.testStep = -1;
  }

  private async startRecordingTask(): Promise<void> {
    const generation = this.generation;
    const task = new ShareTask(this.getUIContext().getHostContext() as common.UIAbilityContext, () => {
      if (generation !== this.generation) return;
      this.stop();
      this.status = '系统或用户已结束后台共享任务。';
    });
    this.recordingTask = task;
    const active = await task.start();
    if (generation === this.generation && !active) this.taskNote = '后台共享不可用，请让 DirectDesk 保持在前台。';
  }

  private check(): void {
    const state = screen.state();
    // All three transport states require system capture approval.
    if ((state === 2 || state === 3 || state === 6) && !this.recordingTask) this.startRecordingTask();
    this.live = state === 3;
    if (state === 1) this.status = '等待在鸿蒙共享提示上确认。';
    else if (state === 2) this.status = '正在连接接收电脑。';
    else if (state === 6) this.status = '电脑已连接，正在准备第一帧画面。';
    else if (state === 3) {
      this.status = '正在共享给 ' + this.activePeer;
      if (this.testStep >= 0 && Date.now() >= this.nextTestStep) {
        this.nextTestStep = Date.now() + 1000;
        this.testStep++;
        // A timer can advance while the display is suspended. Record the OS
        // display state separately; neither value proves that pixels arrived.
        let panelState: number = -1;
        let panelId: number = -1;
        try {
          const panel = display.getDefaultDisplaySync();
          panelState = panel.state;
          panelId = panel.id;
        } catch {}
        hilog.info(0, 'DirectDeskPreview', 'test color step=%{public}d panel=%{public}d state=%{public}d',
          this.testStep, panelId, panelState);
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
      const board = this.boardInput && invitation.length > 0 && this.invitedPeer === peer.id;
      if (!prepared || !screen.start(width, height, board)) throw new Error('screen-share-start');
      if (board) {
        this.boardActive = true;
        this.board = new ShareBoard(panel.width, panel.height, panel.rotation);
        this.boardTimer = setInterval((): void => { this.checkBoard(); }, 32);
      }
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
      Text(this.activePeer ? (this.boardActive ? '本次仅允许电脑操作下方测试区。停止共享即撤销。' : '电脑只可观看。你可以随时停止共享。') :
        '先在电脑选择这台手机，再选择接收电脑。开始共享需要在手机上确认。')
        .fontSize(14).fontColor('#425D79').width('100%')
      if (this.activePeer) {
        if (this.taskNote) { Text(this.taskNote).fontSize(13).fontColor('#7A4300') }
        Button('停止共享').id('stopPhoneScreenShare').width('100%').height(44)
          .onClick(() => { this.stop(); this.status = '共享已结束。'; })
        if (this.live && this.boardActive) {
          Stack({ alignContent: Alignment.TopStart }) {
            Text(this.boardLabel || '请在电脑上点按或拖动此区域')
              .fontSize(15).fontColor('#143963').width('100%').height('100%').textAlign(TextAlign.Center)
            Circle().width(18).height(18).fill('#146DEE').stroke(Color.White).strokeWidth(2)
              .position({ x: (this.boardX * 100) + '%', y: (this.boardY * 100) + '%' }).translate({ x: -9, y: -9 })
          }.id('directDeskShareBoard').width('100%').height(128).borderRadius(12).clip(true)
            .backgroundColor(this.boardCount % 2 === 0 ? '#DEEEFF' : '#C9F3EC')
        } else if (this.live) {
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
