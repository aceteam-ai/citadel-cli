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
const fresh = () => ({textContent:"", hidden:true, dataset:{}, children:[],
  replaceChildren(){this.children=[]}, appendChild(c){this.children.push(c)},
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
  assert.match(privacy(),/Local mode makes no calls of its own/);
  assert.match(privacy(),/background worker communicates with AceTeam while it runs/);
  assert.match(privacy(),/Automatic updates are enabled in settings/);
  assert.match(privacy(),/running worker follows its update policy/);
  assert.doesNotMatch(privacy(),/background updates off/);
  assert.match(privacy(),/co-browse browser's own updater is disabled/);
  assert.doesNotMatch(privacy(),/Citadel makes no calls of its own/);
  assert.equal(element("checks").children[0].textContent,"Ready: Web browser. Synthetic browser");
  autoUpdate={available:true,enabled:false};
  await timers.get(5000)();
  assert.match(privacy(),/Automatic updates are off in settings/);
  assert.doesNotMatch(privacy(),/Automatic updates are enabled/);
  await element("full-check").onclick();
  assert.match(privacy(),/Automatic updates are off in settings/);
  for(const unknown of [{available:false,enabled:true},{available:true},undefined]) {
    autoUpdate=unknown;
    await timers.get(5000)();
    assert.match(privacy(),/Automatic update settings could not be verified/);
    assert.doesNotMatch(privacy(),/Automatic updates are (enabled|off)/);
  }
  assert.equal(checks[1].detail,original,"render mutated the doctor result");
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("setup privacy UI: %v\n%s", err, out)
	}
}
