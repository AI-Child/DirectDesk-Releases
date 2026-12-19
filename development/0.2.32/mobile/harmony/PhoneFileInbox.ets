import { common } from '@kit.AbilityKit';
import { fileIo as fs, picker } from '@kit.CoreFileKit';

interface ReceivedFile {
  path: string;
  name: string;
}

@Component
export struct PhoneFileInbox {
  close: () => void = () => {};
  @State private files: ReceivedFile[] = [];
  @State private note: string = '';
  @State private busy: boolean = false;
  private context(): common.UIAbilityContext {
    return this.getUIContext().getHostContext() as common.UIAbilityContext;
  }

  aboutToAppear(): void { this.refresh(); }

  private async refresh(): Promise<void> {
    const root = this.context().filesDir + '/received';
    const files: ReceivedFile[] = [];
    try {
      if (await fs.access(root)) {
        const dirs = await fs.listFile(root);
        for (const dir of dirs) {
          if (!/^file-[0-9]+$/.test(dir)) continue;
          const names = await fs.listFile(root + '/' + dir);
          for (const name of names) {
            files.push({ path: root + '/' + dir + '/' + name, name: name });
          }
        }
      }
      this.files = files;
      this.note = files.length ? '' : '没有已接收的文件。';
    } catch {
      this.note = '未能读取已接收的文件。';
    }
  }

  private async save(file: ReceivedFile): Promise<void> {
    if (this.busy) return;
    this.busy = true;
    try {
      const options = new picker.DocumentSaveOptions();
      options.newFileNames = [file.name];
      const locations = await new picker.DocumentViewPicker(this.context()).save(options);
      if (locations.length !== 1) return;
      const target = await fs.open(locations[0], fs.OpenMode.WRITE_ONLY | fs.OpenMode.TRUNC);
      try {
        await fs.copyFile(file.path, target.fd);
      } finally {
        await fs.close(target);
      }
      this.note = '已保存到所选位置。';
    } catch {
      this.note = '未能保存到所选位置。原文件仍在列表中。';
    } finally {
      this.busy = false;
    }
  }

  build() {
    Column({ space: 12 }) {
      Row() {
        Text('已接收文件').fontWeight(FontWeight.Medium).fontSize(20).layoutWeight(1);
        Button('返回').buttonStyle(ButtonStyleMode.TEXTUAL).onClick(this.close);
      }.width('100%');
      if (this.note) Text(this.note).fontSize(14).fontColor('#395778');
      List({ space: 8 }) {
        ForEach(this.files, (file: ReceivedFile) => {
          ListItem() {
            Row({ space: 10 }) {
              Text(file.name).layoutWeight(1).maxLines(2).textOverflow({ overflow: TextOverflow.Ellipsis });
              Button('另存为').height(36).enabled(!this.busy).onClick(() => { this.save(file); });
            }.padding(12).width('100%').borderRadius(12).backgroundColor('#EBF3FF');
          }
        }, (file: ReceivedFile): string => file.path);
      }.layoutWeight(1).width('100%');
    }.padding(16).width('100%').layoutWeight(1);
  }
}
