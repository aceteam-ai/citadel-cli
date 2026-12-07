package localviewer

import (
	"os/exec"
	"strconv"
	"testing"
)

const setupFixture = `const assert = require("node:assert/strict");
const vm = require("node:vm");
const elements = new Map();
const fresh = () => ({textContent:"", hidden:true, dataset:{}, children:[],
  replaceChildren(){this.children=[]}, appendChild(c){this.children.push(c)},
  removeAttribute(){}, focus(){}, scrollIntoView(){},
  set innerHTML(v){throw Error("HTML sink")}});
const element = id => {if(!elements.has(id)) elements.set(id,fresh()); return elements.get(id)};
const timers = new Map();
let enrollStatus = {stage:"idle"};
const state = {max_sessions:1, checks:[], enroll_available:true, disconnect_available:false};
const context = vm.createContext({
  document:{getElementById:element, createElement:fresh, activeElement:null},
  sessionStorage:{getItem:()=>"fake-token"}, window:{},
  setInterval:(fn,ms)=>{timers.set(ms,fn); return ms}, clearInterval(){},
  fetch:async(path)=>{
    if(path==="/api/setup/enroll/state") return {ok:true, json:async()=>enrollStatus};
    if(path==="/api/setup/posture/retry") return {ok:true, json:async()=>({message:"Retry requested"})};
    if(path!=="/api/setup/state") throw Error("unexpected request: "+path);
    return {ok:true, json:async()=>state};
  }
});
const settle = async()=>{for(let i=0;i<6;i++)await new Promise(setImmediate)};`

// The header points at the row that carries a failed posture save, not at the
// Checks list, which never mentions it.
func TestSetupHeaderPointsAtPostureFailure(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	src, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	script := setupFixture + `
(async()=>{
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  assert.equal(element("status-title").textContent,"Ready");
  enrollStatus={stage:"connected",posture_retry:true,posture:"Could not save the default permission settings."};
  await element("posture-retry").onclick();
  assert.equal(element("status-title").textContent,"Needs attention");
  const row = element("attention-list").children.at(-1);
  assert.equal(row._message.textContent, enrollStatus.posture+" ");
  assert.equal(row._button.textContent,"Try again");
  let focused = 0, scrolled = 0;
  row._button.focus = () => { focused++; };
  row.scrollIntoView = () => { scrolled++; };
  assert.equal(element("status-action").hidden,false);
  await element("network-details").onclick();
  assert.equal(element("details-view").hidden,false);
  assert.equal(element("home-view").hidden,true);
  await element("status-action").onclick();
  assert.equal(element("details-view").hidden,true,"the header action must leave details-view even when the user is on it");
  assert.equal(element("home-view").hidden,false,"the header action must return to home-view");
  assert.equal(scrolled,1,"the header must point at the row that carries the failure");
  assert.equal(focused,1,"the header must point at its Try again action");
  state.checks=[{what:"Network",status:"FAIL",message:"The browser proxy is unreachable."}];
  await timers.get(5000)();
  assert.equal(element("status-title").textContent,"Needs attention");
  await element("status-action").onclick();
  assert.equal(element("details-view").hidden,false,"a failed doctor check still opens the Checks list");
  assert.equal(element("home-view").hidden,true);
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := runNodeFixture(t, node, script); err != nil {
		t.Fatalf("setup header attention: %v\n%s", err, out)
	}
}

// Disconnect is offered only when the server says this build wires it.
func TestSetupDisconnectFollowsServer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	src, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	script := setupFixture + `
(async()=>{
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  context.window.citadelSetupConnected(true);
  await settle();
  assert.equal(element("disconnect").hidden,true,"Disconnect stays hidden until the server wires it");
  state.disconnect_available=true;
  await timers.get(5000)();
  assert.equal(element("disconnect").hidden,false);
  context.window.citadelSetupConnected(false);
  await settle();
  assert.equal(element("disconnect").hidden,true,"a local-mode PC has nothing to disconnect");
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := runNodeFixture(t, node, script); err != nil {
		t.Fatalf("setup disconnect availability: %v\n%s", err, out)
	}
}
