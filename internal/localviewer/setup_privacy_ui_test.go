package localviewer

import (
	"os/exec"
	"strconv"
	"testing"
)

func TestSetupPrivacyTracksUpdateState(t *testing.T) {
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
let rebuilds = 0;
const fresh = () => ({textContent:"", hidden:true, dataset:{}, children:[],
  replaceChildren(){rebuilds++;this.children=[]}, appendChild(c){this.children.push(c)},
  removeAttribute(){}, set innerHTML(v){throw Error("HTML sink")}});
const elements = new Map();
const element = id => {if(!elements.has(id)) elements.set(id,fresh());return elements.get(id)};
const timers = new Map();
let autoUpdate = {available:true,enabled:true};
const original = "Citadel makes no calls of its own (no account, no update check, no telemetry). The co-browse browser connects only to public addresses, through Citadel's local guard, with background updates off.";
const checks = [{status:"ok",what:"Browser",detail:"Synthetic browser"},{status:"ok",what:"Network",detail:original}];
const context = vm.createContext({
  document:{getElementById:element,createElement:fresh},
  sessionStorage:{getItem:()=>"fake-token"},window:{confirm:()=>true},
  setInterval:(fn,ms)=>{timers.set(ms,fn);return ms},clearInterval(){},
  fetch:async(path)=>{
    if(path!=="/api/setup/doctor" && path!=="/api/setup/state") throw Error("unexpected request: "+path);
    return {ok:true,json:async()=>path==="/api/setup/doctor"?{checks}:{max_sessions:1,checks,auto_update:autoUpdate}};
  }
});
const settle=async()=>{for(let i=0;i<6;i++)await new Promise(setImmediate)};
const privacy=()=>element("checks").children[1].textContent;
(async()=>{
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  assert.equal(privacy(),"Network: OK. Local mode needs no account or telemetry.");
  assert.equal(element("setup-updates-state").textContent,"Update automatically: On. A running worker installs signed updates when idle.");
  assert.doesNotMatch(privacy(),/background updates off|shell's environment/);
  assert.doesNotMatch(privacy(),/Citadel makes no calls of its own/);
  assert.equal(element("checks").children[0].textContent,"Browser: OK. A supported browser is available.");
  autoUpdate={available:true,enabled:false};
  await timers.get(5000)();
  assert.equal(element("setup-updates-state").textContent,"Update automatically: Off.");
  await element("full-check").onclick();
  assert.equal(privacy(),"Network: OK. Local mode needs no account or telemetry.");
  for(const unknown of [{available:false,enabled:true},{available:true},undefined]) {
    autoUpdate=unknown;
    await timers.get(5000)();
    if (unknown) assert.match(element("setup-updates-state").textContent,/This copy can't update itself|Couldn't read the update setting/);
  }
  checks[0].status="FAIL";
  await timers.get(5000)();
  assert.equal(element("status-title").textContent,"Needs attention");
  assert.equal(element("attention").hidden,false);
  assert.equal(element("attention-list").children[0]._message.textContent,"Citadel needs Microsoft Edge or Google Chrome to browse. ");
  assert.doesNotMatch(element("checks").children[0].textContent,/Synthetic browser/);
  assert.equal(checks[1].detail,original,"render mutated the doctor result");
  assert.equal(rebuilds,0,"background polls rebuilt setup lists");
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("setup privacy UI: %v\n%s", err, out)
	}
}
