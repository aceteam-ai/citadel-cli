package localviewer

import (
	"os/exec"
	"strconv"
	"testing"
)

func TestSetupApprovalCardPresentedOncePerWaitingCode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	src, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	script := `const assert = require("node:assert/strict");
const vm = require("node:vm");
const elements = new Map(), timers = new Map(), events = [], posts = [];
const element = id => {
  if (!elements.has(id)) elements.set(id, {textContent:"", hidden:true, disabled:false,
    replaceChildren(){}, removeAttribute(){}, setAttribute(){}, appendChild(){}, dataset:{},
    showModal(){}, close(){},
    scrollIntoView(options){
      assert.equal(id,"enroll-code"); assert.equal(this.hidden,false);
      assert.notEqual(element("enroll-user-code").textContent,"");
      assert.equal(options.block,"center"); assert.equal(options.behavior,"auto");
      events.push("scroll");
    },
    focus(options){if(id==="dialog-cancel")return;assert.equal(id,"enroll-link");assert.equal(options.preventScroll,true);events.push("focus")},
    set innerHTML(v){throw Error("HTML sink")}});
  return elements.get(id);
};
let state = {stage:"idle"};
const waiting = (code="FAKE-CODE") => ({stage:"waiting",user_code:code,verification_url:"https://example.invalid/approve"});
const context = vm.createContext({
  document:{getElementById:element,createElement:()=>element("child")},
  sessionStorage:{getItem:()=>"fake-token"},window:{confirm:()=>true},
  URL:{revokeObjectURL(){}},
  setInterval:(fn,ms)=>{timers.set(ms,fn);return ms},clearInterval(){},
  fetch:async(path,options={})=>{
    let data;
    if(path==="/api/setup/state")data={max_sessions:1,enroll_available:true};
    else if(path==="/api/setup/enroll/state")data=state;
    else if(path==="/api/setup/enroll/start"&&options.method==="POST"){
      posts.push(JSON.parse(options.body));state={stage:"starting"};data=state;
    }else if(path==="/api/setup/enroll/qr")return {ok:false};
    else throw Error("unexpected request: "+path);
    return {ok:true,json:async()=>data};
  }
});
const settle=async()=>{for(let i=0;i<6;i++)await new Promise(setImmediate)};
(async()=>{
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  assert.deepEqual(events,[],"idle page moved focus");
  const firstStart=element("enroll-start").onclick();
  assert.equal(posts.length,0,"opening the in-page dialog must not connect");
  assert.equal(element("dialog-title").textContent,"Connect this PC to AceTeam?");
  element("dialog-confirm").onclick();
  await firstStart;
  assert.deepEqual(events,[],"starting state moved focus before a code exists");
  state=waiting();await timers.get(1500)();await settle();
  assert.deepEqual(events,["scroll","focus"]);
  assert.equal(element("enroll-user-code").textContent,"FAKE-CODE");
  for(let i=0;i<3;i++)await timers.get(1500)();
  await timers.get(5000)();
  assert.deepEqual(events,["scroll","focus"],"polling stole the human's viewport or focus");
  state=waiting("NEXT-FAKE");await timers.get(1500)();
  assert.deepEqual(events,["scroll","focus","scroll","focus"]);
  state={...waiting("NEXT-FAKE"),verification_url:"https://example.invalid/other"};
  await timers.get(1500)();
  assert.deepEqual(events,["scroll","focus","scroll","focus","scroll","focus"]);
  state={stage:"failed",message:"Synthetic stopped attempt"};await timers.get(1500)();
  assert.equal(element("enroll-code").hidden,true);
  assert.equal(events.length,6,"terminal state moved focus");
  const secondStart=element("enroll-start").onclick();
  element("dialog-confirm").onclick();
  await secondStart;
  state=waiting("NEXT-FAKE");await timers.get(1500)();
  assert.deepEqual(events,["scroll","focus","scroll","focus","scroll","focus","scroll","focus"]);
  assert.deepEqual(posts,[{confirm:true},{confirm:true}],"presentation changed the Connect request");
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := runNodeFixture(t, node, script); err != nil {
		t.Fatalf("setup approval-card presentation: %v\n%s", err, out)
	}
}
