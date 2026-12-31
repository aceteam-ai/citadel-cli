// Citadel: this PC's AceTeam permissions (Files, Shell and compute sharing),
// shared by the setup page and the viewer. Plain JavaScript, no build step.
// Every value from the server is rendered with textContent, never as HTML.
// Only a click here changes a permission; turning commands or compute sharing
// on asks a second time.
"use strict";

(function () {
  const $ = (id) => document.getElementById(id);
  const box = $("node-perms");
  if (!box) return;
  const csrf = sessionStorage.getItem("citadelViewerToken") || "";
  const headers = { "Content-Type": "application/json", "X-Citadel-CSRF": csrf };
  let busy = false;

  function renderPosture(text) {
    $("node-perms-posture").textContent = text;
    // The enrollment receipt describes the initial defaults, not later human
    // choices. Keep its visible summary on the same current settings as below.
    const enrollPosture = $("enroll-posture");
    if (enrollPosture) enrollPosture.textContent = text || "Check the current permission settings below before allowing agents to use this PC.";
  }

  function renderPasscode(st) {
    const button = $("perm-passcode");
    if (!button) return;
    button.hidden = !st.available;
    button.textContent = "Set passcode...";
    const status = $("perm-passcode-state");
    if (!status) return;
    status.hidden = !st.available;
    status.textContent = !st.available ? "" : st.passcode ?
      "A passcode is set for this PC." : "Set a passcode before allowing commands.";
  }

  function render(st) {
    box.hidden = !st.available;
    renderPasscode(st);
    if ($("advanced-passcode")) $("advanced-passcode").hidden = !st.available || !!st.passcode;
    if (window.citadelSetupConnected) window.citadelSetupConnected(st.available);
    if (!st.available) { renderPosture(""); return; }
    $("perm-files").checked = !!st.files;
    $("perm-shell").checked = !!st.shell;
    if ($("perm-compute")) $("perm-compute").checked = !!st.compute;
    if ($("perm-browse-state")) $("perm-browse-state").textContent = st.public_only ? "On" : "Check settings";
    if ($("perm-other-state")) $("perm-other-state").textContent = st.console || st.desktop ? "On outside this page" : "Off";
    $("perm-workspace").textContent = st.workspace || "the Citadel workspace folder";
    const roots = Array.isArray(st.authorized_roots) ? st.authorized_roots.filter(root => typeof root === "string" && root.length > 0) : [];
    const folders = "Configured extra read folders: " + (roots.length ? roots.join("; ") : "none reported") + ".";
    $("perm-read-folders").textContent = folders;
    const parts = [];
    if (st.public_only) parts.push("Co-browse reaches public websites only, not your home network.");
    if (st.files) {
      parts.push("File tools may read files in the worker's workspace and configured extra read folders; create and overwrite files in its workspace; and upload workspace files to web pages.");
      parts.push("Default workspace: " + (st.workspace || "the Citadel workspace folder") + ". " + folders);
      parts.push("Cached model files may also be served to your other devices after a passcode and verified same-owner check.");
      // This page can run separately from the worker. Do not infer its launch
      // flags from this process, or describe the saved roots as a complete cap.
      parts.push("Worker launch options can change its workspace or allow read-only access beyond these folders; this page does not report a separate worker's launch options.");
    } else {
      parts.push("Files-controlled tools, agent web-page uploads and cached-model sharing are off. Other enabled features, including commands, meeting capture and transcription, may still access or write files.");
    }
    parts.push(st.shell ? "Command access is on for this PC." : "Agents can't run commands on this PC.");
    parts.push(st.compute ?
      "Compute sharing is on: AceTeam may run embeddings and local AI models here, using this PC's processor and graphics card and raising its power draw while a job runs." :
      "Compute sharing is off: AceTeam doesn't run embeddings or AI models on this PC.");
    parts.push(st.console ? "Remote terminal (console) access is on for this PC." : "Agents can't use a terminal on this PC.");
    parts.push(st.desktop ? "Remote screen (desktop) access is on for this PC." : "Agents can't see or control the screen on this PC.");
    renderPosture(parts.join(" "));
    $("node-perms-message").textContent = st.message || "";
  }

  async function load() {
    if (busy) return;
    try {
      const r = await fetch("/api/node-permissions", { credentials: "same-origin", headers: { "X-Citadel-CSRF": csrf } });
      if (r.ok) render(await r.json());
    } catch (e) { /* the page shows its own connection state */ }
  }

  async function change(surface, input) {
    const enabled = input.checked;
    const body = { confirm: true, surface, enabled };
    if (surface === "shell" && enabled) {
      const ok = await confirmShell();
      if (!ok) { input.checked = false; return; }
      body.confirm_shell = true;
    }
    if (surface === "compute" && enabled) {
      const ok = await confirmTwice("Share this PC's compute with AceTeam?",
        "AceTeam may run embeddings and local AI models here. That uses this PC's processor and graphics card, raises its power draw and may make it slower while a job runs. Turn it off at any time.",
        "Share compute");
      if (!ok) { input.checked = false; return; }
      body.confirm_compute = true;
    }
    busy = true;
    input.disabled = true;
    try {
      const r = await fetch("/api/node-permissions", { method: "POST", credentials: "same-origin", headers, body: JSON.stringify(body) });
      let data = {};
      try { data = await r.json(); } catch (e) { /* not JSON */ }
      if (!r.ok) {
        input.checked = !enabled;
        $("node-perms-message").textContent = data.error || r.statusText;
      } else {
        render(data);
      }
    } catch (e) {
      input.checked = !enabled;
    }
    input.disabled = false;
    busy = false;
  }

  function confirmShell() {
    return confirmTwice("Let AceTeam agents run commands?",
      "Commands can read, change or delete anything Citadel can. Turn this on only for a task that needs it, and off afterwards.",
      "Allow commands");
  }

  async function confirmTwice(title, copy, allowLabel) {
    if (window.citadelSetupDialog) return window.citadelSetupDialog(title, copy, allowLabel);
    // The viewer shares this script but has no setup dialog. Give it the same
    // in-page second confirmation without weakening its existing POST guard.
    const dialog = document.createElement("dialog");
    if (!dialog.showModal) return false;
    const heading = document.createElement("h2"); heading.textContent = title;
    heading.id = "viewer-command-dialog-title";
    dialog.setAttribute("aria-labelledby", heading.id);
    const text = document.createElement("p"); text.textContent = copy;
    const cancel = document.createElement("button"); cancel.textContent = "Cancel";
    const allow = document.createElement("button"); allow.textContent = allowLabel;
    dialog.append(heading, text, cancel, allow);
    document.body.appendChild(dialog);
    const previous = document.activeElement;
    return new Promise(resolve => {
      let settled = false;
      const finish = accepted => {
        if (settled) return;
        settled = true;
        dialog.close(); dialog.remove();
        if (previous?.focus) previous.focus({ preventScroll: true });
        resolve(accepted);
      };
      cancel.onclick = () => finish(false);
      allow.onclick = () => finish(true);
      dialog.oncancel = event => { event.preventDefault(); finish(false); };
      dialog.showModal(); cancel.focus();
    });
  }

  $("perm-files").onchange = () => change("files", $("perm-files"));
  $("perm-shell").onchange = () => change("shell", $("perm-shell"));
  if ($("perm-compute")) $("perm-compute").onchange = () => change("compute", $("perm-compute"));
  window.citadelPermissionRefresh = load;
  load();
  setInterval(load, 10000);
})();
