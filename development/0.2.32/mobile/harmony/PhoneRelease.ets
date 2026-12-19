import { http } from '@kit.NetworkKit';

const feedUrl: string = 'https://api.github.com/repositories/1481600405/contents/harmony-update.json?ref=main';
const alternateFeedUrl: string = 'https://raw.githubusercontent.com/AI-Child/DirectDesk-Releases/main/harmony-update.json';
const releaseBase: string = 'https://github.com/AI-Child/DirectDesk-Releases/releases/tag/harmony-v';

export interface PhoneRelease {
  bundle: string;
  version: string;
  build: number;
  distribution: string;
  appGalleryId?: string;
}

export function comparePhoneVersions(left: string, right: string): number {
  const valid = /^(0|[1-9][0-9]{0,4})\.(0|[1-9][0-9]{0,4})\.(0|[1-9][0-9]{0,4})$/;
  if (!valid.test(left) || !valid.test(right)) throw new Error('version');
  const a = left.split('.');
  const b = right.split('.');
  for (let i = 0; i < a.length; i++) {
    const difference = Number(a[i]) - Number(b[i]);
    if (difference !== 0) return difference;
  }
  return 0;
}

export function phoneReleasePage(version: string, build: number): string {
  comparePhoneVersions(version, version);
  return releaseBase + version + '-build.' + build;
}

async function requestFeed(url: string, accept: string): Promise<http.HttpResponse | undefined> {
  const req = http.createHttp();
  try {
    return await req.request(url, {
      method: http.RequestMethod.GET, header: { 'Accept': accept, 'User-Agent': 'DirectDesk-Harmony' },
      usingCache: false, expectDataType: http.HttpDataType.STRING, connectTimeout: 8000,
      readTimeout: 12000, maxLimit: 32768
    });
  } catch { return undefined;
  } finally { req.destroy(); }
}

export async function getPhoneRelease(): Promise<PhoneRelease> {
  let res = await requestFeed(feedUrl, 'application/vnd.github.raw+json');
  const status = res?.responseCode ?? 0;
  if (status === 0 || status === 403 || status === 404 || status === 408 || status === 429 ||
      (status >= 500 && status < 600)) {
    res = await requestFeed(alternateFeedUrl, 'application/json');
  }
  if (!res || res.responseCode !== 200 || typeof res.result !== 'string' || res.result.length > 32768) {
    throw new Error('network');
  }
  const value = JSON.parse(res.result) as PhoneRelease;
  if (value.bundle !== 'com.directdesk.remote' || typeof value.version !== 'string' ||
      (value.distribution !== 'developer' && value.distribution !== 'appgallery')) throw new Error('channel');
  comparePhoneVersions(value.version, value.version);
  if (!Number.isSafeInteger(value.build) || value.build <= 0) throw new Error('build');
  if (value.distribution === 'appgallery' && !/^C[0-9]{4,15}$/.test(value.appGalleryId || '')) throw new Error('store');
  return value;
}
