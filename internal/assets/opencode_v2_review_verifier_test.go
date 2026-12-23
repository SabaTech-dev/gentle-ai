package assets

import "testing"

// S1b: the V2 plugin emits the bounded launch-abort signal only for the three
// provider launch-error names and never leaks the host error text.
func TestVerifierOpenCodeV2LaunchAbortSignalIsBounded(t *testing.T) {
	runV2Plugin(t, "opencode-review-transport", `
const {EventEmitter}=await import('node:events');const children=[];
globalThis.__spawn=(command,args,options)=>{if(command!=='gentle-ai'||args.join(' ')!=='review opencode-transport')throw Error('unexpected process');if(options.env?.GENTLE_AI_OPENCODE_RELAY_CONTRACT!=='gentle-ai.opencode-relay/v2-staged')throw Error('missing declaration');const child=new EventEmitter();child.stdout=new EventEmitter();child.stderr=new EventEmitter();child.stdin=new EventEmitter();child.frames=[];child.kill=()=>{child.killed=true};child.stdin.write=(line)=>{child.frames.push(JSON.parse(line));queueMicrotask(()=>child.stdout.emit('data',Buffer.from(JSON.stringify({schema:'gentle-ai.provider-transport/v1',operation:'prompt',nonce:'opaque',prompt:'GO PROMPT'})+'\n')))};child.stdin.end=(line)=>{child.frames.push(JSON.parse(line));queueMicrotask(()=>child.stdout.emit('data',Buffer.from(JSON.stringify({schema:'gentle-ai.provider-transport/v1',operation:'refused',error:'provider_failed'})+'\n')))};children.push(child);return child};
const runningTool=(call,input)=>({type:'tool',id:call.id,name:call.tool,state:{status:'running',input}});
const calls=new Map();
const make=async()=>{const hooks={};const cleanup=await plugin.setup({location:{directory:'/project',workspaceID:'one'},session:{async context({sessionID}){const {call,input}=calls.get(sessionID);return [{type:'assistant',id:call.messageID,agent:'parent',content:[runningTool(call,input)]}]}},shell:{async hook(name,fn){await fn({env:{}});return {async dispose(){}}}},tool:{async hook(name,fn){hooks[name]=fn;return {async dispose(){}}}},event:{subscribe(opts){opts.signal.addEventListener('abort',()=>{});return {[Symbol.asyncIterator]:async function*(){while(!opts.signal.aborted)await new Promise(r=>setImmediate(r))}}}}});return {hooks,cleanup}};
const a=await make();
const run=async(name,error,want)=>{
  const call={tool:'subagent',sessionID:'s-'+name,agent:'parent',messageID:'m-'+name,id:'c-'+name,input:{agent:'review-risk',prompt:'opaque binding'}};
  calls.set(call.sessionID,{call,input:{agent:'review-risk',prompt:'opaque binding'}});
  await a.hooks['execute.before'](call);
  const child=children.at(-1);
  const callError={...call,status:'error'};
  if(error!==undefined)callError.error=error;
  let thrown;try{await a.hooks['execute.after'](callError)}catch(cause){thrown=cause}
  const frame=child.frames[1];
  if(!thrown||thrown.reason!=='provider_failed'||child.frames.length!==2||frame.operation!=='complete'||frame.error!==want||'output' in frame||JSON.stringify(frame).includes('SECRET'))throw Error('bounded '+name+': '+JSON.stringify(frame));
  if(error!==undefined&&callError.error!==error)throw Error('host error object replaced: '+name);
};
for(const name of ['MessageAbortedError','APIError','ProviderAuthError'])await run(name,{name,message:'SECRET /Users/someone'},'opencode_task_launch_aborted');
for(const name of ['UnknownError','AbortError','TimeoutError','MessageAbortedError ','Error',''])await run(name,{name,message:'SECRET'},'opencode_task_host_output_unavailable');
await run('untyped',{message:'SECRET'},'opencode_task_host_output_unavailable');
await run('string-error','APIError','opencode_task_host_output_unavailable');
await run('null-error',null,'opencode_task_host_output_unavailable');
// A completed Task with empty output still forwards empty bytes to Go, not an abort signal.
const empty={tool:'subagent',sessionID:'s-empty',agent:'parent',messageID:'m-empty',id:'c-empty',input:{agent:'review-risk',prompt:'opaque binding'}};
calls.set(empty.sessionID,{call:empty,input:{agent:'review-risk',prompt:'opaque binding'}});
await a.hooks['execute.before'](empty);
const emptyChild=children.at(-1);
const emptyResult={...empty,status:'completed',result:{output:{sessionID:'child',status:'completed',output:''},content:''}};
try{await a.hooks['execute.after'](emptyResult)}catch{}
if(emptyChild.frames[1].output!==''||'error' in emptyChild.frames[1])throw Error('empty output became launch abort');
await a.cleanup();
`)
}
