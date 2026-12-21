/* Run the account workflow with the DevEco TypeScript compiler and controlled I/O.
 * The build() layout is compiled separately by hvigor. No personal accounts are used.
 */
const { readFileSync } = require('node:fs');
const { resolve, join } = require('node:path');
const vm = require('node:vm');
const assert = require('node:assert/strict');
const sdk = process.env.DEVECO_SDK_HOME || 'D:/Huawei/DevEco Studio 26/sdk';
const ts = require(join(sdk, 'default/openharmony/ets/build-tools/ets-loader/node_modules/typescript/lib/typescript.js'));
const sourceDir = resolve(__dirname, '../mobile/harmony');
const previousNetwork = process.argv[2] ? resolve(process.argv[2]) : undefined;
function compile(filename, imports, panel = false, overrides = {}, directory = sourceDir) {
  let src = readFileSync(join(directory,filename + '.ets'), 'utf8');
  if (panel) {
    src = src.split('  build() {')[0] + '}';
    src = src.replace('@Component','').replaceAll('@State ', '').replaceAll('@Link ', '').replaceAll('@Prop ', '').replace('export struct ', 'export class ');
  }
  const code = ts.transpileModule(src,{compilerOptions:{target:ts.ScriptTarget.ES2020,module:ts.ModuleKind.CommonJS}}).outputText;
  const exports = {};
  vm.runInNewContext(code, {exports,require:n=>imports[n],Date,Number,Math,JSON,Error,Set,setTimeout,clearTimeout,encodeURIComponent,...overrides});
  return exports;
}
const codes = compile('AccountLoginCode',{});
let transport;
const http = {
  RequestMethod:{GET:'GET',POST:'POST'},HttpDataType:{STRING:'STRING'},
  createHttp() { return {request: (url,opts)=>transport(url,opts), destroy() {}}; }
};
const cloudConfig = compile('PhoneDeployment',{});
const nativeConfig = {phoneManagementOrigin:'https://directdesk.example.test',
  phoneIdentityOrigin:'https://directdesk.example.test/auth/v1',phonePublishableKey:'sb_publishable_fixture'};
const dependencies = {'@kit.NetworkKit':{http},'@kit.BasicServicesKit':{deviceInfo:{sdkApiVersion:24}},'./AccountLoginCode':codes};
const service = compile('PhoneAccount',{...dependencies,'./PhoneDeployment':cloudConfig});
const native = compile('PhoneAccount',{...dependencies,'./PhoneDeployment':nativeConfig});
const session = {access:'test-only',until:Date.now()+60000};
const grant = {secret:'test-device',code:'TEST-CODE',until:session.until,interval:5};

async function verifyOpenDesktopRenewal() {
  let now = 1000000;
  const timers = new Map();
  let nextTimer = 0;
  const started = [];
  let opens = 0;
  let stops = 0;
  const current = {owner:'fixture-owner',access:'old',refresh:'old-refresh',receivedAt:now,until:now+22000};
  const live = {owner:current.owner,access:'new',refresh:'new-refresh',receivedAt:now+18500,until:now+40500};
  let exchanges = 0;
  let revoked = false;
  const network = compile('PhoneNetwork',{
    './PhoneAccount':service,
    './PhoneAccountStore':{
      renewDesktopPhoneSession:async (_,owner,active)=>{
        assert.equal(owner,current.owner);
        assert.equal(active(),true);
        exchanges++;
        if (revoked) throw new Error('本机账号需要重新验证。');
        if (exchanges===1) throw new Error('temporary issuer outage');
        return live;
      }
    },
    'libdirectdesk_wireless.so':{default:{
      start:async (_,access)=>{
        started.push(access);
        if (access==='new' && started.length===2) return '!management-unavailable';
        return '100.64.0.8';
      },
      open:async ()=>{ opens++; return '127.128.0.2'; },
      stop:async ()=>{ stops++; return ''; }
    }}
  },false,{
    Date:{now:()=>now},
    setTimeout:(run,delay)=>{ const id=++nextTimer; timers.set(id,{run,delay}); return id; },
    clearTimeout:(id)=>{ timers.delete(id); }
  });
  async function advance(delay) {
    assert.equal(timers.size,1);
    const [id,entry]=timers.entries().next().value;
    assert.equal(entry.delay,delay);
    timers.delete(id);
    now += delay;
    await entry.run();
  }
  const ctx={filesDir:'private-test-files'};
  const endpoint=await network.connectPhoneNetwork(ctx.filesDir,current,'fixture-desktop',()=>true);
  network.keepDesktopAuthorization(ctx,'unrelated-lan-endpoint')();
  assert.equal(timers.size,0);
  network.keepDesktopAuthorization(ctx,endpoint);
  await advance(16500);
  assert.deepEqual(started,['old']);
  await advance(2000);
  assert.deepEqual(started,['old','new']);
  assert.equal(stops,0);
  await advance(2000);
  assert.deepEqual(started,['old','new','new']);
  assert.equal(opens,1);
  revoked=true;
  await advance(14500);
  assert.equal(stops,1);
  assert.equal(timers.size,0);
  assert.equal(network.canSendDesktopFile(endpoint),false);
  const next={...live,receivedAt:now,until:now+22000};
  await network.connectPhoneNetwork(ctx.filesDir,next,'fixture-desktop',()=>true);
  network.keepDesktopAuthorization(ctx,endpoint)();
  assert.equal(timers.size,0);
  network.keepDesktopAuthorization(ctx,endpoint);
  const beforeExpiry = started.length;
  now = next.until + 1;
  await advance(16500);
  assert.equal(started.length,beforeExpiry);
  assert.equal(timers.size,0);
  console.log('PASS open Harmony desktop renews after a transient failure without opening a new stream, stops on revoke or page close.');
}

async function main() {
  await verifyOpenDesktopRenewal();
  assert.equal(service.phoneLoginIsNative(),false);
  assert.equal(native.phoneLoginIsNative(),true);
  const queue = [
    ['/auth/v1/token?grant_type=password',{email:'test@example.invalid',password:'temporary'},200,
      {token_type:'bearer',access_token:'native-access',refresh_token:'native-refresh',expires_in:22}],
    ['/api/users/current',undefined,200,{id:'owner'}],
    ['/auth/v1/token?grant_type=refresh_token',{refresh_token:'native-refresh'},200,
      {token_type:'bearer',access_token:'native-rotated',refresh_token:'native-fresh',expires_in:22}],
    ['/auth/v1/logout?scope=local',{},204,undefined],
    ['/auth/v1/token?grant_type=refresh_token',{refresh_token:'native-fresh'},400,{error_code:'refresh_token_not_found'}]
  ];
  transport=async (url,opts)=>{
    const [path,data,status,reply]=queue.shift();
    assert.equal(url,nativeConfig.phoneManagementOrigin+path);
    assert.equal(opts.maxRedirects,0);
    if (data!==undefined) {
      assert.equal(opts.header.apikey,nativeConfig.phonePublishableKey);
      assert.equal(opts.header['Content-Type'],'application/json');
      assert.deepEqual(JSON.parse(opts.extraData),data);
    } else {
      assert.equal(opts.header.apikey,undefined);
      assert.equal(opts.header.Authorization,'Bearer native-access');
    }
    if (path.includes('/logout')) assert.equal(opts.header.Authorization,'Bearer native-rotated');
    return {responseCode:status,result:JSON.stringify(reply)};
  };
  const signed=await native.signInPhone(' test@example.invalid ','temporary');
  assert.equal((await native.confirmPhoneSession(signed)).owner,'owner');
  const rotated=await native.renewPhoneSession(signed);
  assert.equal(rotated.refresh,'native-fresh');
  await native.revokePhoneSession(rotated);
  await assert.rejects(()=>native.renewPhoneSession(rotated),/重新验证/);
  await assert.rejects(()=>native.beginPhoneLogin(),/客户端密码登录/);
  assert.equal(queue.length,0);
  for (const [status, body] of [[401,'gateway'], [403,'<html>policy</html>'],
      [400,'{"error":"invalid_grant","error_code":"unexpected_failure"}'],
      [409,'{"error":"invalid_grant"}'], [429,'{"error_code":"session_expired"}']]) {
    transport=async ()=>({responseCode:status,result:body});
    await assert.rejects(()=>native.renewPhoneSession(rotated),/暂时不可用/);
  }
  for (const [status, code] of [[403,'session_not_found'], [422,'session_expired'],
      [403,'user_banned'], [401,'user_not_found'], [400,'refresh_token_already_used']]) {
    transport=async ()=>({responseCode:status,result:JSON.stringify({error_code:code})});
    await assert.rejects(()=>native.renewPhoneSession(rotated),/重新验证/);
  }
  for (const errorCode of [2300006,2300007,2300028,2300052,2300055,2300056]) {
    transport = async () => { throw {code:errorCode}; };
    assert.equal((await service.checkPhoneLogin(grant)).state,'network');
  }
  transport = async () => { throw {code:2300060}; };
  await assert.rejects(()=>service.checkPhoneLogin(grant));
  for (const status of [408,503,429]) {
    transport = async ()=>({responseCode:status,result:'unavailable'});
    assert.equal((await service.checkPhoneLogin(grant)).state,status===429?'slow':'network');
  }
  transport = async ()=>({responseCode:400,result:'{"error":"access_denied"}'});
  await assert.rejects(()=>service.checkPhoneLogin(grant),/取消/);
  transport=async (url,opt)=>{
    assert.equal(new URL(url).origin,'https://login.netbird.io');
    assert.match(opt.extraData,/grant_type=refresh_token/);
    return {responseCode:200,result:JSON.stringify({token_type:'Bearer',access_token:'fresh',refresh_token:'rotated',expires_in:3600})};
  };
  const renewed=await service.renewPhoneSession({...session,refresh:'test-grant'});
  assert.equal(renewed.access,'fresh');assert.equal(renewed.refresh,'rotated');
  transport=async ()=>({responseCode:400,result:'{"error":"invalid_grant"}'});
  await assert.rejects(()=>service.renewPhoneSession(renewed),/重新验证/);
  transport=async ()=>({responseCode:401,result:'unauthorized'});
  await assert.rejects(()=>service.phoneDevices(renewed),{name:service.PHONE_DIRECTORY_AUTH_REJECTED});
  transport=async ()=>({responseCode:403,result:'<html>policy</html>'});
  await assert.rejects(()=>service.phoneDevices(renewed),{name:'PhoneDirectoryForbidden'});
  transport=async ()=>({responseCode:503,result:'unavailable'});
  await assert.rejects(()=>service.phoneDevices(renewed),err=>err.name!==service.PHONE_DIRECTORY_AUTH_REJECTED);
  const offlineRow={id:'mine',hostname:'directdesk-phone-x7',user_id:'owner',connected:false,login_expired:false};
  transport=async url=>({responseCode:200,result:JSON.stringify(url.endsWith('/users/current') ? {id:'owner'} :
    [offlineRow,{...offlineRow,id:'expired',login_expired:true},{...offlineRow,id:'unknown',connected:undefined},
      {...offlineRow,id:'pending',approval_required:true},{...offlineRow,id:'foreign',user_id:'someone'}])});
  const rows=await service.phoneDevices({...renewed,owner:'owner'});
  assert.deepEqual(Array.from(rows,p=>p.disconnected),[true,false,false]);
  const calls = [];
  const storage = {
    savePhoneAccount:async (_,value)=>{assert.equal(value.access,session.access);calls.push('save');},
    savedPhoneAccount:async ()=>session,
    currentPhoneSession:async (_,value)=>value,
    clearPhoneAccount:async ()=>{calls.push('clear');}
  };
  let directoryAvailable = false;
  const account = {
    phoneLoginIsNative:service.phoneLoginIsNative,
    revokePhoneSession:service.revokePhoneSession,
    PHONE_DIRECTORY_AUTH_REJECTED:service.PHONE_DIRECTORY_AUTH_REJECTED,
    PHONE_DIRECTORY_FORBIDDEN:service.PHONE_DIRECTORY_FORBIDDEN,
    phoneRenewalAt:service.phoneRenewalAt,
    checkPhoneLogin: async ()=>({state:'approved',session}),
    phoneDevices: async ()=>{ calls.push('list'); if(!directoryAvailable)throw new Error('offline'); return [{id:'p',name:'办公室',online:true}]; }
  };
  const panelImports = {
    '../service/network/PhoneNetwork':{joinPhoneNetwork:async ()=>'100.64.0.7', leavePhoneNetwork:async ()=>'', connectPhoneNetwork:async ()=> '127.128.0.2'},
    '../service/network/PhoneAccount':account,'../service/network/PhoneAccountStore':storage,
    '../service/network/AccountLoginCode':codes
  };
  const {PhoneAccountPanel} = compile('PhoneAccountPanel', panelImports,true);
  const ui = new PhoneAccountPanel();ui.getUIContext = ()=>({getHostContext:()=>({})});
  ui.code=grant.code;
  await ui.poll(grant,ui.epoch);
  assert.deepEqual(calls,['save','list']);assert.equal(ui.signedIn,true);
  assert.equal(ui.code,'');assert.match(ui.note,/重试/);
  directoryAvailable=true;
  await ui.refresh();assert.equal(ui.devices[0].name,'办公室');
  const reopened = new PhoneAccountPanel();reopened.getUIContext=ui.getUIContext;
  await reopened.restore();assert.equal(reopened.devices[0].id,'p');assert.equal(reopened.signedIn,true);
  await reopened.logout();assert.equal(reopened.signedIn,false);assert.equal(calls.at(-1),'clear');

  const refreshable = {...session,until:Date.now()+3600000,refresh:'valid-renewal'};
  function unauthorized() {
    const error = new Error('本机账号需要重新验证。');
    error.name = service.PHONE_DIRECTORY_AUTH_REJECTED;
    return error;
  }
  async function restoreWithRejectedAccess(mode, previous=refreshable) {
    const seen = {credentialTypes:[],forced:0};
    let directoryReady = mode !== 'still rejected';
    const panel = new PhoneAccountPanel();
    panel.getUIContext = ui.getUIContext;
    storage.savedPhoneAccount = async () => previous;
    storage.currentPhoneSession = async (_,value,force) => {
      if (!force) return value;
      seen.forced++;
      assert.equal(value,previous);
      if (mode==='unavailable') throw new Error('续期服务暂时不可用。');
      if (mode==='revoked') throw new Error('本机账号需要重新验证。');
      return renewed;
    };
    account.phoneDevices = async value => {
      seen.credentialTypes.push(value===renewed ? 'new' : 'saved');
      if (value!==renewed || !directoryReady) throw unauthorized();
      return [{id:'p',name:'办公室',online:true}];
    };
    await panel.restore();
    panel.cancel();
    return {panel,seen,restoreDirectory:()=>{directoryReady=true;}};
  }
  const recovered = await restoreWithRejectedAccess('renewable');
  assert.deepEqual(recovered.seen,{credentialTypes:['saved','new'],forced:1});
  assert.equal(recovered.panel.devices[0].id,'p');assert.equal(recovered.panel.signedIn,true);
  const revoked = await restoreWithRejectedAccess('revoked');
  assert.equal(revoked.seen.forced,1);assert.equal(revoked.panel.signedIn,false);
  const rejected = await restoreWithRejectedAccess('still rejected');
  assert.deepEqual(rejected.seen,{credentialTypes:['saved','new'],forced:1});
  assert.equal(rejected.panel.signedIn,true);
  const clearsBeforeDirectoryRetry = calls.filter(call=>call==='clear').length;
  await rejected.panel.refresh();
  rejected.restoreDirectory();
  await rejected.panel.refresh();
  rejected.panel.cancel();
  assert.deepEqual(rejected.seen,{credentialTypes:['saved','new','new','new'],forced:1});
  assert.equal(rejected.panel.devices[0].id,'p');
  assert.equal(calls.filter(call=>call==='clear').length,clearsBeforeDirectoryRetry);
  const unavailable = await restoreWithRejectedAccess('unavailable');
  assert.equal(unavailable.seen.forced,1);assert.equal(unavailable.panel.signedIn,true);
  const missing = await restoreWithRejectedAccess('no refresh',session);
  assert.deepEqual(missing.seen,{credentialTypes:['saved'],forced:0});
  assert.equal(missing.panel.signedIn,false);
  // A 401 received by the periodic presence poll has to enter the same
  // renewal path as a manual refresh. A stale poll must not revive a logout.
  const pollPanel = new PhoneAccountPanel();
  pollPanel.getUIContext=ui.getUIContext;
  pollPanel.session=refreshable;pollPanel.ownerId='owner';pollPanel.localAddress='self';
  pollPanel.signedIn=true;pollPanel.busy=false;
  pollPanel.devices=[{id:'stale',online:true}];
  let forcedPolls=0;
  storage.currentPhoneSession=async (_,value,force)=>{
    if(!force)return value;
    forcedPolls++;return renewed;
  };
  account.phoneDevices=async ()=>{throw new Error('network');};
  await pollPanel.updatePresence();
  assert.equal(pollPanel.devices[0].id,'stale');assert.equal(forcedPolls,0);
  const beforeDeny = calls.filter(c=>c==='clear').length;
  let leaves=0;
  panelImports['../service/network/PhoneNetwork'].leavePhoneNetwork=async()=>{leaves++;};
  account.phoneDevices=async ()=>{const e=new Error('denied');e.name='PhoneDirectoryForbidden';throw e;};
  await pollPanel.updatePresence();
  assert.equal(pollPanel.devices.length,0,'403 must hide previously authorized peers');
  assert.equal(pollPanel.signedIn,true);
  assert.equal(pollPanel.session,refreshable);
  assert.equal(leaves,1);
  assert.equal(pollPanel.localAddress,'');
  assert.equal(forcedPolls,0);
  assert.equal(calls.filter(c=>c==='clear').length,beforeDeny);
  account.phoneDevices=async (_,owner)=>{owner('owner');return [{id:'back',online:true}];};
  await pollPanel.refresh();
  await new Promise(resolve=>setImmediate(resolve));
  assert.equal(pollPanel.localAddress,'100.64.0.7');
  assert.equal(pollPanel.devices[0].id,'back');
  assert.equal(forcedPolls,0);
  account.phoneDevices=async (value,owner)=>{
    if(value!==renewed)throw unauthorized();
    owner('owner');return [{id:'verified',name:'home',online:true}];
  };
  await pollPanel.updatePresence();
  assert.equal(forcedPolls,1,'periodic 401 should trigger one renewal');
  assert.equal(pollPanel.session,renewed);
  assert.equal(pollPanel.devices[0].id,'verified');
  let rejectOldPoll;
  account.phoneDevices=()=>new Promise((_,reject)=>{rejectOldPoll=reject;});
  const obsoletePoll=pollPanel.updatePresence();
  pollPanel.cancel();rejectOldPoll(unauthorized());await obsoletePoll;
  assert.equal(forcedPolls,1);
  console.log('PASS background 401 renewal, 403 roster removal without logout, transient failure and stale poll cancellation');
  storage.currentPhoneSession=async (_,value)=>value;

  // The panel can outlive its network connection after a background/foreground cycle.
  // A working directory alone is insufficient evidence that the phone is reachable.
  const idle = new PhoneAccountPanel();
  idle.getUIContext=ui.getUIContext;
  idle.session=refreshable;idle.signedIn=true;idle.ownerId='owner';idle.busy=false;
  idle.localAddress='100.64.0.7';idle.selfId='mine';
  const self={id:'mine',address:idle.localAddress,online:false,disconnected:true};
  let observed=self, stops=0,starts=0;
  const beforeRecoveryClear=calls.filter(c=>c==='clear').length;
  account.phoneDevices=async (_,owner)=>{owner('owner');return [observed,{id:'pc',online:true}];};
  const net=panelImports['../service/network/PhoneNetwork'];
  net.leavePhoneNetwork=async()=>{stops++;return '';};
  net.joinPhoneNetwork=async(_,v)=>{assert.equal(v,refreshable);starts++;return self.address;};
  const pollTwice=async()=>{await idle.updatePresence();await idle.updatePresence();};
  await idle.updatePresence();
  assert.equal(stops,0,'one offline snapshot cannot restart the phone');
  for(const transient of [{...self,online:true,disconnected:false},{...self,id:'another'},
        {...self,disconnected:false},{...self,address:'100.64.0.8'}]){
    observed=transient;await pollTwice();assert.equal(stops,0);
  }
  observed=self;
  for(const flag of ['sharePreviewOpen','fileInboxOpen','opening','selectedId']){
    idle[flag]=true;await pollTwice();idle[flag]='';assert.equal(stops,0);
  }
  await pollTwice();
  assert.equal(stops,1,'a confirmed idle phone must drop the stale engine');
  assert.equal(starts,1);assert.equal(idle.localAddress,self.address);
  assert.equal(idle.signedIn,true);assert.equal(idle.session,refreshable);
  await pollTwice();assert.equal(stops,1,'repeated offline snapshots must back off');
  observed={...self,online:true,disconnected:false};await idle.updatePresence();
  observed=self;await idle.updatePresence();
  let finishStop;
  net.leavePhoneNetwork=()=>new Promise(resolve=>{finishStop=resolve;});
  const interrupted=idle.updatePresence();
  await new Promise(resolve=>setImmediate(resolve));
  idle.cancel();
  finishStop('');
  await interrupted;
  assert.equal(starts,1,'a canceled panel cannot rejoin a previous session');
  assert.equal(calls.filter(c=>c==='clear').length,beforeRecoveryClear);
  console.log('PASS idle self-offline repair, no restart for busy sessions, ambiguous identity or a single stale poll');

  const memory = new Map();
  let exchanges=0;
  let ownerChecks=0;
  let verifiedOwner='owner';
  let now=Date.now();
  const storeModules = {
    '@kit.AssetStoreKit':{asset:{
      Tag:{ALIAS:1,RETURN_TYPE:2,SECRET:3}, ReturnType:{ALL:1},
      query:async query=>{
        assert.equal(Buffer.from(query.get(1)).toString(),'DirectDesk.phone.account.key.v1');
        return [new Map([[3,new Uint8Array(32)]])];
      }
    }},
    '@kit.ArkTS':{util:{
      TextEncoder:class {encodeInto(value){return Buffer.from(value);}},
      Base64Helper:class {
        encodeToStringSync(buffer){return Buffer.from(buffer).toString('base64');}
        decodeSync(data){return Buffer.from(data,'base64');}
      }
    }},
    '@kit.ArkData':{preferences:{getPreferences:async (_, name)=>{
      assert.equal(name,'directdesk_phone_login');
      return {
        get:async (key, fallback)=>memory.has(key)?memory.get(key):fallback,
        put:async (key, value)=>{memory.set(key,value);},
        delete:async key=>{memory.delete(key);},
        flush:async()=>{}
      };
    }}},
    '../CryptoService':{CryptoService:{
      encrypt:async text=>Buffer.from(text),
      decrypt:async buffer=>buffer.toString(), getVersion:()=>2
    }},
    './PhoneDeployment':cloudConfig,
    './PhoneAccount':{
      PHONE_DIRECTORY_AUTH_REJECTED:service.PHONE_DIRECTORY_AUTH_REJECTED,
      phoneRenewalAt:service.phoneRenewalAt,
      renewPhoneSession:async ()=>{exchanges++;return renewed;},
      confirmPhoneSession:async value=>{
        ownerChecks++;
        if (value.ownerPending && ownerChecks < 3) throw new Error('owner lookup unavailable');
        if (value.owner && value.owner !== verifiedOwner) throw new Error('本机账号需要重新验证。');
        return {...value,owner:verifiedOwner,ownerPending:false};
      }
    }
  };
  const {savePhoneAccount, currentPhoneSession, clearPhoneAccount, savedPhoneAccount, renewDesktopPhoneSession} =
    compile('PhoneAccountStore',storeModules,false,{Date:{now:()=>now}});
  const owned={...refreshable,owner:'owner'};
  const short={...owned,receivedAt:now,until:now+22000};
  if (previousNetwork) {
    const previousDeployment=compile('PhoneDeployment',{},false,{},previousNetwork);
    const previousStore=compile('PhoneAccountStore',{...storeModules,'./PhoneDeployment':previousDeployment},
      false,{Date:{now:()=>now}},previousNetwork);
    await previousStore.savePhoneAccount({},short);
    const restored=await savedPhoneAccount({});
    assert.equal(restored.access,short.access);
    assert.equal(restored.refresh,short.refresh);
    assert.equal(restored.owner,short.owner);
    assert.equal(await currentPhoneSession({},restored),restored);
    assert.equal(exchanges,0);
    assert.equal(ownerChecks,0);
    await clearPhoneAccount({});
    console.log('PASS stored sign-in written by the previous source is read on reopening by the current source.');
    // The installed desktop currently reports a limited grant. Upgrading must
    // neither discard its remaining lifetime nor turn it into an indefinite grant.
    await previousStore.savePhoneAccount({}, {...short,refresh:undefined});
    const currentStore=compile('PhoneAccountStore',{...storeModules,'./PhoneAccount':service},
      false,{Date:{now:()=>now}});
    const limited=await currentStore.savedPhoneAccount({});
    const originalTime=now;
    now=limited.until-1;
    assert.equal(limited.refresh,undefined);
    assert.equal(limited.until,short.until);
    assert.equal(await currentStore.currentPhoneSession({},limited),limited);
    now=limited.until;
    await assert.rejects(()=>currentStore.currentPhoneSession({},limited),/重新验证/);
    await currentStore.clearPhoneAccount({});
    assert.equal(await currentStore.savedPhoneAccount({}),undefined);
    now=originalTime;
    console.log('PASS upgrade preserves limited access through its last valid millisecond and respects expiry and logout.');
  }
  const due=now+16500;
  assert.equal(service.phoneRenewalAt(short),due);
  assert.equal(service.phoneRenewalAt({...short,until:now+1000}),now+750);
  assert.equal(service.phoneRenewalAt({...short,until:now+3600000}),now+3540000);
  assert.equal(service.phoneRenewalAt({...short,refresh:undefined}),short.until);
  assert.equal(service.phoneRenewalAt({...short,receivedAt:undefined}),short.until-60000);
  let scheduled;
  let refreshed=0;
  const {PhoneAccountPanel:TimerPanel}=compile('PhoneAccountPanel',panelImports,true,{
    Date:{now:()=>now},setTimeout:(run,delay)=>{scheduled={run,delay};return 1;},clearTimeout:()=>{}
  });
  const timerPanel=new TimerPanel();
  timerPanel.session=short;timerPanel.signedIn=true;timerPanel.refresh=()=>{refreshed++;};
  timerPanel.scheduleRenewal(short);
  assert.equal(scheduled.delay,16500);
  await savePhoneAccount({},short);
  assert.equal((await savedPhoneAccount({})).receivedAt,short.receivedAt);
  const nativeStore=compile('PhoneAccountStore',{...storeModules,'./PhoneDeployment':nativeConfig},false,{Date:{now:()=>now}});
  assert.equal(await nativeStore.savedPhoneAccount({}),undefined);
  await nativeStore.savePhoneAccount({}, {...short,access:'only-native'});
  assert.equal((await savedPhoneAccount({})).access,short.access);
  assert.equal((await nativeStore.savedPhoneAccount({})).access,'only-native');
  await nativeStore.clearPhoneAccount({});
  assert.equal((await savedPhoneAccount({})).access,short.access);
  assert.equal(await currentPhoneSession({},short),short);
  const staleCopy = {...short, refresh:'stale-refresh', until:short.until+1000};
  const authoritative = await currentPhoneSession({},staleCopy);
  assert.equal(authoritative.refresh,short.refresh);
  assert.equal(authoritative.until,short.until);
  assert.notEqual(authoritative,staleCopy);
  const concurrent = new PhoneAccountPanel();
  concurrent.getUIContext=ui.getUIContext;
  concurrent.session=short;
  let forced=0;
  storage.currentPhoneSession=async (ctx,value,force)=>{
    if (!force) return currentPhoneSession(ctx,value);
    forced++;
    return renewed;
  };
  const read=concurrent.currentSession(short);
  const firstReject=concurrent.currentSession(short,true);
  const secondReject=concurrent.currentSession(short,true);
  assert.equal(await read,short);
  assert.equal(await firstReject,renewed);
  assert.equal(await secondReject,renewed);
  assert.equal(forced,1);
  storage.currentPhoneSession=async (_,value)=>value;
  now=due-1;
  assert.equal(await currentPhoneSession({},short),short);
  assert.equal(exchanges,0);
  now=due;
  scheduled.run();
  assert.equal(refreshed,1);
  await assert.rejects(()=>currentPhoneSession({},short),/owner lookup unavailable/);
  // Continue the rotation checks with a renewed token that remains pending.
  const pendingOwner = await savedPhoneAccount({});
  assert.equal(pendingOwner.ownerPending,true);
  assert.equal(pendingOwner.refresh,renewed.refresh);
  await assert.rejects(()=>currentPhoneSession({},pendingOwner),/owner lookup unavailable/);
  const confirmed=await currentPhoneSession({},short);
  assert.equal(confirmed.refresh,renewed.refresh);
  assert.equal(confirmed.owner,'owner');
  assert.equal(confirmed.ownerPending,false);
  assert.equal(exchanges,1);
  assert.equal((await savedPhoneAccount({})).refresh,renewed.refresh);
  assert.equal((await renewDesktopPhoneSession({},'owner',()=>true)).access,confirmed.access);
  assert.equal(await renewDesktopPhoneSession({},'owner',()=>false),undefined);
  assert.equal(exchanges,1);
  await assert.rejects(()=>renewDesktopPhoneSession({},'different',()=>true),/重新验证/);
  await assert.rejects(()=>currentPhoneSession({},short,true),/账号状态已改变/);
  verifiedOwner='another-owner';
  await savePhoneAccount({},pendingOwner);
  await assert.rejects(()=>currentPhoneSession({},pendingOwner),/重新验证/);
  await clearPhoneAccount({});
  await assert.rejects(()=>currentPhoneSession({},renewed,true),/重新验证/);
  assert.equal(await savedPhoneAccount({}),undefined);
  let releaseGrant;
  account.checkPhoneLogin = () => new Promise(resolve => { releaseGrant = resolve; });
  const canceled = new PhoneAccountPanel();
  canceled.getUIContext=ui.getUIContext;
  const previousCalls = calls.length;
  const waiting = canceled.poll(grant,canceled.epoch);
  canceled.cancel();
  releaseGrant({state:'approved',session});
  await waiting;
  assert.equal(calls.length,previousCalls);
  assert.equal(canceled.signedIn,false);
  await canceled.poll({...grant,until:Date.now()-1},canceled.epoch);
  assert.match(canceled.note,/过期/);
  const pick = new PhoneAccountPanel();
  const chosen = [];
  pick.openPeer = p => { assert.equal(p.address,'127.128.0.2'); chosen.push(p.id); return p.id === 'second'; };
  const first = {id:'first',name:'同名电脑',online:true,address:'100.64.0.1'};
  const second = {...first,id:'second',address:'100.64.0.2'};
  pick.getUIContext=ui.getUIContext; pick.session=session; pick.signedIn=true;
  let directoryReads=0;
  account.phoneDevices=async ()=>{directoryReads++;return [first,second];};
  await pick.pickDevice(first);
  assert.equal(pick.selectedId,'first');assert.match(pick.selectedMessage,/无法访问/);
  await pick.pickDevice(second);
  assert.equal(pick.selectedId,'second');assert.equal(pick.selectedMessage,'');
  assert.equal(directoryReads,0);
  await pick.pickDevice({...first,online:false});
  assert.equal(pick.selectedId,'first');assert.match(pick.selectedMessage,/无法访问/);
  assert.equal(directoryReads,1);
  account.phoneDevices=async ()=>[second];
  await pick.pickDevice({...first,online:false});
  assert.match(pick.selectedMessage,/已离线/);
  let finishLookup;
  account.phoneDevices=()=>new Promise(resolve=>{finishLookup=resolve;});
  const pending=pick.pickDevice({...second,online:false});
  while(!finishLookup) await new Promise(resolve=>setImmediate(resolve));
  pick.cancel(); finishLookup([second]); await pending;
  assert.deepEqual(chosen,['first','second','first']);
  pick.session=session; pick.signedIn=true; pick.busy=false; pick.ownerId='owner'; pick.localAddress='self';
  pick.selectedId='second';
  account.phoneDevices=async (_,owner)=>{owner('owner');return [first,second,{id:'mine',address:'self'}];};
  await pick.updatePresence();
  assert.equal(pick.selfId,'mine');
  assert.equal(pick.devices.length,2);
  assert.equal(pick.selectedId,'second');
  account.phoneDevices=(_,owner)=>new Promise(resolve=>{owner('owner');finishLookup=resolve;});
  const background=pick.updatePresence();
  pick.cancel();finishLookup([]);await background;
  assert.equal(pick.devices.length,2);
  ui.cancel();reopened.cancel();
  console.log('PASS short-grant deadline, refresh rotation and revocation, transient requests, terminal rejection, save before directory fetch, refresh, restore, logout, canceled callback, expiry, selection by ID and offline feedback.');
}
main().catch(e=>{ console.error(e);process.exitCode=1; });
