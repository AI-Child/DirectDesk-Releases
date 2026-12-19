import { BUTTON_LEFT, BUTTON_RIGHT } from '../service/streaming/MoonBridge';
import { DesktopStreamPath } from '../service/network/PhoneNetwork';

@Component
export struct DesktopMouseDock {
  @Prop trackpad: boolean = true;
  @Prop @Watch('viewportChanged') viewportWidth: number = 360;
  @Prop @Watch('viewportChanged') viewportHeight: number = 640;
  @Link rightEdge: boolean;
  @Link verticalFraction: number;
  @Prop fileLabel: string = '';
  @Prop accountRoute: boolean = false;
  fileAction: () => void = () => {};
  switchMode: (trackpad: boolean) => void = () => {};
  button: (key: number, down: boolean) => void = () => {};
  scroll: (units: number) => void = () => {};
  keyboard: (system: boolean) => void = () => {};
  settings: () => void = () => {};
  readLatency: () => number = () => 0;
  readPath: (playerRTT: number) => Promise<DesktopStreamPath> =
    async (): Promise<DesktopStreamPath> => ({ route: '', ms: 0 });
  @State private pane: string = 'closed';
  @State private slim: boolean = false;
  @State private leftHeld: boolean = false;
  @State private rightHeld: boolean = false;
  @State private travel: number = 0;
  @State private dragX: number = -1;
  @State private latency: number = 0;
  @State private networkRoute: string = '';
  private wheelFinger: number = -1;
  private wheelTimer: number = -1;
  private idleTimer: number = -1;
  private statsTimer: number = -1;
  private statsGeneration: number = 0;
  private statsPending: boolean = false;
  private startX: number = 0;
  private startY: number = 0;

  private stopWheel(): void {
    clearInterval(this.wheelTimer);
    this.wheelTimer = -1;
    this.wheelFinger = -1;
    this.travel = 0;
  }
  private release(): void {
    if (this.leftHeld) this.button(BUTTON_LEFT, false);
    if (this.rightHeld) this.button(BUTTON_RIGHT, false);
    this.leftHeld = false;
    this.rightHeld = false;
    this.stopWheel();
  }
  private viewportChanged(): void { this.release(); this.dragX = -1; }
  private openPane(name: string): void {
    this.release();
    clearTimeout(this.idleTimer);
    this.pane = name;
    this.slim = false;
    if (name === 'closed') this.idleTimer = setTimeout(() => { this.slim = true; }, 3500);
  }
  aboutToAppear(): void {
    this.openPane('closed');
    this.updateStats();
    this.statsTimer = setInterval(() => { this.updateStats(); }, 1000);
  }
  aboutToDisappear(): void {
    this.release();
    clearTimeout(this.idleTimer);
    clearInterval(this.statsTimer);
    this.statsGeneration++;
    this.statsPending = false;
  }
  private async updateStats(): Promise<void> {
    const playerRTT = this.readLatency();
    if (!this.accountRoute) {
      this.networkRoute = '';
      this.latency = playerRTT;
      return;
    }
    if (this.statsPending) return;
    const generation = this.statsGeneration;
    this.statsPending = true;
    try {
      const path = await this.readPath(playerRTT);
      if (generation !== this.statsGeneration) return;
      this.networkRoute = path.route === 'direct' ? '直连' : path.route === 'relay' ? '中继' : '检测中';
      this.latency = path.ms;
    } finally {
      if (generation === this.statsGeneration) this.statsPending = false;
    }
  }
  private press(event: TouchEvent, key: number): void {
    const down = event.type === TouchType.Down;
    if (!down && event.type !== TouchType.Up && event.type !== TouchType.Cancel) return;
    if ((key === BUTTON_LEFT ? this.leftHeld : this.rightHeld) === down) return;
    if (key === BUTTON_LEFT) this.leftHeld = down;
    else this.rightHeld = down;
    this.button(key, down);
  }
  private scrollTick(): void {
    const strength = Math.max(0, (Math.abs(this.travel) - 4) / 32);
    if (strength > 0) this.scroll(-Math.sign(this.travel) * Math.max(1, Math.round(72 * strength * strength)));
  }
  private wheel(event: TouchEvent): void {
    if (event.type === TouchType.Cancel) { this.stopWheel(); return; }
    for (const touch of event.changedTouches) {
      if (event.type === TouchType.Down && this.wheelFinger < 0) {
        this.wheelFinger = touch.id;
        this.wheelTimer = setInterval(() => this.scrollTick(), 32);
      }
      if (touch.id !== this.wheelFinger) continue;
      if (event.type === TouchType.Up) { this.stopWheel(); return; }
      this.travel = Math.max(-36, Math.min(36, touch.y - 48));
      return;
    }
  }
  private widthVp(): number { return this.pane === 'menu' ? 116 : (this.pane === 'mouse' && this.viewportHeight < 230 ? 92 : (this.slim ? 24 : 44)); }
  private heightVp(): number {
    if (this.pane === 'closed') return 44;
    return Math.min(this.pane === 'menu' ? 262 : 240, Math.max(44, this.viewportHeight - 24));
  }
  private y(): number {
    return 8 + this.verticalFraction * Math.max(0, this.viewportHeight - this.heightVp() - 24);
  }
  private x(): number {
    const edge = Math.max(0, this.viewportWidth - this.widthVp());
    // Leave room for the foldable's system Back and sidebar gestures.
    const inset = Math.min(20, edge / 2);
    return this.dragX >= 0 ? Math.min(edge, this.dragX) : (this.rightEdge ? edge - inset : inset);
  }
  private action(name: string): void {
    if (name === '鼠标') {
      this.switchMode(true); this.openPane('mouse');
    } else if (name === '触屏') {
      this.switchMode(false); this.openPane('closed');
    } else {
      this.openPane('closed');
      if (name === '会话设置') this.settings();
      else this.keyboard(name === '手机键盘');
    }
  }
  @Builder
  handle() {
    Button({ type: ButtonType.Normal }) {
      Column({space:1}) {
        Text(this.slim ? (this.rightEdge ? '‹' : '›') : (this.pane === 'closed' ? (this.networkRoute || '•••') : '收起'))
          .fontSize(this.slim ? 19 : 12).fontColor(Color.White)
        if (!this.slim && this.latency > 0) {
          Text(this.latency + 'ms').fontSize(9).fontColor('#A8DBF7')
        }
      }
    }.width(this.slim ? 24 : 44).height(44).borderRadius(this.slim ? 9 : 22)
    .padding(0).backgroundColor(this.slim ? '#AA223444' : '#EB243747').id('desktopMenuHandle')
    .accessibilityText('远控工具，' + this.networkRoute + (this.latency > 0 ? this.latency + '毫秒，' : '') +
      '轻点展开或收起，拖动改变位置')
    .onClick(() => this.openPane(this.pane === 'closed' ? 'menu' : 'closed'))
    .gesture(PanGesture({distance:6})
      .onActionStart(() => {
        this.startX = this.x(); this.startY = this.y();
        this.openPane('closed'); clearTimeout(this.idleTimer);
      })
      .onActionUpdate((e:GestureEvent) => {
        this.dragX = Math.max(0, Math.min(this.viewportWidth - 44, this.startX + e.offsetX));
        this.verticalFraction = Math.max(0, Math.min(1, (this.startY + e.offsetY - 8) / Math.max(1, this.viewportHeight - 68)));
      })
      .onActionEnd(() => {
        if (this.dragX >= 0) this.rightEdge = this.dragX + 22 >= this.viewportWidth / 2;
        this.dragX = -1; this.openPane('closed');
      })
      .onActionCancel(() => { this.dragX = -1; this.openPane('closed'); }))
  }
  @Builder
  menuItem(name: string, id: string) {
    Button(name, {type:ButtonType.Normal}).width(108).height(38).borderRadius(9).fontSize(14)
      .backgroundColor('#34485D').fontColor(Color.White).id(id).onClick(() => this.action(name))
  }
  @Builder
  mouseKey(name: string, key: number, held: boolean) {
    Text(name).width(44).height(38).textAlign(TextAlign.Center).fontSize(13)
      .fontColor(Color.White).backgroundColor(held ? '#387EB0' : '#34485D').borderRadius(9)
      .id(key === BUTTON_LEFT ? 'desktopLeft' : 'desktopRight')
      .onTouch((event: TouchEvent) => this.press(event, key))
  }
  @Builder
  rail() {
    Stack() {
      Column().width(4).height(80).borderRadius(2).backgroundColor('#61778B').hitTestBehavior(HitTestMode.None)
      Column().width(26).height(16).borderRadius(8).backgroundColor('#BFEAFF')
        .translate({y:this.travel}).hitTestBehavior(HitTestMode.None)
    }.width(44).height(96).borderRadius(15).backgroundColor('#293D51').id('desktopWheel')
    .accessibilityText('调速滚轮，上推或下拉，离中间越远越快，松手停止')
    .onTouch((event: TouchEvent) => this.wheel(event))
  }
  build() {
    Column({space:2}) {
      this.handle()
      if (this.pane === 'menu') {
        Scroll() {
          Column({space:3}) {
            if (this.accountRoute) {
              Text(this.networkRoute + (this.latency > 0 ? ' · ' + this.latency + ' ms' : ''))
                .height(22).fontSize(11).fontColor('#A8DBF7').id('desktopRouteStatus')
            }
            this.menuItem('手机键盘','desktopIme')
            this.menuItem('电脑按键','desktopKeyboard')
            this.menuItem('鼠标','desktopTrackpad')
            this.menuItem('触屏','desktopDirect')
            this.menuItem('会话设置','desktopSettings')
            if (this.fileLabel) {
              Button(this.fileLabel)
                .width('100%').height(34).borderRadius(9).fontSize(12)
                .backgroundColor('#34485D').fontColor(Color.White).id('desktopFile')
                .onClick(() => { this.openPane('closed'); this.fileAction(); })
            }
          }
        }.height(Math.min(208,this.heightVp()-46)).scrollBar(BarState.Off)
      } else if (this.pane === 'mouse' && this.trackpad) {
        if (this.viewportHeight >= 230) {
          this.mouseKey('左键', BUTTON_LEFT, this.leftHeld)
          this.rail()
          this.mouseKey('右键', BUTTON_RIGHT, this.rightHeld)
        } else {
          Row({space:2}) {
            this.mouseKey('左键', BUTTON_LEFT, this.leftHeld)
            this.mouseKey('右键', BUTTON_RIGHT, this.rightHeld)
          }
          this.rail()
        }
      }
    }.width(this.widthVp())
    .alignItems(this.rightEdge ? HorizontalAlign.End : HorizontalAlign.Start)
    .borderRadius(14).backgroundColor(this.pane === 'menu' ? '#F0253647' : Color.Transparent)
    .position({x:this.x(), y:this.y()})
  }
}

