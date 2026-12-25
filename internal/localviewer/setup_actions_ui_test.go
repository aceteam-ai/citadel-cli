package localviewer

import (
	"os/exec"
	"strconv"
	"testing"
)

// The page offers Replace only after a declined connect, behind its own dialog,
// and Show in folder sends a name, never a path.
func TestSetupSmallActions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	src, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	script := setupFixture + `
const posts = [];
const baseFetch = context.fetch;
context.fetch = async(path, options={})=>{
  if(options.method!=="POST") return baseFetch(path, options);
  const body = JSON.parse(options.body);
  posts.push([path, body]);
  if(path==="/api/setup/update/enable") state.auto_update.enabled=true;
  const data = path.startsWith("/api/setup/connect/") ? {outcome: body.replace ? "written" : "declined"} : {ok:true};
  return {ok:true, json:async()=>data};
};
Object.assign(element("setup-dialog"), {showModal(){}, close(){}, setAttribute(){}});
const answer = async(pending, id)=>{await settle(); element(id).onclick(); await pending; await settle()};
const plain = v => JSON.parse(JSON.stringify(v));
(async()=>{
  state.apps=[{name:"demo", title:"Demo App", path:"/demo/settings.json", state:"available"}];
  state.auto_update={available:true, enabled:false};
  element("connect-replace").hidden = true;
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  const row = element("apps").children[0];
  await answer(row._button.onclick(), "dialog-confirm");
  assert.equal(element("connect-replace").hidden,false);
  await answer(element("connect-replace").onclick(), "dialog-cancel");
  assert.equal(posts.length,1,"Cancel sent a request");
  await answer(element("connect-replace").onclick(), "dialog-confirm");
  assert.deepEqual(plain(posts[1]),["/api/setup/connect/demo",
    {confirm:true, path:"/demo/settings.json", replace:true, confirm_replace:"/demo/settings.json"}]);
  assert.equal(element("connect-replace").hidden,true);

  await row._reveal.onclick();
  assert.deepEqual(plain(posts[2]),["/api/setup/reveal",{confirm:true, target:"app_settings:demo"}]);

  assert.equal(element("setup-updates-on").hidden,false);
  await element("setup-updates-on").onclick();
  assert.deepEqual(plain(posts[3]),["/api/setup/update/enable",{confirm:true}]);
  assert.equal(element("setup-updates-on").hidden,true);
  assert.equal(element("setup-updates-off").hidden,false);
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := runNodeFixture(t, node, script); err != nil {
		t.Fatalf("small actions: %v\n%s", err, out)
	}
}
