import { fileIo as fs } from '@kit.CoreFileKit';
import { cryptoFramework } from '@kit.CryptoArchitectureKit';
import { util } from '@kit.ArkTS';

export interface ProfileEntry { time:number; value:string; }
export type ProfileFields = Record<string,ProfileEntry>;

function folder(dir:string, owner:string):string {
  if (!owner) throw new Error('账号未验证');
  const hash = cryptoFramework.createMd('SHA256');
  hash.updateSync({data:new util.TextEncoder().encodeInto(owner)});
  const key = Array.from(hash.digestSync().data).map((b:number) => b.toString(16).padStart(2,'0')).join('');
  return dir + '/personal-' + key;
}
function read(path:string):ProfileFields {
  if (!fs.accessSync(path)) return {};
  if (fs.statSync(path).size > 524288) throw new Error('资料过大');
  return JSON.parse(fs.readTextSync(path)) as ProfileFields;
}
export function profileFields(dir:string, owner:string):ProfileFields {
  const path = folder(dir,owner);
  const result = read(path+'/mine.json');
  const remote = read(path+'/peers.json');
  Object.keys(remote).forEach((k:string) => {
    const a = result[k], b = remote[k];
    if (!a || b.time > a.time || (b.time === a.time && b.value > a.value)) result[k] = b;
  });
  return result;
}
export function getProfileValue(fields:ProfileFields,key:string):string {
  return fields[key]?.value || '';
}
export function writeProfileField(dir:string,owner:string,key:string,value:string,importLegacy:boolean=false):void {
  if (!/^(profile|alias-[a-zA-Z0-9_.-]{1,128})$/.test(key)) throw new Error('设备标识无效');
  if (key !== 'profile' && (value.length > 40 || /[\u0000-\u001f\u007f]/.test(value))) throw new Error('设备名称无效');
  const path = folder(dir,owner);
  if (!fs.accessSync(path)) fs.mkdirSync(path);
  const merged = profileFields(dir,owner);
  if (importLegacy && merged[key]) return;
  const local = read(path+'/mine.json');
  local[key] = {time:importLegacy ? 1 : Math.max(Date.now(), (merged[key]?.time || 0)+1), value:value};
  const bytes = new util.TextEncoder().encodeInto(JSON.stringify(local));
  if (bytes.length > 524288) throw new Error('资料过大');
  const file = fs.openSync(path+'/mine.tmp',fs.OpenMode.CREATE|fs.OpenMode.TRUNC|fs.OpenMode.WRITE_ONLY);
  try {
    if (fs.writeSync(file.fd,bytes.buffer as ArrayBuffer) !== bytes.length) throw new Error('写入不完整');
    fs.fsyncSync(file.fd);
  } finally { fs.closeSync(file); }
  fs.renameSync(path+'/mine.tmp',path+'/mine.json');
}
