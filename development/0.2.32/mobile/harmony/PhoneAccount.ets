// NetBird management publishes these public native-client settings. No client secret is used.
import { http } from '@kit.NetworkKit';
import { BusinessError, deviceInfo } from '@kit.BasicServicesKit';
import { accountDeviceCode, verificationPage } from './AccountLoginCode';
import { phoneManagementOrigin, phoneIdentityOrigin, phonePublishableKey } from './PhoneDeployment';

const issuer: string = phoneIdentityOrigin;
const management: string = phoneManagementOrigin + '/api';
const clientId: string = 'OmCFAucnUDoXEN8Hcm4fOR7H0LtqHLUP';
const audience: string = 'https://app.wiretrustee.com/';

interface ProviderChallenge {
  device_code: string;
  user_code: string;
  verification_uri: string;
  verification_uri_complete: string;
  interval: number;
  expires_in: number;
}
interface TokenReply {
  error?: string;
  error_code?: string;
  access_token?: string;
  token_type?: string;
  refresh_token?: string;
  expires_in?: number;
}
interface Owner { id: string; is_blocked?: boolean; pending_approval?: boolean; }
interface Peer {
  id: string;
  user_id: string;
  hostname: string;
  os?: string;
  ip?: string;
  connected: boolean;
  approval_required?: boolean;
  login_expired?: boolean;
}
export interface PhoneGrant { secret: string; code: string; interval: number; until: number; }
export interface PhoneSession { access: string; until: number; receivedAt?:number; refresh?:string; owner?:string; ownerPending?:boolean; }
export interface PhonePeer { kind?:string; id: string; name: string; online: boolean; address: string; }
export interface PhoneTokenStep { state: string; session?: PhoneSession; }
interface Reply { status: number; body: string; }

async function request(url: string, form: string = '', access: string = '', native: boolean = false): Promise<Reply> {
  // The HTTP runtime gained maxRedirects at API 23. Credentials only go to the fixed origin.
  if (deviceInfo.sdkApiVersion < 23) throw new Error('本机登录需要 API 23 或更高版本。');
  const req = http.createHttp();
  const headers: Record<string,string> = { 'Accept': 'application/json' };
  if (access) headers['Authorization'] = 'Bearer ' + access;
  if (native) headers['apikey'] = phonePublishableKey;
  if (form) headers['Content-Type'] = native ? 'application/json' : 'application/x-www-form-urlencoded';
  try {
    const res = await req.request(url, {
      method: form ? http.RequestMethod.POST : http.RequestMethod.GET,
      header: headers, extraData: form || undefined, usingCache: false,
      expectDataType: http.HttpDataType.STRING, connectTimeout: 10000, readTimeout: 12000,
      maxLimit: access ? 8388608 : 65536, maxRedirects: 0
    });
    return { status: res.responseCode, body: res.result as string };
  } finally { req.destroy(); }
}

export function phoneLoginIsNative(): boolean { return !!phonePublishableKey; }

interface PasswordBody { email: string; password: string; }
interface RefreshBody { refresh_token: string; }

export async function signInPhone(email: string, password: string): Promise<PhoneSession> {
  if (!phoneLoginIsNative()) throw new Error('当前账号服务不支持客户端密码登录。');
  const identifier = email.trim();
  if (!identifier || identifier.length > 254 || !password || password.length > 1024) {
    throw new Error('请填写有效的邮箱和密码。');
  }
  const body: PasswordBody = { email: identifier, password: password };
  const res = await request(issuer + '/token?grant_type=password', JSON.stringify(body), '', true);
  if (res.status === 400 || res.status === 401) throw new Error('邮箱或密码不正确。');
  if (res.status !== 200) throw new Error('暂时无法登录，请稍后重试。');
  const session = asSession(JSON.parse(res.body) as TokenReply);
  if (!session.refresh) throw new Error('账号服务未签发续期授权。');
  return session;
}

export async function revokePhoneSession(session: PhoneSession): Promise<void> {
  if (!phoneLoginIsNative()) return;
  const live = session.until > Date.now() ? session : await renewPhoneSession(session);
  const res = await request(issuer + '/logout?scope=local', '{}', live.access, true);
  if (res.status !== 204 && res.status !== 200 && res.status !== 401) throw new Error('账号服务暂时无法确认退出。');
}

export async function beginPhoneLogin(): Promise<PhoneGrant> {
  if (phoneLoginIsNative()) throw new Error('当前账号服务使用客户端密码登录。');
  const res = await request(issuer + '/oauth/device/code', 'client_id=' + clientId +
    '&scope=openid%20offline_access&audience=' + encodeURIComponent(audience));
  if (res.status !== 200) throw new Error('账号服务未能生成登录码，请重试。');
  const c = JSON.parse(res.body) as ProviderChallenge;
  if (typeof c.user_code !== 'string' || !c.user_code || typeof c.verification_uri_complete !== 'string' ||
      accountDeviceCode(c.verification_uri_complete) !== c.user_code ||
      c.verification_uri !== issuer + '/activate' || verificationPage(c.user_code) !== c.verification_uri_complete ||
      typeof c.device_code !== 'string' || !c.device_code || c.device_code.length > 4096 || c.device_code === c.user_code ||
      !Number.isInteger(c.expires_in) || c.expires_in <= 0 || c.expires_in > 1800 ||
      (c.interval !== undefined && (!Number.isInteger(c.interval) || c.interval < 0 || c.interval > 120))) {
    throw new Error('账号服务返回了无效的登录码。');
  }
  return { secret:c.device_code, code:c.user_code, interval:Math.max(c.interval || 5, 1), until:Date.now()+c.expires_in*1000 };
}

export async function checkPhoneLogin(grant: PhoneGrant): Promise<PhoneTokenStep> {
  if (Date.now() >= grant.until) throw new Error('登录码已过期。');
  let res: Reply;
  try {
    res = await request(issuer+'/oauth/token', 'grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Adevice_code&client_id=' +
      clientId + '&device_code=' + encodeURIComponent(grant.secret));
  } catch (err) {
    const code = (err as BusinessError).code;
    if ([2300006, 2300007, 2300028, 2300052, 2300055, 2300056].includes(code)) {
      return { state:'network' };
    }
    throw new Error('账号服务连接失败。');
  }
  if (res.status >= 500 || res.status === 408) return { state:'network' };
  if (res.status === 429) return { state:'slow' };
  const t = JSON.parse(res.body) as TokenReply;
  if (res.status !== 200) {
    if (t.error === 'authorization_pending') return { state:'pending' };
    if (t.error === 'slow_down') return { state:'slow' };
    if (t.error === 'access_denied') throw new Error('已取消本次授权。');
    throw new Error('登录请求已失效，请重新登录。');
  }
  return { state:'approved', session:asSession(t) };
}

function asSession(t:TokenReply, previous?:string):PhoneSession {
  if (!t.access_token || t.access_token.length > 32000 || /[^\x21-\x7E]/.test(t.access_token) ||
      t.token_type?.toLowerCase() !== 'bearer' || !t.expires_in || !Number.isInteger(t.expires_in) || t.expires_in < 1) {
    throw new Error('账号服务未返回有效的登录凭据。');
  }
  const refresh=t.refresh_token===undefined ? previous : t.refresh_token;
  if (refresh!==undefined && (!refresh || typeof refresh!=='string' || refresh.length>32768 || /[^\x21-\x7e]/.test(refresh))) {
    throw new Error('账号服务返回了无效的续期授权。');
  }
  const receivedAt=Date.now();
  return {access:t.access_token,until:receivedAt+t.expires_in*1000,receivedAt:receivedAt,refresh:refresh};
}

export function phoneRenewalAt(session:PhoneSession):number {
  if (!session.refresh) return session.until;
  const receivedAt=session.receivedAt;
  // Older saved sessions don't have a receipt time and retain their old margin.
  const lead=receivedAt!==undefined && Number.isFinite(receivedAt) && receivedAt>0 && receivedAt<session.until
    ? Math.min(60000,Math.floor((session.until-receivedAt)/4)) : 60000;
  return session.until-lead;
}

export async function renewPhoneSession(old:PhoneSession):Promise<PhoneSession> {
  if (!old.refresh) throw new Error('本机账号需要重新验证。');
  const native = phoneLoginIsNative();
  const body: RefreshBody = { refresh_token: old.refresh };
  const res = native ? await request(issuer + '/token?grant_type=refresh_token', JSON.stringify(body), '', true) :
    await request(issuer+'/oauth/token','grant_type=refresh_token&client_id='+clientId+'&refresh_token='+encodeURIComponent(old.refresh));
  if (res.status===400 || res.status===401 || (native && (res.status===403 || res.status===422))) {
    let d:TokenReply;
    try { d=JSON.parse(res.body) as TokenReply; }
    catch { throw new Error('续期服务暂时不可用。'); }
    const denied = ['refresh_token_not_found', 'refresh_token_already_used', 'session_not_found', 'session_expired',
      'user_banned', 'user_not_found'];
    if (d && (native && d.error_code ? denied.includes(d.error_code) :
      d.error==='invalid_grant' || d.error==='access_denied')) {
      throw new Error('本机账号需要重新验证。');
    }
  }
  if (res.status!==200) throw new Error('续期服务暂时不可用。');
  return asSession(JSON.parse(res.body) as TokenReply,old.refresh);
}

export const PHONE_DIRECTORY_AUTH_REJECTED = 'PhoneDirectoryAuthRejected';
export const PHONE_DIRECTORY_FORBIDDEN = 'PhoneDirectoryForbidden';

function directoryAuthError(): Error {
  const error = new Error('本机账号需要重新验证。');
  error.name = PHONE_DIRECTORY_AUTH_REJECTED;
  return error;
}

async function directory(path: string, session: PhoneSession): Promise<string> {
  if (Date.now() >= session.until) throw directoryAuthError();
  const res = await request(management+path, '', session.access);
  if (res.status === 401) throw directoryAuthError();
  if (res.status === 403) {
    const error = new Error('当前无法访问设备目录。');
    error.name = PHONE_DIRECTORY_FORBIDDEN;
    throw error;
  }
  if (res.status !== 200) throw new Error('账号服务未能返回设备目录，请稍后刷新。');
  return res.body;
}
function deviceKind(os:string,name:string):string {
  const system=os.toLowerCase();
  if(system.includes('windows')) return 'computer';
  if(system.includes('tvos') || system.includes('android tv')) return 'tv';
  if(system.includes('ipados') || system.includes('tablet')) return 'tablet';
  if(name.toLowerCase().startsWith('phone-') || system.includes('android') || system.includes('ios') || system.includes('harmony')) return 'phone';
  if(!system || system.includes('linux') || system.includes('darwin') || system.includes('mac')) return 'computer';
  return 'other';
}
async function confirmedOwner(session: PhoneSession): Promise<string> {
  const owner = JSON.parse(await directory('/users/current',session)) as Owner;
  if (!owner || typeof owner.id !== 'string' || !owner.id.trim() || owner.id.length > 256) {
    throw new Error('账号服务暂未返回有效的账号信息。');
  }
  if (owner.is_blocked || owner.pending_approval || (session.owner && session.owner !== owner.id)) {
    throw new Error('本机账号需要重新验证。');
  }
  return owner.id;
}
export async function confirmPhoneSession(session: PhoneSession): Promise<PhoneSession> {
  const owner=await confirmedOwner(session);
  return {access:session.access,until:session.until,receivedAt:session.receivedAt,refresh:session.refresh,owner:owner,ownerPending:false};
}
export async function phoneDevices(session: PhoneSession, verifiedOwner?: (id: string) => void): Promise<PhonePeer[]> {
  if (session.ownerPending) throw new Error('正在确认账号，请稍候。');
  const owner=await confirmedOwner(session);
  const peers = JSON.parse(await directory('/peers',session)) as Peer[];
  if (!Array.isArray(peers)) throw new Error('设备列表格式有误。');
  const devices: PhonePeer[] = [];
  const seen = new Set<string>();
  for (const p of peers) {
    if (!p || p.user_id !== owner || p.approval_required || typeof p.id !== 'string' || !p.id ||
        typeof p.hostname !== 'string' || !p.hostname.toLowerCase().startsWith('directdesk-') || seen.has(p.id)) continue;
    const name = p.hostname.substring(11);
    if (!name) continue;
    seen.add(p.id);
    devices.push({ id:p.id, name:name,kind:deviceKind(p.os || '',name), address:typeof p.ip === 'string' ? p.ip : '', online:p.connected === true && !p.login_expired });
  }
  if (verifiedOwner) verifiedOwner(owner);
  return devices;
}
