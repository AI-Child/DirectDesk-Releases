import { hilog } from '@kit.PerformanceAnalysisKit';
import { fileIo as fs, fileUri, picker } from '@kit.CoreFileKit';
import { common } from '@kit.AbilityKit';
import nativeNetwork from 'libdirectdesk_wireless.so';
import { PHONE_DIRECTORY_AUTH_REJECTED, PhoneSession, phoneRenewalAt } from './PhoneAccount';
import { renewDesktopPhoneSession } from './PhoneAccountStore';

let queue: Promise<void> = Promise.resolve();

function serialized(run: () => Promise<string>): Promise<string> {
  const result = queue.then(run);
  queue = result.then(() => {}, () => {});
  return result;
}
function checked(value: string): string {
  if (!value || value.startsWith('!')) {
    if (/^!startup\/[a-z]+\/[a-z]+$/.test(value)) {
      throw new Error('手机账号网络暂未就绪（' + value.substring(9) + '）。');
    }
    switch (value) {
      case '!reauth': throw new Error('本机账号需要重新验证。');
      case '!peer-identity': throw new Error('未能确认设备归属，请刷新设备。');
      case '!route-unavailable': throw new Error('未能连到电脑的桌面服务，请确认电脑在线。');
      case '!management-unavailable': throw new Error('手机暂时无法访问账号网络。');
      default: throw new Error('手机未能接入账号网络。');
    }
  }
  return value;
}

async function startEngine(dir:string,session:PhoneSession):Promise<string> {
  const value = await nativeNetwork.start(dir,session.access,session.until);
  if (value.startsWith('!startup/')) {
    try {
      const labels = fs.readTextSync(dir+'/startup-stages.txt');
      if (labels.length < 4096 && /^[a-z :\n]+$/.test(labels)) hilog.info(0x0000,'DDNetwork','startup %{public}s',labels.replace(/\n/g,' | '));
    } catch {}
  }
  return checked(value);
}
let joining:Promise<string>|undefined;
let joiningSession:PhoneSession|undefined;
interface DesktopBinding {
  peerId: string;
  endpoint: string;
  session: PhoneSession;
}
let lastDesktop: DesktopBinding | undefined;

export function joinPhoneNetwork(dir: string, session: PhoneSession): Promise<string> {
  if (joining && session===joiningSession) return joining;
  joiningSession=session;
  const current=serialized(() => startEngine(dir,session));
  joining=current;
  const clear=():void=>{if (joining===current) {joining=undefined; joiningSession=undefined;}};
  current.then(clear,clear);
  return current;
}
export function connectPhoneNetwork(dir: string, session: PhoneSession, peerId: string, active: () => boolean): Promise<string> {
  return serialized(async () => {
    if (!active()) return '';
    await startEngine(dir,session);
    if (!active()) return '';
    const endpoint = checked(await nativeNetwork.open(peerId));
    if (!active()) return '';
    lastDesktop = { peerId: peerId, endpoint: endpoint, session: session };
    return endpoint;
  });
}
export function keepDesktopAuthorization(ctx: common.UIAbilityContext, endpoint: string): () => void {
  const desktop = lastDesktop;
  let timer = -1;
  let watching = !!desktop && desktop.endpoint === endpoint && !!desktop.session.owner && !!desktop.session.refresh;
  const active = (): boolean => watching && lastDesktop === desktop;
  const stop = (): void => { watching = false; clearTimeout(timer); };
  if (!desktop || !watching) return stop;
  const owner = desktop.session.owner || '';
  const expires = (): number => desktop.session.until;
  const schedule = (delay: number): void => {
    if (active() && Date.now() < expires()) timer = setTimeout(renew, Math.min(2147000000, Math.max(250, delay)));
  };
  const renew = async (): Promise<void> => {
    if (!active() || Date.now() >= expires()) return;
    try {
      const next = await renewDesktopPhoneSession(ctx, owner, active);
      if (!next || !active()) return;
      // The old grant's verified lifetime is the limit until the native engine
      // accepts the replacement for the same device and rechecks the target.
      await serialized(async (): Promise<string> => {
        if (!active() || Date.now() >= expires()) return '';
        const local = await startEngine(ctx.filesDir, next);
        if (active()) desktop.session = next;
        return local;
      });
      schedule(phoneRenewalAt(desktop.session) - Date.now());
    } catch (err) {
      if (!active()) return;
      const failure = err as Error;
      if (failure.message === '本机账号需要重新验证。' && failure.name !== PHONE_DIRECTORY_AUTH_REJECTED) {
        stop();
        await leavePhoneNetwork().catch(() => {});
        return;
      }
      schedule(2000);
    }
  };
  schedule(phoneRenewalAt(desktop.session) - Date.now());
  return stop;
}
export async function restorePhoneDesktop(endpoint: string, active: () => boolean): Promise<boolean> {
  const checkedEndpoint = await serialized(async (): Promise<string> => {
    const previous = lastDesktop;
    if (!previous || previous.endpoint !== endpoint || !active()) return '';
    const current = checked(await nativeNetwork.open(previous.peerId));
    return active() && lastDesktop === previous && current === endpoint ? current : '';
  });
  return !!checkedEndpoint;
}
export function leavePhoneNetwork(): Promise<string> {
  lastDesktop = undefined;
  return serialized(() => nativeNetwork.stop());
}


export function canSendDesktopFile(endpoint: string): boolean {
  return !!lastDesktop && lastDesktop.endpoint === endpoint;
}

export interface DesktopStreamPath {
  route: string;
  ms: number;
}

export async function readDesktopStreamPath(endpoint: string, playerRTT: number): Promise<DesktopStreamPath> {
  const desktop = lastDesktop;
  if (desktop && desktop.endpoint === endpoint) {
    try {
      const validRTT = Number.isInteger(playerRTT) && playerRTT > 0 && playerRTT <= 60000 ? playerRTT : 0;
      const value = JSON.parse(await nativeNetwork.streamPath(desktop.peerId, validRTT)) as DesktopStreamPath;
      if (lastDesktop === desktop && (value.route === 'direct' || value.route === 'relay') &&
        Number.isInteger(value.ms) && value.ms >= 0) return value;
    } catch {}
  }
  return { route: '', ms: 0 };
}

export async function selectAndSendDesktopFile(endpoint: string, context: common.UIAbilityContext,
  active: () => boolean, status: (text: string) => void): Promise<boolean> {
  const desktop = lastDesktop;
  if (!desktop || desktop.endpoint !== endpoint) throw new Error('请先连接要接收文件的电脑。');
  const options = new picker.DocumentSelectOptions();
  options.maxSelectNumber = 1;
  let selected: string[];
  try {
    selected = await new picker.DocumentViewPicker(context).select(options);
  } catch {
    if (!active()) return false;
    throw new Error('未能打开系统文件选择器。');
  }
  if (selected.length !== 1 || !active() || lastDesktop !== desktop) return false;
  let file: fs.File;
  let name: string;
  try {
    name = new fileUri.FileUri(selected[0]).name;
    file = await fs.open(selected[0], fs.OpenMode.READ_ONLY);
  } catch {
    throw new Error('无法读取所选文件，请选择保存在本机的文件。');
  }
  try {
    if (!active() || lastDesktop !== desktop) return false;
    status('等待电脑接收');
    let polling = false;
    const watch = setInterval(() => {
      if (!active() || polling) return;
      polling = true;
      nativeNetwork.fileStatus(desktop.peerId).then((value: string) => {
        const parts = value.split('/');
        const done = Number(parts[0]);
        const total = Number(parts[1]);
        if (active() && total > 0 && done > 0) {
          status(done >= total ? '正在校验' : '已发送 ' + Math.floor(100 * done / total) + '%');
        }
      }).catch(() => {}).finally(() => { polling = false; });
    }, 600);
    try {
      const result = await nativeNetwork.sendFile(desktop.peerId, file.fd, name);
      if (result === '!network-start') throw new Error('文件发送未能启动。');
      if (result.startsWith('!')) throw new Error(result.substring(1));
      return active();
    } finally {
      clearInterval(watch);
    }
  } finally {
    await fs.close(file);
  }
}

export function cancelDesktopFile(endpoint: string): void {
  if (lastDesktop && lastDesktop.endpoint === endpoint) {
    nativeNetwork.cancelFile(lastDesktop.peerId).catch(() => {});
  }
}

interface DesktopFileOffer {
  id: string;
  name: string;
  size: number;
}

export async function pollDesktopFile(endpoint: string, active: () => boolean,
  approve: (name: string, size: number) => Promise<boolean>): Promise<string> {
  const desktop = lastDesktop;
  if (!desktop || desktop.endpoint !== endpoint || !active()) return '';
  const value = await nativeNetwork.pollFile(desktop.peerId);
  if (!value || value.startsWith('!')) return '';
  const offer = JSON.parse(value) as DesktopFileOffer;
  let accepted = false;
  try {
    if (!active() || lastDesktop !== desktop || !await approve(offer.name, offer.size)) return '';
    if (!active() || lastDesktop !== desktop) return '';
    accepted = true;
    const result = await nativeNetwork.receiveFile(desktop.peerId, offer.id);
    if (result === '!network-start') throw new Error('未能启动文件接收。');
    if (result.startsWith('!')) throw new Error(result.substring(1));
    return offer.name;
  } finally {
    if (!accepted) await nativeNetwork.declineFile(desktop.peerId, offer.id).catch(() => {});
  }
}

export interface PhonePath {route:string;ms:number;stunChecked:number;stunAnswered:number;hasDirectCandidate:boolean;}
export async function phonePaths():Promise<Record<string,PhonePath>> {
  return JSON.parse(await nativeNetwork.paths()) as Record<string,PhonePath>;
}
