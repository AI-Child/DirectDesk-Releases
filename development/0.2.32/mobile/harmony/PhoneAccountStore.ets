import { asset } from '@kit.AssetStoreKit';
import { util } from '@kit.ArkTS';
import { preferences } from '@kit.ArkData';
import { cryptoFramework } from '@kit.CryptoArchitectureKit';
import { common } from '@kit.AbilityKit';
import { BusinessError } from '@kit.BasicServicesKit';
import { CryptoService } from '../CryptoService';
import { confirmPhoneSession, PHONE_DIRECTORY_AUTH_REJECTED, PhoneSession, phoneRenewalAt, renewPhoneSession } from './PhoneAccount';
import { phoneIdentityOrigin, phonePublishableKey } from './PhoneDeployment';

const alias = new util.TextEncoder().encodeInto('DirectDesk.phone.account.key.v1');
const codec = new util.Base64Helper();
const sessionKey: string = phonePublishableKey ? 'session:' + phoneIdentityOrigin : 'session';

export function savedPhoneAccountNeedsUnlock(error: Error): boolean {
  return (error as BusinessError).code === asset.ErrorCode.STATUS_MISMATCH;
}

function assetQuery(): asset.AssetMap {
  const q: asset.AssetMap = new Map();
  q.set(asset.Tag.ALIAS, alias);
  return q;
}
async function readKey(): Promise<string> {
  const q = assetQuery();
  q.set(asset.Tag.RETURN_TYPE, asset.ReturnType.ALL);
  const items = await asset.query(q);
  const key = items[0]?.get(asset.Tag.SECRET) as Uint8Array;
  if (!key || key.length !== 32) throw new Error('无法读取本机的登录密钥。');
  return codec.encodeToStringSync(key);
}
async function ensureKey(): Promise<string> {
  try { return await readKey(); }
  catch (err) { if ((err as BusinessError).code !== asset.ErrorCode.NOT_FOUND) throw new Error('鸿蒙系统未允许读取或保存登录密钥。'); }
  const data = assetQuery();
  data.set(asset.Tag.SECRET, cryptoFramework.createRandom().generateRandomSync(32).data);
  data.set(asset.Tag.ACCESSIBILITY, asset.Accessibility.DEVICE_UNLOCKED);
  data.set(asset.Tag.CONFLICT_RESOLUTION, asset.ConflictResolution.THROW_ERROR);
  try { await asset.add(data); }
  catch (err) { if ((err as BusinessError).code !== asset.ErrorCode.DUPLICATED) throw new Error('鸿蒙系统未允许读取或保存登录密钥。'); }
  return await readKey();
}
export async function savedPhoneAccount(ctx: common.UIAbilityContext): Promise<PhoneSession | undefined> {
  const prefs = await preferences.getPreferences(ctx, 'directdesk_phone_login');
  const value = await prefs.get(sessionKey,'') as string;
  if (!value) return undefined;
  const buffer = codec.decodeSync(value);
  if (CryptoService.getVersion(buffer) !== 2) throw new Error('保存的登录信息无法读取。');
  const session = JSON.parse(await CryptoService.decrypt(buffer,await readKey())) as PhoneSession;
  if (!session.access || !Number.isFinite(session.until) || (session.owner !== undefined &&
      (typeof session.owner !== 'string' || session.owner.length > 256))) throw new Error('保存的登录信息无效。');
  return session;
}
async function writeSession(ctx: common.UIAbilityContext, session: PhoneSession): Promise<void> {
  const encrypted = await CryptoService.encrypt(JSON.stringify(session),await ensureKey());
  const prefs = await preferences.getPreferences(ctx, 'directdesk_phone_login');
  await prefs.put(sessionKey,codec.encodeToStringSync(encrypted));
  await prefs.flush();
}
async function removeSession(ctx: common.UIAbilityContext): Promise<void> {
  const prefs = await preferences.getPreferences(ctx, 'directdesk_phone_login');
  await prefs.delete(sessionKey);
  await prefs.flush();
}

// Serialize rotation with sign-in and logout. A delayed renewal must never
// restore an account after logout or overwrite a newer rotated credential.
let edits:Promise<void>=Promise.resolve();
let rotationAccess: string = '';
function ordered<T>(action:()=>Promise<T>):Promise<T> {
  const task=edits.then(action);
  edits=task.then(()=>{},()=>{});
  return task;
}
export function savePhoneAccount(ctx:common.UIAbilityContext,s:PhoneSession):Promise<void> {
  return ordered(async ()=>{await writeSession(ctx,s); rotationAccess='';});
}
export function clearPhoneAccount(ctx:common.UIAbilityContext):Promise<void> {
  return ordered(async ()=>{await removeSession(ctx); rotationAccess='';});
}
function usable(s:PhoneSession):boolean {
  return !!s.owner && !s.ownerPending && Date.now()<phoneRenewalAt(s);
}
async function updateStoredSession(ctx: common.UIAbilityContext, current: PhoneSession, force: boolean): Promise<PhoneSession> {
  let saved = current;
  if (!saved.ownerPending) {
    if (!saved.owner && saved.until>Date.now()) {
      try {
        saved=await confirmPhoneSession(saved);
        await writeSession(ctx,saved);
      } catch (error) {
        if ((error as Error).name!==PHONE_DIRECTORY_AUTH_REJECTED) throw error as Error;
        force=true;
      }
    }
    if (!force && usable(saved)) return saved;
  }
  if (!saved.ownerPending || saved.until<=Date.now()) {
    const fresh=await renewPhoneSession(saved);
    const pending:PhoneSession={access:fresh.access,until:fresh.until,receivedAt:fresh.receivedAt,
      refresh:fresh.refresh,owner:saved.owner,ownerPending:true};
    await writeSession(ctx,pending);
    if (!rotationAccess) rotationAccess=saved.access;
    saved=pending;
  }
  const confirmed=await confirmPhoneSession(saved);
  await writeSession(ctx,confirmed);
  rotationAccess='';
  return confirmed;
}
export function currentPhoneSession(ctx: common.UIAbilityContext, s: PhoneSession, forceRenewal: boolean = false): Promise<PhoneSession> {
  return ordered(async ()=>{
    const saved=await savedPhoneAccount(ctx);
    if (!saved) throw new Error('本机账号需要重新验证。');
    if (saved.access!==s.access && !(saved.ownerPending && s.access===rotationAccess)) {
      throw new Error('账号状态已改变，请重新打开设备列表。');
    }
    // Reading storage creates a new object. Keep the original reference only
    // for an unchanged, verified grant. The panel uses it to distinguish a
    // read from a rotation when a directory rejection arrives concurrently.
    if (!forceRenewal && usable(saved) && saved.access === s.access &&
        saved.owner === s.owner && saved.ownerPending === s.ownerPending &&
        saved.refresh === s.refresh && saved.until === s.until && saved.receivedAt === s.receivedAt) {
      return s;
    }
    return updateStoredSession(ctx,saved,forceRenewal);
  });
}

export function renewDesktopPhoneSession(ctx: common.UIAbilityContext, owner: string,
  active: () => boolean): Promise<PhoneSession | undefined> {
  return ordered(async () => {
    if (!active()) return undefined;
    const saved = await savedPhoneAccount(ctx);
    if (!active()) return undefined;
    if (!saved || !owner || saved.owner !== owner) throw new Error('本机账号需要重新验证。');
    return updateStoredSession(ctx, saved, false);
  });
}
