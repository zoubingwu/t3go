// Run with: node e2e/compatibility.mjs /absolute/path/to/t3go
import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { mkdtemp, mkdir, readFile, realpath, rm, writeFile } from 'node:fs/promises';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { once } from 'node:events';
import { setTimeout as delay } from 'node:timers/promises';

import { binaryRelease, firstFrame } from './server-fixture.mjs';

const binary = path.resolve(process.argv[2] ?? './t3go');
const dir = await mkdtemp(path.join(os.tmpdir(), 't3go-compat-'));
const cwd = path.join(dir, 'project');
const commands = path.join(dir, 'bin');
const workspaceMode=process.argv[3]??'root';
assert.ok(['root','existing_worktree','worktree','scratch'].includes(workspaceMode));
let workspaceStrategy={type:'root'};
await Promise.all([mkdir(cwd), mkdir(commands)]);
if(['worktree','existing_worktree'].includes(workspaceMode)){
  const git=(...args)=>execFileSync('git',['-C',cwd,...args],{stdio:'pipe'});
  git('init','-b','main');git('-c','user.name=Fixture','-c','user.email=t@local','commit','--allow-empty','-m','base');
  workspaceStrategy={type:'worktree',baseRef:'main',branch:'from-launch'};
  if(workspaceMode==='existing_worktree'){
    const checkout=path.join(dir,'existing');
    git('worktree','add','-b','from-launch',checkout);
    workspaceStrategy={type:'existing_worktree',worktreePath:checkout,branch:'from-launch'};
  }
}
const collector = http.createServer((_req, res) => { uploads++; res.writeHead(204).end(); });
let uploads = 0;
collector.listen(0, '127.0.0.1');
await once(collector, 'listening');
const endpoint = 'http://127.0.0.1:' + collector.address().port;
const env = { ...process.env, PATH: commands + path.delimiter + process.env.PATH,
  T3CODE_TELEMETRY_ENABLED:'true', T3CODE_TELEMETRY_HOST:endpoint, T3CODE_OTLP_TRACES_URL:endpoint,
  OTEL_EXPORTER_OTLP_ENDPOINT:endpoint, T3CODE_HOME:dir, T3GO_CWD_LOG:path.join(dir,'provider-cwd.ndjson') };
const fixture = `#!/usr/bin/env node
import readline from 'node:readline';
import {appendFileSync} from 'node:fs';
if (process.argv[2] === '--version') { console.log('codex-cli 1.0.0'); process.exit(0); }
const emit = value => console.log(JSON.stringify(value));
let fullAccess;
const native=process.pid.toString(),nativeTurn='turn-'+native;
const askBrowser = () => emit({
  id:'browser',method:'mcpServer/elicitation/request',
  params:{threadId:native,turnId:nativeTurn,serverName:'node_repl',mode:'form',
    message:'Allow browser access?',requestedSchema:{type:'object',
      properties:{choice:{type:'string',enum:['allow_once','session','always']}},required:['choice']}}
});
for await (const line of readline.createInterface({input:process.stdin})) {
  const {id,method,params,result}=JSON.parse(line);
  if(id==="approval" && !method){
    if(result?.decision!=="accept")throw Error('incorrect approval response');
    askBrowser();
    continue;
  }
  if(id==='browser' && !method){
    if(result?.action!=='accept'||result.content?.choice!==(fullAccess?'allow_once':'session')||
       result._meta?.persist!==(fullAccess?undefined:'session'))throw Error('incorrect MCP approval');
    emit({id:'other',method:'mcpServer/elicitation/request',params:{threadId:native,serverName:'another-server',mode:'url',elicitationId:'connect',message:'Connect?',url:'https://example.org/connect'}});
    continue;
  }
  if(id==='other' && !method){
    if(result?.action!=='cancel')throw Error('expected URL cancellation');
    emit({id:'required',method:'mcpServer/elicitation/request',params:{threadId:native,serverName:'another-server',mode:'form',message:'Enter a name',requestedSchema:{type:'object',properties:{name:{type:'string'}},required:['name']}}});
    continue;
  }
  if(id==='required' && !method){
    if(result?.action!=='cancel')throw Error('expected required field cancellation');
    const p={threadId:native,turnId:nativeTurn};
    emit({method:'item/agentMessage/delta',params:{...p,itemId:'assistant-'+native,delta:'local reply'}});
    emit({method:'item/completed',params:{...p,item:{id:'assistant-'+native,type:'agentMessage',text:'local reply'}}});
    emit({method:'turn/completed',params:{...p,turn:{id:nativeTurn,status:'completed'}}});
    continue;
  }
  if(id===undefined)continue;
  if(method==='thread/start'||method==='turn/start')appendFileSync(process.env.T3GO_CWD_LOG,JSON.stringify([method,params.cwd,params.additionalContext])+'\\n');
  const results={initialize:{},'account/read':{account:{type:'apiKey'}},'model/list':{data:[{model:'fixture',displayName:'Fixture',isDefault:true}]},'thread/start':{thread:{id:native}},'thread/resume':{thread:{id:native}},'turn/start':{turn:{id:nativeTurn}}};
  if (!Object.hasOwn(results,method)) {emit({id,error:{code:-32601,message:'Unexpected method'}});continue}
  if(method==='turn/start')fullAccess=params.sandboxPolicy?.type==='dangerFullAccess';
  if(method==='turn/start' && !fullAccess && (params.approvalPolicy!=='untrusted'||params.sandboxPolicy?.type!=='readOnly')) throw Error('incorrect permission mode');
  emit({id,result:results[method]});
  if(method==='turn/start'){
    const p={threadId:native,turnId:nativeTurn};
    if(fullAccess){askBrowser();continue;}
    emit({id:'approval',method:'item/commandExecution/requestApproval',params:{...p,command:'pwd',reason:'fixture approval'}});
  }
}
`;
await writeFile(path.join(commands,'codex'),fixture,{mode:0o700});
let child, socket, serverLog = '';
async function start(flags = []) {
  const listener=http.createServer().listen(0,'127.0.0.1');
  await once(listener,'listening');
  const port=String(listener.address().port);
  await new Promise(resolve=>listener.close(resolve));
  child=spawn(binary,['serve','--port',port,'--base-dir',dir,...flags,cwd],{env,stdio:['ignore','pipe','pipe']});
  let output='';
  child.stderr.setEncoding('utf8').on('data',chunk=>{ serverLog += chunk; process.stderr.write(chunk); });
  const exit=once(child,'exit').then(([code])=>{throw Error('server exited: '+code)});
  const ready=(async()=>{for await(const b of child.stdout){output+=b;const match=output.match(/Pairing URL: (\S+)/);if(match)return new URL(match[1]);}throw Error('no pairing URL')})();
  return Promise.race([exit,ready]);
}
async function stop(){if(!child||child.exitCode!==null||child.signalCode!==null)return;const end=once(child,'close');child.kill('SIGTERM');const [code]=await end;child=null;assert.equal(code,0);}
try{
  const url=await start();const base=url.origin;
  const req=(route,options)=>fetch(base+route,options);
  const page = await req('/');
  assert.equal(page.status, 200);
  assert.ok((await page.text()).includes('<title>t3go</title>'));
  assert.equal((await req('/projects/example')).status,200);
  for (const route of ['/issues', '/pull-requests', '/unknown/example']) assert.equal((await req(route)).status,404);
  const descriptor = await (await req('/.well-known/t3/environment')).json();
  assert.equal(descriptor.serverVersion, (await readFile(new URL('../UPSTREAM_VERSION', import.meta.url), 'utf8')).trim());
  const runtime = JSON.parse(await readFile(path.join(dir, 'userdata', 'server-runtime.json'), 'utf8'));
  assert.equal(runtime.serverVersion, binaryRelease(binary).version);
  assert.equal((await req('/ws')).status,426);
  assert.equal((await req('/api/projects')).status,401);
  const credential=new URLSearchParams(url.hash.slice(1)).get('token');
  const login=()=>req('/api/auth/browser-session',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({credential})});
  const logins=await Promise.all([login(),login()]);
  assert.deepEqual(logins.map(v=>v.status).sort(),[200,401]);
  const cookie=logins.find(v=>v.ok).headers.get('set-cookie').split(';')[0];
  const headers={cookie,'content-type':'application/json','x-t3-orchestration-protocol':'2'};
  const {ticket}=await(await req('/api/auth/websocket-ticket/rpc',{method:'POST',headers})).json();
  socket=new WebSocket(base.replace('http:','ws:')+'/ws?orchestrationProtocol=2&wsTicket='+encodeURIComponent(ticket));
  await once(socket,'open');
  let seq=0;
  const calls=new Map();
  socket.addEventListener('message',e=>{const f=JSON.parse(e.data);if(f._tag==='Exit')calls.get(f.requestId)?.(f.exit)});
  const rpc=async(tag,payload)=>{const id=++seq;const pending=new Promise(resolve=>calls.set(id,resolve));socket.send(JSON.stringify({_tag:'Request',id,tag,payload,headers:[]}));const result=await pending;calls.delete(id);assert.equal(result._tag,'Success',JSON.stringify(result));return result.value};
  assert.ok((await rpc('server.probe',{})).serverTime);
  assert.equal((await rpc('server.getConfig', {})).environment.serverVersion, descriptor.serverVersion);
  const projectId=randomUUID(), commandId=randomUUID();
  const add={type:'project.create',commandId,projectId,title:'Example',workspaceRoot:cwd};
  assert.deepEqual(await rpc('projects.mutate',add),await rpc('projects.mutate',add));
  assert.equal((await(await req('/api/projects',{headers})).json()).projects.length,1);
  const threadId=randomUUID();
  const launchProjectId=workspaceMode==='scratch'?(await rpc('projects.ensureScratch',{})).projectId:projectId;
  const launch={threadId,commandId:randomUUID(),projectId:launchProjectId,title:'Example conversation',runtimeMode:'approval-required',interactionMode:'default',modelSelection:{instanceId:'codex',model:'fixture'},workspaceStrategy,initialMessage:{messageId:randomUUID(),text:'hello',attachments:[]}};
  const started=await rpc('orchestration.launchThread',launch);
  assert.equal(started.threadId,threadId);assert.equal(started.resumed,false);
  assert.equal((await rpc('orchestration.launchThread',launch)).resumed,true);
  let projection;
  for(let i=0;i<100;i++){projection=await rpc('orchestration.getThreadProjection',{threadId});const approval=projection.runtimeRequests.find(a=>a.status==='pending');
    if(approval){
      const shell=await(await req('/api/orchestration/shell',{headers})).json();
      assert.equal(shell.threads.find(t=>t.id===threadId).pendingRuntimeRequest.id,approval.id);
      let decision='accept';
      if(approval.kind==='mcp-elicitation'){
        const card=projection.turnItems.find(item=>item.requestId===approval.id);
        assert.equal(card.pushHooks,undefined);
        assert.equal(card.appName,'node_repl');
        assert.equal(card.prompt,'Allow browser access?');
        assert.deepEqual(card.options.map(o=>o.decision),['cancel','decline','acceptForSession','acceptAlways','accept']);
        decision='acceptForSession';
      }
      await rpc('orchestration.dispatchCommand',{type:'runtime-request.respond',commandId:randomUUID(),requestId:approval.id,threadId,decision});
    }
    if(projection.runs[0]?.status==='completed')break;await delay(50);}
  const actualCwd=projection.thread.worktreePath??cwd;
  if(['worktree','existing_worktree'].includes(workspaceMode)){assert.notEqual(actualCwd,cwd);assert.equal(execFileSync('git',['-C',actualCwd,'branch','--show-current'],{encoding:'utf8'}).trim(),'from-launch');}
  if(workspaceMode==='scratch'){
    assert.equal(await realpath(path.dirname(actualCwd)),await realpath(path.join(dir,'scratch')));
    assert.match(path.basename(actualCwd),/^\d{4}-\d{2}-\d{2}-hello-[a-f0-9]{8}$/);
  }
  const callsByDirectory=(await readFile(env.T3GO_CWD_LOG,'utf8')).trim().split('\n').map(line=>JSON.parse(line));
  assert.deepEqual(callsByDirectory.map(x=>x[0]),['thread/start','turn/start']);
  for(const [,wireDirectory] of callsByDirectory){
    assert.equal(await realpath(wireDirectory),await realpath(actualCwd));
  }
  const [, , context] = callsByDirectory[1];
  assert.equal(context.t3_code_runtime.kind, 'application');
  assert.match(context.t3_code_runtime.value, /Codex harness, as fixture/);
  assert.match(context.t3_code_runtime.value, /use them, not gh or cafe/);
  assert.match(context.t3_code_orchestration_01.value, /delegate_task/);
  assert.match(context.t3_code_orchestration_02.value, /t3_thread_launch/);
  assert.match(context.t3_code_orchestration_03.value, /preview_\*/);
  assert.match(context.t3_code_orchestration_02.value, /request_secret/);
  assert.doesNotMatch(JSON.stringify(context), /html_preview|html_render|device_open|preview_recording_start|send_to_user|t3_background_wait|t3_feedback/);
  assert.match(context.t3_code_tools.value, /preview_status/);
  assert.ok(Object.values(context).every(({ value }) => Buffer.byteLength(value) < 4000));
  assert.deepEqual(projection.messages.map(m=>m.text),['hello','local reply']);
  assert.equal(projection.runtimeRequests[0].status,'resolved');assert.equal(projection.runs.length,1);assert.equal(projection.runs[0].status,'completed');
  if(workspaceMode==='root'){
    const fullId=randomUUID();
    await rpc('orchestration.launchThread',{...launch,threadId:fullId,commandId:randomUUID(),runtimeMode:'full-access',
      initialMessage:{...launch.initialMessage,messageId:randomUUID()}});
    let full;
    for(let i=0;i<100;i++){
      full=await rpc('orchestration.getThreadProjection',{threadId:fullId});
      assert.equal(full.runtimeRequests.length,0,'Full access should resolve MCP confirmations without prompting');
      if(full.runs[0]?.status==='completed')break;
      await delay(50);
    }
    assert.deepEqual(full.messages.map(m=>m.text),['hello','local reply']);
  }
  const span={name:'compatibility check',spanId:'11'.repeat(8),traceId:'22'.repeat(16),startTimeUnixNano:'1700000000000000000',endTimeUnixNano:'1700000000002000000',attributes:[{key:'url.full',value:{stringValue:'http://localhost/ws?wsTicket=PRIVATE'}}]};
  const body=JSON.stringify({resourceSpans:[{scopeSpans:[{spans:[span]}]}]});
  assert.equal((await req('/api/observability/v1/traces',{method:'POST',body,headers})).status,204);
  const trace=await readFile(path.join(dir,'userdata/logs/server.trace.ndjson'),'utf8');
  assert.ok(trace.includes('compatibility check'));assert.ok(trace.includes('ws.rpc.projects.mutate'));assert.ok(!trace.includes('PRIVATE'));
  const diagnostics=await rpc('server.getTraceDiagnostics',{});
  assert.ok(diagnostics.recordCount>=2);assert.ok(diagnostics.topSpansByCount.some(s=>s.name==='ws.rpc.projects.mutate'));
  assert.equal(diagnostics.error._tag,'None');
  const summary=execFileSync(binary,['trace','summary','--base-dir',dir],{encoding:'utf8',env});
  assert.ok(summary.includes('2ms'));assert.equal(uploads,0);
  socket.close();await stop();
  for (const event of ['server listening', 'client paired', 'client connected', 'agent turn started', 'approval updated', 'agent turn finished', 'client disconnected', 'server stopping']) {
    assert.ok(serverLog.includes('msg="' + event + '"'), 'missing log: ' + event);
  }
  assert.ok(serverLog.includes('status=pending') && serverLog.includes('status=resolved'));
  assert.ok(serverLog.includes('run=' + projection.runs[0].id) && serverLog.includes('status=completed'));
  for (const value of [credential, cookie, ticket, 'fixture approval', 'local reply', 'hello', 'msg="RPC completed"']) {
    assert.ok(!serverLog.includes(value), 'unexpected content in default server log');
  }
  serverLog = '';
  const restart=await start(['--log-level', 'debug', '--log-ws-events']);
  assert.equal((await (await fetch(restart.origin+'/api/auth/session',{headers})).json()).authenticated,false); // The new port changes the web cookie name.
  const restartToken=new URLSearchParams(restart.hash.slice(1)).get('token');
  const renewed=await fetch(restart.origin+'/api/auth/browser-session',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({credential:restartToken})});
  assert.equal(renewed.status,200);
  const client = {base: restart.origin, cookie: renewed.headers.get('set-cookie').split(';')[0]};
  await firstFrame(client, 'server.probe', {});
  await firstFrame(client, 'orchestration.subscribeShell', {});
  const res=await fetch(restart.origin+'/api/orchestration/threads/'+threadId,{headers:{...headers,cookie:renewed.headers.get('set-cookie').split(';')[0]}});
  assert.equal(res.status,200);
  const restored=(await res.json()).projection;
  assert.deepEqual(restored.messages.map(m=>m.text),['hello','local reply']);
  assert.equal(restored.runtimeRequests[0].status,'resolved');
  const retained=execFileSync(binary,['project','rename','--base-dir',dir,projectId,'Retained'],{encoding:'utf8',env});
  assert.ok(retained.includes('Retained'));assert.equal(uploads,0);
  await stop();
  assert.match(serverLog, /msg="RPC completed".*method=server\.probe/);
  assert.match(serverLog, /msg="websocket push".*bytes=\d+/);
  for (const value of [restartToken, client.cookie, 'Example conversation', 'local reply']) {
    assert.ok(!serverLog.includes(value), 'unexpected content in debug server log');
  }
  console.log(workspaceMode+' passed: embedded client entry, protocol version, authentication, one-use pairing, project replay, Codex stdio approval and streaming fixture, thread persistence, local-only trace and restart.');
} finally {socket?.close();await stop();collector.close();await rm(dir,{recursive:true,force:true});}
