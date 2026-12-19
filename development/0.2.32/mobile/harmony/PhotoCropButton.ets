import { photoAccessHelper } from '@kit.MediaLibraryKit';
import { image } from '@kit.ImageKit';
import { fileIo as fs } from '@kit.CoreFileKit';
import { display, LengthMetricsUnit } from '@kit.ArkUI';

@Component
export struct PhotoCropButton {
  avatar:boolean = false;
  onAccept:(data:ArrayBuffer)=>Promise<void> = async (_:ArrayBuffer)=>{};
  @State private editing:boolean = false;
  @State private busy:boolean = false;
  @State private notice:string = '';
  private preview:CanvasRenderingContext2D = new CanvasRenderingContext2D(new RenderingContextSettings(true));
  private source:image.PixelMap|null = null;
  private generation:number = 0;
  private iw:number = 1;
  private ih:number = 1;
  private aspect:number = 1;
  private zoom:number = 1;
  private angle:number = 0;
  private x:number = 0;
  private y:number = 0;
  private fingers:number = 0;
  private prevX:number = 0;
  private prevY:number = 0;
  private distance:number = 1;
  private bearing:number = 0;

  private clear():void {
    this.generation++;
    const previous = this.source;
    this.source = null;
    if (previous) previous.release();
    this.fingers = 0;
  }
  aboutToDisappear():void { this.clear(); }
  private async pick():Promise<void> {
    if (this.busy || this.editing) return;
    this.clear();
    const generation = this.generation;
    this.busy = true; this.notice = '';
    try {
      const picked = await new photoAccessHelper.PhotoViewPicker().select({
        MIMEType:photoAccessHelper.PhotoViewMIMETypes.IMAGE_TYPE,maxSelectNumber:1
      });
      if (!picked.photoUris.length || generation !== this.generation) return;
      const file = fs.openSync(picked.photoUris[0],fs.OpenMode.READ_ONLY);
      try {
        const src = image.createImageSource(file.fd);
        try {
          const info = await src.getImageInfo();
          const width=info.size.width, height=info.size.height;
          if (!width || !height || width*height>120000000) throw new Error('size');
          const scale=Math.min(1,2048/Math.max(width,height));
          const map=await src.createPixelMap({desiredSize:{width:Math.max(1,Math.round(width*scale)),height:Math.max(1,Math.round(height*scale))}});
          const actual=await map.getImageInfo();
          if (generation!==this.generation) { await map.release(); return; }
          this.source=map; this.iw=actual.size.width; this.ih=actual.size.height;
          const screen=display.getDefaultDisplaySync();
          this.aspect=this.avatar ? 1 : screen.width/screen.height;
          this.reset(); this.editing=true;
        } finally { await src.release(); }
      } finally { fs.closeSync(file); }
    } catch { if (generation===this.generation) this.notice='图片未能打开，请重新选择。'; }
    finally { if (generation===this.generation) this.busy=false; }
  }
  private reset():void {
    this.angle=0; this.zoom=1; this.x=0; this.y=0; this.fingers=0; this.redraw();
  }
  private draw(ctx:CanvasRenderer,w:number,h:number):void {
    if (!this.source || w<=0 || h<=0) return;
    const c=Math.cos(this.angle),s=Math.sin(this.angle);
    const boundX=w*Math.abs(c)+h*Math.abs(s),boundY=w*Math.abs(s)+h*Math.abs(c);
    const scale=Math.max(boundX/this.iw,boundY/this.ih)*this.zoom;
    const slackX=Math.max(0,(this.iw*scale-boundX)/2);
    const slackY=Math.max(0,(this.ih*scale-boundY)/2);
    const x=Math.min(slackX,Math.max(-slackX,(this.x*c+this.y*s)*w));
    const y=Math.min(slackY,Math.max(-slackY,(-this.x*s+this.y*c)*w));
    this.x=(c*x-s*y)/w; this.y=(s*x+c*y)/w;
    ctx.save();
    ctx.translate(w/2+this.x*w,h/2+this.y*w); ctx.rotate(this.angle);
    ctx.drawImage(this.source,-this.iw*scale/2,-this.ih*scale/2,this.iw*scale,this.ih*scale);
    ctx.restore();
  }
  private redraw():void { this.draw(this.preview,this.preview.width,this.preview.height); }
  private touch(e:TouchEvent):void {
    const n=e.touches.length;
    if (!n || n>2 || e.type===TouchType.Cancel || e.type===TouchType.Up) { this.fingers=0; return; }
    const a=e.touches[0],b=e.touches[n-1];
    const x=(a.x+b.x)/2,y=(a.y+b.y)/2;
    const d=Math.max(1,Math.hypot(b.x-a.x,b.y-a.y)),r=Math.atan2(b.y-a.y,b.x-a.x);
    if (n===this.fingers && this.preview.width>0) {
      this.x+=(x-this.prevX)/this.preview.width; this.y+=(y-this.prevY)/this.preview.width;
      if (n===2) { this.zoom=Math.max(1,Math.min(8,this.zoom*d/this.distance)); this.angle+=r-this.bearing; }
      this.redraw();
    }
    this.fingers=n; this.prevX=x; this.prevY=y; this.distance=d; this.bearing=r;
  }
  private async apply():Promise<void> {
    if (!this.source || this.busy) return;
    const seq=this.generation;
    this.busy=true;
    try {
      const longest=this.avatar ? 160 : 1600;
      const w=Math.max(1,Math.round(longest*Math.min(1,this.aspect)));
      const h=Math.max(1,Math.round(longest*Math.min(1,1/this.aspect)));
      const out=new OffscreenCanvasRenderingContext2D(w,h,new RenderingContextSettings(true),LengthMetricsUnit.PX);
      this.draw(out,w,h);
      const pixels=out.getPixelMap(0,0,w,h);
      try {
        const packer=image.createImagePacker();
        try {
          const data=await packer.packToData(pixels,{format:'image/jpeg',quality:88});
          if (seq===this.generation) await this.onAccept(data);
        } finally { await packer.release(); }
      } finally { await pixels.release(); }
      if (seq===this.generation) this.editing=false;
    } catch { if (seq===this.generation) this.notice='图片未能保存，可重新调整后再试。'; }
    finally { this.busy=false; }
  }
  @Builder
  sheet() {
    Column({space:14}) {
      Text(this.avatar?'调整头像':'调整背景').fontSize(20).fontWeight(FontWeight.Medium)
      Text('单指拖动，双指缩放或旋转').fontSize(14).fontColor('#405E79')
      Canvas(this.preview).width(Math.min(280,300*this.aspect)).aspectRatio(this.aspect)
        .borderRadius(this.avatar?240:8).clip(true).id('photoCropPreview')
        .onReady(()=>{this.redraw();}).onTouch((e:TouchEvent)=>{this.touch(e);})
      Row({space:12}) {
        Button('转 90°').buttonStyle(ButtonStyleMode.TEXTUAL).onClick(()=>{this.angle+=Math.PI/2; this.redraw();})
        Button('重置').buttonStyle(ButtonStyleMode.TEXTUAL).onClick(()=>{this.reset();})
      }
      Row({space:12}) {
        Button('取消').enabled(!this.busy).onClick(()=>{this.editing=false;})
        Button('使用图片').id('photoCropApply').enabled(!this.busy).onClick(()=>{this.apply();})
      }
      if (this.notice) { Text(this.notice).fontSize(13) }
    }.width('100%').padding(16)
  }
  build() {
    Column() {
      Button(this.avatar?'选头像':'从相册选择').id(this.avatar?'phoneChooseAvatar':'phonePickBackground')
        .enabled(!this.busy).onClick(()=>{this.pick();})
        .bindSheet($$this.editing,this.sheet(),{height:SheetSize.LARGE,onDisappear:()=>{this.clear();}})
      if (!this.editing && this.notice) { Text(this.notice).fontSize(13) }
    }
  }
}
