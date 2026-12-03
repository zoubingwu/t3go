// Exercise provider setup, tool approvals and persisted ACP sessions through the client API.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { resolve, join } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as delay } from "node:timers/promises";
import { connect, until, withServer } from "./server-fixture.mjs";

const binary = resolve(process.argv[2] ?? "./t3go");
const dir = await mkdtemp(join(tmpdir(),"t3go-agy-"));
const repo = join(dir,"repo"), threadId = "agy-thread", instanceId = "antigravity";
try {
  await mkdir(repo);
  for (const resume of [false,true]) {
    await withServer(binary,dir,async (_db,_get,auth) => {
      const client = await connect(auth);
      const call = async (tag,p) => {
        const r = await client.call(tag,p);
        assert.equal(r._tag,"Success",JSON.stringify(r));
        return r.value;
      };
      try {
        if (!resume) {
          await call("server.updateSettings", {providerInstanceMutation:{operation:"upsert",instanceId,instance:{driver:instanceId,enabled:true,
            config:{binaryPath:fileURLToPath(new URL("./fixtures/antigravity-acp.mjs",import.meta.url)),authMethod:"oauth-personal"}}},patch:{enableProviderUpdateChecks:false}});
          const states = client.stream("provider.auth.subscribe",{instanceId});
          const flow = await call("provider.auth.start",{instanceId});
          const prompt = await until(()=>states.list.find(s=>s.phase==="waiting"),"Google sign-in form");
          assert.equal(prompt.interaction.type,"credentials");
          await call("provider.auth.respond",{instanceId,flowId:flow.flowId,interactionId:prompt.interaction.id,response:{type:"credentials",values:{code:"fixture-code"}}});
          await until(()=>states.list.find(s=>s.phase==="succeeded"),"signed-in session");
          const registry = await call("server.refreshProviders",{instanceId});
          const p = registry.providers.find(p=>p.instanceId===instanceId);
          assert.equal(p.status,"ready"); assert.ok(p.models.some(m=>m.slug==="selected"));
          await call("projects.mutate",{type:"project.create",commandId:"project",projectId:"agy-project",title:"agy",workspaceRoot:repo});
          await call("orchestration.launchThread",{commandId:"launch",threadId,projectId:"agy-project",title:"agy",runtimeMode:"approval-required",interactionMode:"default",
            modelSelection:{instanceId,model:"selected"},workspaceStrategy:{type:"root"},initialMessage:{messageId:"first",text:"Write a note",attachments:[]}});
        } else {
          const prior=await call("orchestration.getThreadProjection",{threadId});
          assert.ok(prior.messages.some(m=>m.text==="First agy reply"));
          await call("orchestration.dispatchCommand",{type:"message.dispatch",threadId,commandId:"continue",messageId:"second",text:"Continue",attachments:[],createdBy:"user",creationSource:"web",dispatchMode:{type:"start_immediately"}});
        }
        let approved=false;
        for(let i=0;;i++){
          const view=await call("orchestration.getThreadProjection",{threadId});
          assert.ok(!view.runs.some(r=>r.status==="failed"),JSON.stringify(view.runs));
          const pending=view.runtimeRequests.find(r=>r.status==="pending");
          if(pending && !approved){
            await assert.rejects(readFile(join(repo,"note.txt")),{code:"ENOENT"});
            await call("orchestration.dispatchCommand",{type:"runtime-request.respond",threadId,commandId:"approve",requestId:pending.id,decision:"accept"});
            approved=true;
          }
          if(view.messages.some(m=>m.text===(resume?"Continued original agy session":"First agy reply")) && view.runs.at(-1).status==="completed")break;
          assert.ok(i<100,"agy did not finish"); await delay(100);
        }
        if(!resume){
          assert.ok(approved);assert.equal(await readFile(join(repo,"note.txt"),"utf8"),"approved");
        } else {
          assert.equal((await call("provider.auth.logout",{instanceId})).phase,"idle");
          const r=await call("server.refreshProviders",{instanceId});
          assert.equal(r.providers.find(p=>p.instanceId===instanceId).auth.status,"unauthenticated");
        }
      } finally { client.close(); }
    });
  }
  console.log("agy client-protocol sign-in, model selection, approval, file write, restart, resume and logout passed.");
} finally {await rm(dir,{recursive:true,force:true});}
