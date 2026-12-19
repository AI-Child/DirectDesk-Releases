@Component
export struct SessionNetworkButton {
  @Prop viewportHeight: number = 0;
  readLatency: () => number = () => 0;
  openControls: () => void = () => {};
  @State private latency: number = 0;
  @State private distanceFromTop: number = 8;
  private dragStart: number = 8;
  private timer: number = -1;

  aboutToAppear(): void {
    this.latency = this.readLatency();
    this.timer = setInterval(() => { this.latency = this.readLatency(); }, 1000);
  }

  aboutToDisappear(): void {
    clearInterval(this.timer);
    this.timer = -1;
  }

  private top(value: number): number {
    return Math.max(4, Math.min(value, this.viewportHeight - 48));
  }

  private tone(): string {
    if (this.latency <= 0) return '#A3ABB8';
    if (this.latency <= 60) return '#68DCAF';
    return this.latency <= 130 ? '#FFD36B' : '#FF858B';
  }

  build() {
    Button({ type: ButtonType.Circle }) {
      Column({ space: 1 }) {
        Text(this.latency > 0 ? this.latency.toString() : '···')
          .fontSize(12).fontWeight(FontWeight.Medium).fontColor(Color.White)
        Text(this.latency > 0 ? 'ms' : '菜单').fontSize(9).fontColor(this.tone())
      }
    }
    .width(44).height(44).padding(0)
    .backgroundColor('#D62A3340').border({ width: 1, color: this.tone(), radius: 22 })
    .position({ right: 4, top: this.top(this.distanceFromTop) })
    .accessibilityText(this.latency > 0 ? `会话控制，网络往返 ${this.latency} 毫秒` : '会话控制，延迟待测')
    .onClick(() => this.openControls())
    .gesture(PanGesture({ direction: PanDirection.Vertical, distance: 6 })
      .onActionStart(() => { this.dragStart = this.top(this.distanceFromTop); })
      .onActionUpdate((event: GestureEvent) => {
        this.distanceFromTop = this.top(this.dragStart + event.offsetY);
      }))
  }
}
