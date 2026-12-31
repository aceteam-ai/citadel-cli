// Citadel local setup page. Plain JavaScript, no build step. Every value from
// the server is rendered with textContent, never as HTML.
"use strict";

(function () {
  const csrf = sessionStorage.getItem("citadelViewerToken") || "";
  const $ = (id) => document.getElementById(id);
  const headers = { "Content-Type": "application/json", "X-Citadel-CSRF": csrf };

  async function api(method, path, body) {
    const r = await fetch(path, {
      method,
      credentials: "same-origin",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    let data = {};
    try { data = await r.json(); } catch (e) { /* not JSON */ }
    if (!r.ok) throw new Error(data.error || r.statusText || "request failed");
    return data;
  }

  // Only the dialog's confirmation sends an action. Escape and Cancel close it.
  function ask(title, body, confirm, path) {
    const dialog = $("setup-dialog");
    if (!dialog?.showModal) return Promise.resolve(false);
    dialog.setAttribute("aria-describedby", "dialog-body");
    setText("dialog-title", title);
    setText("dialog-body", body);
    $("dialog-confirm").textContent = confirm;
    $("dialog-confirm").className = ["Disconnect", "Allow commands", "Replace"].includes(confirm) ? "danger" : "primary";
    $("dialog-file").hidden = !path;
    setText("dialog-path", path || "");
    $("dialog-copy").onclick = () => navigator.clipboard.writeText(path || "");
    const previous = document.activeElement;
    return new Promise(resolve => {
      let settled = false;
      const finish = value => {
        if (settled) return;
        settled = true;
        dialog.close();
        if (previous?.focus) previous.focus({ preventScroll: true });
        resolve(value);
      };
      $("dialog-cancel").onclick = () => finish(false);
      $("dialog-confirm").onclick = () => finish(true);
      dialog.oncancel = event => { event.preventDefault(); finish(false); };
      dialog.showModal();
      $("dialog-cancel").focus();
    });
  }
  window.citadelSetupDialog = ask;

  // The node passcode dialog. The two entries must match. The values are read
  // into locals only, cleared from the fields immediately, and never rendered,
  // logged or kept after the request.
  function openPasscodeDialog() {
    const dialog = $("passcode-dialog");
    if (!dialog?.showModal) return;
    const previous = document.activeElement;
    const newField = $("passcode-new");
    const confirmField = $("passcode-confirm");
    const save = $("passcode-save");
    newField.value = "";
    confirmField.value = "";
    setText("passcode-message", "");
    save.disabled = false;
    const finish = () => {
      newField.value = "";
      confirmField.value = "";
      dialog.close();
      if (previous?.focus) previous.focus({ preventScroll: true });
    };
    $("passcode-cancel").onclick = finish;
    dialog.oncancel = event => { event.preventDefault(); finish(); };
    save.onclick = async () => {
      let passcode = newField.value.trim();
      let again = confirmField.value.trim();
      newField.value = "";
      confirmField.value = "";
      if (!passcode) {
        setText("passcode-message", "Enter a passcode.");
        newField.focus();
        return;
      }
      if (passcode !== again) {
        passcode = "";
        again = "";
        setText("passcode-message", "The two entries didn't match. Try again.");
        newField.focus();
        return;
      }
      save.disabled = true;
      try {
        await api("POST", "/api/node-passcode", { confirm: true, passcode });
        finish();
        if (window.citadelPermissionRefresh) await window.citadelPermissionRefresh();
      } catch (e) {
        setText("passcode-message", e.message);
        newField.focus();
      } finally {
        passcode = "";
        again = "";
        save.disabled = false;
      }
    };
    dialog.showModal();
    newField.focus();
  }

  async function askConnect(app) {
    if (!await ask("Connect " + app.title + "?", "Citadel will add itself to " + app.title + "'s settings. Your other settings stay, and a backup is saved next to the old file.", "Connect", app.path)) return;
    await connect(app);
  }

  const CHECKS = {
    Browser: ["Browser", "A supported browser is available.", "Citadel needs Microsoft Edge or Google Chrome to browse."],
    "Test launch": ["Background test", "The browser started in the background.", "The browser didn't start in the background.", "The background test has not run yet."],
    "Viewer port": ["Local connection", "The local viewer can open.", "Security software may be blocking Citadel's local connection."],
    Passphrase: ["Saved logins", "A passphrase can protect saved logins on this computer.", "Citadel couldn't read the saved-login setting.", "Citadel couldn't verify the saved-login setting."],
    "Agent apps": ["Browser use", "Agent apps can use Citadel's browser.", "Citadel couldn't access its browser lock.", "Another agent app is using Citadel's browser."],
    "Audit log": ["Activity log", "The activity log is intact.", "The activity log failed its integrity check."],
    "Self-update": ["Self-update", "This copy can update itself.", "This copy can't update itself.", "Citadel couldn't verify who owns this copy."],
    Uploads: ["Local uploads setting", "This setting does not enable an upload tool by itself.", "This setting could not be verified.", "Off. No local upload tool is enabled by this setting."],
    "Uploads env": ["Local uploads setting", "Check this setting before using local uploads.", "Check this setting before using local uploads."],
    Autostart: ["Startup", "Citadel can start when you sign in.", "Citadel isn't set to start when you sign in.", "Off. Citadel isn't set to start when you sign in."],
    Worker: ["Background worker", "The background worker is available.", "The background worker isn't running.", "Off. No background worker is running."],
    "Worker log": ["Worker log", "The worker log is available.", "The worker log needs attention.", "The worker log needs a look."],
    Server: ["Server", "The selected server is available.", "The server setting needs attention.", "The server setting needs a look."],
    Network: ["Network", "Local mode needs no account or telemetry. Model and engine downloads happen only when requested.", "The network setting needs attention."],
  };
  const ATTENTION = {
    Browser: ["Citadel needs Microsoft Edge or Google Chrome to browse.", "Show details"],
    "Test launch": ["The browser didn't start in the background.", "Run the check again"],
    "Viewer port": ["Security software is blocking Citadel's local connection.", "Show details"],
    "Audit log": ["The activity log failed its integrity check.", "Show details"],
    "Self-update": ["Citadel can't update itself.", "Show check"],
  };
  // Page copy by the server's reason code: the sentence, and what to do about it.
  const REASONS = {
    policy_blocked: ["Your organization blocks automated browsing in this browser.", "Use a computer or a browser without that policy."],
    autostart_disabled_by_user: ["Citadel is turned off in this computer's startup settings, so it won't start when you sign in.", "Turn Citadel on under startup apps or login items."],
    autostart_elsewhere: ["Citadel starts a different copy when you sign in.", "The command to use this copy is below."],
    autostart_off: ["Citadel isn't set to start when you sign in."],
    autostart_unknown: ["Citadel couldn't read the sign-in setting."],
    worker_off: ["No background worker is running."],
    worker_log_large: ["The worker's log files are large.", "Citadel empties them the next time the worker starts."],
  };
  const AUTOSTART = { on: "On", off: "Off", disabled_by_user: "Off in startup settings", elsewhere: "Another copy starts", unknown: "Unknown" };
  const WORKER_CHECKS = ["Autostart", "Worker", "Worker log"];
  const toneOf = c => c.tone || (c.status === "FAIL" ? "problem" : c.status === "note" ? "note" : "ok");
  const rowCache = new Map();
  let lastChecks = [];
  let lastState = null;
  let enrollState = { stage: "idle" };
  let permissionsAvailable = false;
  let serverLost = false;
  window.citadelSetupConnected = available => {
    permissionsAvailable = !!available;
    updateEnrollControls();
    updateStatus();
  };

  function isConnected() {
    return permissionsAvailable || !!lastState?.connection?.registered || enrollState.stage === "connected" || enrollState.stage === "already";
  }

  function updateEnrollControls() {
    const connected = isConnected();
    const active = !!ACTIVE[enrollState.stage];
    $("enroll-start").hidden = active || connected;
    $("enroll-intro").hidden = connected;
    const done = $("enroll-done");
    done.hidden = !connected || active;
    if (!done.hidden) {
      const saved = lastState?.connection || {};
      const name = enrollState.node_name || saved.node_name;
      const orgName = enrollState.org_name || saved.org_name;
      const node = name ? "\"" + name + "\"" : "This PC";
      const org = orgName ? " in " + orgName : "";
      setNodeText(done, enrollState.stage === "already" ? node + " is already connected" + org + "." : "Connected: " + node + org + ".");
    }
    const worker = lastState?.worker;
    $("availability").hidden = !(connected && !active && worker);
    if (worker) {
      setText("availability-running", worker.running ? "On" : "Off");
      setText("availability-autostart", AUTOSTART[worker.autostart] || "Unknown");
    }
    // Pause and Resume (#2137) only on a PC with a known per-user worker.
    const control = !!(lastState?.worker_control && worker && connected && !active);
    $("worker-control").hidden = !control;
    $("worker-pause").hidden = !(control && worker.running);
    $("worker-resume").hidden = !(control && !worker.running);
  }

  // The doctor's lines are from the last check. The worker is read on every
  // poll, so its two lines follow that instead.
  function liveCheck(c) {
    const worker = lastState?.worker;
    if (!worker || (c.what !== "Worker" && c.what !== "Autostart")) return c;
    if (c.what === "Worker") return { ...c, status: "ok", tone: worker.running ? "ok" : "off", reason: worker.running ? "" : "worker_off" };
    const tone = { on: "ok", off: "off", unknown: "note" }[worker.autostart] || "attention";
    return { ...c, status: "ok", tone, reason: worker.autostart === "on" ? "" : "autostart_" + worker.autostart };
  }

  function setNodeText(el, value) {
    if (el.textContent !== value) el.textContent = value;
  }
  function setText(id, value) { setNodeText($(id), value); }

  // Stable rows keep controls and screen-reader context in place across polls.
  function syncRows(id, items, key, update) {
    const list = $(id);
    let rows = rowCache.get(id);
    if (!rows) { rows = new Map(); rowCache.set(id, rows); }
    const seen = new Set();
    for (const item of items) {
      const name = key(item);
      seen.add(name);
      let row = rows.get(name);
      if (!row) {
        row = document.createElement("li");
        rows.set(name, row);
        list.appendChild(row);
      }
      update(row, item);
    }
    for (const [name, row] of rows) {
      if (seen.has(name)) continue;
      if (document.activeElement && row.contains && row.contains(document.activeElement)) continue;
      if (row.remove) row.remove();
      rows.delete(name);
    }
  }

  let homeFocus = null;
  let postureRow = null;
  function showDetails(target) {
    homeFocus = document.activeElement;
    $("home-view").hidden = true;
    $("details-view").hidden = false;
    if (target) target.scrollIntoView({ block: "start" });
    $("details-back").focus({ preventScroll: true });
  }

  // A failed posture save is not one of the Checks, so the header points at the
  // attention row that carries it and its Try again action.
  function showPostureAttention() {
    if (!postureRow) return showDetails($("checks"));
    $("details-view").hidden = true;
    $("home-view").hidden = false;
    if (postureRow.scrollIntoView) postureRow.scrollIntoView({ block: "start" });
    postureRow._button?.focus({ preventScroll: true });
  }

  function updateStatus() {
    const connected = isConnected();
    const checks = lastChecks.filter(c => ["problem", "attention"].includes(toneOf(c)) && c.what !== "Harness" &&
      (connected || !WORKER_CHECKS.includes(c.what)));
    const worker = lastState?.worker;
    if (enrollState.posture_retry) checks.push({ what: "Posture", message: enrollState.posture });
    const apps = (lastState?.apps || []).filter(a => a.state !== "not_found");
    const active = !!ACTIVE[enrollState.stage];
    let title = "Ready", summary = "Your agent apps can use Citadel to browse the web for you. Everything stays on this computer.";
    let pill = connected ? "Connected to AceTeam" : "Local mode";
    let action = null;
    if (serverLost && lastState?.host === "app") {
      // The desktop app restarts its setup child and loads the fresh page.
      title = "Citadel stopped responding"; summary = "Restarting it...";
    } else if (serverLost) { title = "This page is no longer connected"; summary = "Close this tab and open Citadel again."; }
    else if (!lastState) { title = "Loading"; summary = "Checking this PC's setup state."; }
    else if (checks.length) {
      title = "Needs attention"; summary = checks.length + (checks.length === 1 ? " thing needs a look." : " things need a look.");
      action = checks.length === 1 && checks[0].what === "Posture" ? ["Show details", showPostureAttention] : ["Show details", () => showDetails($("checks"))];
    }
    else if (active) { title = "Connecting to AceTeam"; summary = "Enter the code on the AceTeam page to finish."; }
    else if (!connected && apps.length && !apps.some(a => a.state === "connected")) {
      title = "Almost ready"; summary = "Connect an agent app to start.";
      const app = apps.find(a => a.state === "available");
      if (app) action = ["Connect " + app.title, () => askConnect(app)];
    } else if (connected && worker && !worker.running) {
      title = "Connected, not available";
      if (enrollState.stage === "connected" && enrollState.worker_offer) {
        summary = "AceTeam agents can't use this PC until you make it available.";
        action = ["Make available", () => $("worker-start").click()];
      } else summary = "AceTeam agents can't use this PC while its background worker is off.";
    } else if (connected) summary = worker ? "AceTeam agents can use this PC to browse public websites. Your agent apps work as before." :
      "Your agent apps can use Citadel. This PC is connected to AceTeam.";
    setText("status-title", title);
    setText("status-summary", summary);
    setText("status-pill", pill);
    const button = $("status-action");
    button.hidden = !action;
    if (action) { button.textContent = action[0]; button.onclick = action[1]; }
    // Disconnect only shows when the server says this build wires it, so the
    // button and the server cannot drift apart.
    $("disconnect").hidden = !(connected && lastState?.disconnect_available);
    $("attention").hidden = !checks.length;
    postureRow = null;
    syncRows("attention-list", checks, c => c.what, (row, c) => {
      if (c.what === "Posture") postureRow = row;
      const [message, label] = c.what === "Posture" ? [c.message || "The connection settings could not be saved.", "Try again"] :
        REASONS[c.reason] ? [REASONS[c.reason][0], "Show details"] : ATTENTION[c.what] || ["A Citadel check needs attention.", "Show details"];
      if (!row._message) {
        row._message = document.createElement("span"); row.appendChild(row._message);
        row._button = document.createElement("button"); row.appendChild(row._button);
      }
      setNodeText(row._message, message + " ");
      setNodeText(row._button, label);
      row._button.onclick = c.what === "Posture" ? () => $("posture-retry").click() :
        c.what === "Test launch" && !REASONS[c.reason] ? () => $("full-check").click() : () => showDetails($("checks"));
    });
  }

  function renderChecks(checks) {
    lastChecks = (Array.isArray(checks) ? checks : []).map(liveCheck);
    $("advanced-autostart").hidden = !lastChecks.some(c => c.reason === "autostart_elsewhere");
    const visible = lastChecks.map((c, index) => ({ ...c, index })).filter(c => c.what !== "Harness");
    syncRows("checks", visible, c => c.what + ":" + c.index, (row, c) => {
      const [title, good, bad, note] = CHECKS[c.what] || [c.what, "This check is available.", "This check needs attention."];
      const tone = toneOf(c);
      const word = { problem: "Problem", off: "Off", note: "Note", attention: "Note" }[tone] || "OK";
      const copy = c.what === "Server" && tone === "ok" && c.display ? c.display :
        REASONS[c.reason] ? REASONS[c.reason].join(" ") : tone === "problem" ? bad : tone !== "ok" && note ? note : good;
      const value = title + ": " + word + ". " + copy;
      if (row.textContent !== value) row.textContent = value;
      row.className = tone === "problem" ? "danger" : "";
    });
    updateStatus();
  }

  function renderApps(apps) {
    const found = (apps || []).filter(a => a.state !== "not_found");
    const missing = (apps || []).filter(a => a.state === "not_found");
    syncRows("apps", found, a => a.name, (row, a) => {
      if (!row._name) {
        row._name = document.createElement("strong"); row.appendChild(row._name);
        row._state = document.createElement("span"); row.appendChild(row._state);
        row._button = document.createElement("button"); row.appendChild(row._button);
        row._file = document.createElement("details"); row.appendChild(row._file);
        const summary = document.createElement("summary"); summary.textContent = "Show settings file"; row._file.appendChild(summary);
        row._path = document.createElement("code"); row._file.appendChild(row._path);
        row._note = document.createElement("p"); row._file.appendChild(row._note);
        row._reveal = document.createElement("button"); row._reveal.textContent = "Show in folder"; row._file.appendChild(row._reveal);
        row._revealed = document.createElement("span"); row._file.appendChild(row._revealed);
      }
      setNodeText(row._name, a.title + " ");
      setNodeText(row._state, a.state === "connected" ? "Connected" : "");
      row._button.hidden = a.state === "connected";
      setNodeText(row._button, "Connect");
      row._button.onclick = () => askConnect(a);
      row._reveal.onclick = () => reveal("app_settings:" + a.name, row._revealed);
      setNodeText(row._path, a.path || "");
      setNodeText(row._note, a.note ? "Citadel isn't sure where this app keeps its settings. Check the file before connecting." : "");
    });
    $("other-apps").hidden = !missing.length;
    setText("other-apps-summary", missing.length + " more supported apps aren't installed");
    syncRows("missing-apps", missing, a => a.name, (row, a) => { if (row.textContent !== a.title) row.textContent = a.title; });
  }

  // The server resolves the name; the page never sends a path to open.
  async function reveal(target, message) {
    try { await api("POST", "/api/setup/reveal", { confirm: true, target }); setNodeText(message, ""); }
    catch (e) { setNodeText(message, " " + e.message); }
  }

  // Replacing a different Citadel entry has its own dialog, and the request
  // names the shown file a second time.
  async function askReplace(app) {
    if (!await ask("Replace the Citadel entry in " + app.title + "?", app.title + " has a different Citadel entry. Citadel will replace it with this copy's. Your other settings stay, and a backup is saved next to the old file.", "Replace", app.path)) return;
    await connect(app, true);
  }

  async function connect(app, replace) {
    $("connect-replace").hidden = true;
    try {
      const res = await api("POST", "/api/setup/connect/" + encodeURIComponent(app.name), replace ?
        { confirm: true, path: app.path, replace: true, confirm_replace: app.path } : { confirm: true, path: app.path });
      setText("connect-result", res.outcome === "already" ? app.title + " was already connected." :
        res.outcome === "declined" ? app.title + " already has a different Citadel entry, so nothing was changed." :
          "Connected. Restart " + app.title + ", then ask it to browse a site.");
      if (res.outcome === "declined") {
        $("connect-replace").hidden = false;
        $("connect-replace").onclick = () => askReplace(app);
      }
      await load();
    } catch (e) {
      setText("connect-result", "Could not connect " + app.title + ": " + e.message);
    }
  }

  function renderSessions(st) {
    setText("limit", "Up to " + st.max_sessions + " at once.");
    const sessions = st.sessions?.length ? st.sessions : [{ id: "empty", goal: "No sessions right now.", empty: true }];
    syncRows("sessions", sessions, s => s.id, (row, s) => {
      if (!row._title) {
        row._title = document.createElement("strong"); row.appendChild(row._title);
        row._sub = document.createElement("span"); row.appendChild(row._sub);
        row._button = document.createElement("button"); row.appendChild(row._button);
      }
      setNodeText(row._title, s.empty ? "No sessions right now." : (s.goal || "Session"));
      setNodeText(row._sub, s.empty ? " Ask your agent app to browse a site." : " On " + (s.domain || "a site") + ". " + (s.driver === "human" ? "You're in control." : "Agent is browsing."));
      row._button.hidden = !!s.empty;
      setNodeText(row._button, "Watch");
      row._button.onclick = () => $("open-viewer").click();
    });
    setText("sessions-note", st.sessions_note && st.sessions?.length ? "Another agent app is using Citadel's browser." : "");
  }

  async function load() {
    try {
      const st = await api("GET", "/api/setup/state");
      serverLost = false;
      lastState = st;
      renderChecks(st.checks);
      renderApps(st.apps);
      renderSessions(st);
      $("generic").value = st.generic_entry || "";
      $("reveal-logs").hidden = !st.worker;
      setText("setup-version", st.version ? "Version " + st.version : "");
      $("setup-updates").hidden = !st.auto_update;
      $("linux-service").hidden = !/Linux/i.test((typeof navigator === "undefined" ? "" :
        navigator.userAgentData?.platform || navigator.platform || ""));
      if (st.auto_update) {
        setText("setup-updates-state", !st.auto_update.available ? "This copy can't update itself." :
          typeof st.auto_update.enabled !== "boolean" ? "Couldn't read the update setting." :
          st.auto_update.enabled ? (st.auto_update.update_available ? "Signed update available: " + st.auto_update.update_available + ". Install it with citadel update install." : "Signed update checks: On. Citadel checks once a day while setup is open.") : "Signed update checks: Off.");
        $("setup-updates-off").hidden = !(st.auto_update.available && st.auto_update.enabled);
        $("setup-updates-on").hidden = !(st.auto_update.available && st.auto_update.enabled === false);
      }
      $("worker-updates").hidden = !st.worker_auto_update;
      if (st.worker_auto_update) {
        setText("worker-updates-state", st.worker_auto_update.message || "Couldn't read the worker update setting.");
        $("worker-updates-off").hidden = !st.worker_auto_update.enabled;
        $("worker-updates-on").hidden = !(st.worker_auto_update.available && st.worker_auto_update.enabled === false);
      }
      updateEnrollControls();
      updateStatus();
    } catch (e) {
      serverLost = true;
      updateStatus();
    }
  }

  $("full-check").onclick = async () => {
    $("full-check").disabled = true;
    try {
      const checks = (await api("POST", "/api/setup/doctor", {})).checks;
      if (lastState) lastState.checks = checks;
      renderChecks(checks);
    } catch (e) { /* shown by load */ }
    $("full-check").disabled = false;
  };
  $("copy").onclick = async () => {
    $("generic").select();
    try { await navigator.clipboard.writeText($("generic").value); } catch (e) { document.execCommand("copy"); }
  };
  $("copy-report").onclick = async () => {
    // The report is the one place the doctor's own text is used.
    const lines = ["Citadel " + (lastState?.version || "unknown version") + " (" + (lastState?.host || "browser") + ")"];
    for (const c of lastState?.checks || []) lines.push("[" + c.status + "] " + c.what + ": " + (c.detail || ""));
    const worker = lastState?.worker;
    if (worker) lines.push("Worker now: " + (worker.running ? "running" : "not running") + ", autostart " + worker.autostart);
    await navigator.clipboard.writeText(lines.join("\n"));
  };
  $("network-details").onclick = () => showDetails($("network-section"));
  $("copy-enroll").onclick = () => navigator.clipboard.writeText("citadel enroll");
  $("copy-passcode").onclick = () => navigator.clipboard.writeText("citadel passcode set");
  $("copy-autostart").onclick = () => navigator.clipboard.writeText("citadel worker autostart enable");
  $("copy-service").onclick = () => navigator.clipboard.writeText("citadel service install");
  $("enroll-how").onclick = () => showDetails($("advanced-enroll"));
  $("details-back").onclick = () => {
    $("details-view").hidden = true;
    $("home-view").hidden = false;
    if (homeFocus?.focus) homeFocus.focus({ preventScroll: true });
  };
  $("open-viewer").onclick = async () => {
    try { await api("POST", "/api/setup/open-viewer", {}); $("viewer-result").textContent = "Opened the viewer in a new tab."; }
    catch (e) { $("viewer-result").textContent = e.message; }
  };

  // Connect this PC to AceTeam. The server keeps the device code; the page
  // only ever sees the user code, the approval link and fixed messages.
  const ACTIVE = { starting: true, waiting: true, connecting: true, canceling: true };
  let enrollTimer = null;
  let qrFor = "";
  let qrURL = "";
  let presentedCode = "";
  let presentedLink = "";

  function clearQR() {
    if (qrURL) URL.revokeObjectURL(qrURL);
    qrURL = "";
    qrFor = "";
    $("enroll-qr").hidden = true;
    $("enroll-qr").removeAttribute("src");
  }

  async function showQR(link) {
    if (qrFor === link) return;
    clearQR();
    qrFor = link;
    try {
      const r = await fetch("/api/setup/enroll/qr", { credentials: "same-origin", headers: { "X-Citadel-CSRF": csrf } });
      if (!r.ok || qrFor !== link) return;
      qrURL = URL.createObjectURL(await r.blob());
      $("enroll-qr").src = qrURL;
      $("enroll-qr").hidden = false;
    } catch (e) { /* the link and code are enough */ }
  }

  function renderEnroll(st) {
    enrollState = st;
    const active = !!ACTIVE[st.stage];
    // The page retains the Connect button for a later retry.
    updateEnrollControls();
    $("enroll-start").disabled = active;
    $("enroll-cancel").hidden = !active || st.stage === "canceling";
    setText("enroll-message", st.message || "");
    $("enroll-message").className = st.stage === "failed" ? "refused" : "";
    const needsAdmin = st.failure === "misconfigured" || st.failure === "untrusted_node_dir" || st.failure === "untrusted_link";
    $("enroll-how").hidden = !needsAdmin;
    $("advanced-enroll").hidden = !needsAdmin;
    const waiting = st.stage === "waiting" && st.user_code && st.verification_url;
    $("enroll-code").hidden = !waiting;
    if (waiting) {
      setText("enroll-user-code", st.user_code);
      $("enroll-link").href = st.verification_url;
      showQR(st.verification_url);
      // Bring the approval code into view once, without taking the human's
      // viewport or keyboard focus back on every background state poll.
      if (presentedCode !== st.user_code || presentedLink !== st.verification_url) {
        $("enroll-code").scrollIntoView({ block: "center", behavior: "auto" });
        $("enroll-link").focus({ preventScroll: true });
        presentedCode = st.user_code;
        presentedLink = st.verification_url;
      }
    } else {
      presentedCode = "";
      presentedLink = "";
      clearQR();
    }
    $("enroll-posture").hidden = st.stage !== "connected" && st.stage !== "already";
    $("enroll-posture-failure").hidden = !st.posture_retry;
    setText("enroll-posture-failure", st.posture_retry ? st.posture || "The connection settings could not be saved." : "");
    // Enrollment state keeps the initial receipt. Permission polling and human
    // changes update this summary; don't restore the receipt's stale denials.
    $("enroll-posture").textContent = $("node-perms-posture").textContent ||
      "Check the current permission settings below before allowing agents to use this PC.";
    $("worker").hidden = !(st.stage === "connected" && st.worker_offer);
    $("posture-retry-row").hidden = !(st.stage === "connected" && st.posture_retry);
    if (active && !enrollTimer) enrollTimer = setInterval(pollEnroll, 1500);
    if (!active && enrollTimer) { clearInterval(enrollTimer); enrollTimer = null; }
    updateStatus();
  }

  async function pollEnroll() {
    try { renderEnroll(await api("GET", "/api/setup/enroll/state")); } catch (e) { /* shown by load */ }
  }

  $("enroll-start").onclick = async () => {
    if (!await ask("Connect this PC to AceTeam?", "Citadel will open AceTeam in your browser. Sign in, enter the code shown here, and approve.", "Continue")) return;
    $("enroll-start").disabled = true;
    try { renderEnroll(await api("POST", "/api/setup/enroll/start", { confirm: true })); }
    catch (e) { $("enroll-message").textContent = e.message; await pollEnroll(); }
  };
  $("enroll-cancel").onclick = async () => {
    try { renderEnroll(await api("POST", "/api/setup/enroll/cancel", { confirm: true })); } catch (e) { /* next poll */ }
  };

  function renderSteps(listId, msgId, res) {
    syncRows(listId, res.steps || [], s => s.name, (row, s) => {
      const copy = s.message || (s.status === "failed" ? "This step failed." :
        s.status === "skipped" ? "Skipped." : "Done.");
      const value = s.name + ": " + copy;
      if (row.textContent !== value) row.textContent = value;
      row.className = s.status === "failed" ? "danger" : "";
    });
    $(msgId).textContent = res.message || (res.ok ? (listId === "disconnect-steps" ? "Disconnected. Local mode keeps working." :
      listId === "setup-updates-steps" ? "The update setting is saved." :
        "This PC is available. AceTeam agents can browse public websites on it.") : "Not every step finished. Review the steps below.");
    $(msgId).className = res.ok ? "" : "refused";
  }

  async function runAction(path, button, listId, msgId) {
    button.disabled = true;
    $(msgId).textContent = "Working...";
    $(msgId).className = "";
    let result = null;
    try {
      result = await api("POST", path, { confirm: true });
      renderSteps(listId, msgId, result);
    } catch (e) {
      $(msgId).textContent = e.message;
      $(msgId).className = "refused";
    }
    button.disabled = false;
    return result;
  }

  $("posture-retry").onclick = async () => {
    $("posture-retry").disabled = true;
    try {
      const res = await api("POST", "/api/setup/posture/retry", { confirm: true });
      $("posture-retry-message").textContent = res.message || "";
    } catch (e) { $("posture-retry-message").textContent = e.message; }
    $("posture-retry").disabled = false;
    await pollEnroll();
  };
  $("worker-start").onclick = async () => {
    await runAction("/api/setup/worker/start", $("worker-start"), "worker-steps", "worker-message");
    await load();
  };
  async function workerControl(path, button) {
    button.disabled = true;
    const msg = $("worker-control-message");
    msg.textContent = "Working...";
    msg.className = "";
    try {
      const res = await api("POST", path, { confirm: true });
      msg.textContent = res.message || (res.ok ? "Done." : "Not every step finished.");
      msg.className = res.ok ? "" : "refused";
    } catch (e) {
      msg.textContent = e.message;
      msg.className = "refused";
    }
    button.disabled = false;
    await load();
  }
  $("worker-pause").onclick = async () => {
    if (!await ask("Pause this PC?", "AceTeam agents can't use this PC until you resume it. It starts again when you sign in if that is on.", "Pause")) return;
    await workerControl("/api/setup/worker/pause", $("worker-pause"));
  };
  $("worker-resume").onclick = () => workerControl("/api/setup/worker/resume", $("worker-resume"));
  $("setup-updates-off").onclick = async () => {
    await runAction("/api/setup/update/disable", $("setup-updates-off"), "setup-updates-steps", "setup-updates-message");
    await load();
  };
  $("setup-updates-on").onclick = async () => {
    await runAction("/api/setup/update/enable", $("setup-updates-on"), "setup-updates-steps", "setup-updates-message");
    await load();
  };
  $("worker-updates-off").onclick = async () => {
    await runAction("/api/setup/update/worker/disable", $("worker-updates-off"), "worker-updates-steps", "worker-updates-message");
    await load();
  };
  $("worker-updates-on").onclick = async () => {
    await runAction("/api/setup/update/worker/enable", $("worker-updates-on"), "worker-updates-steps", "worker-updates-message");
    await load();
  };
  $("reveal-workspace").onclick = () => reveal("workspace", $("reveal-workspace-message"));
  $("reveal-logs").onclick = () => reveal("log_folder", $("reveal-logs-message"));
  $("disconnect-start").onclick = async () => {
    const ok = await ask("Disconnect this PC from AceTeam?", "AceTeam agents can no longer use this PC. Citadel stops its background worker and won't start at sign-in. Your agent apps and saved logins keep working.", "Disconnect");
    if (!ok) return;
    const result = await runAction("/api/setup/disconnect", $("disconnect-start"), "disconnect-steps", "disconnect-message");
    if (result?.ok) { permissionsAvailable = false; if (lastState) lastState.connection = null; enrollState = { stage: "idle" }; updateStatus(); }
    await pollEnroll();
  };

  async function loadEnroll() {
    try {
      const st = await api("GET", "/api/setup/state");
      if (!st.enroll_available) return;
      $("enroll").hidden = false;
      await pollEnroll();
    } catch (e) { /* shown by load */ }
  }

  const passcodeButton = $("perm-passcode");
  if (passcodeButton) passcodeButton.onclick = openPasscodeDialog;

  load();
  loadEnroll();
  setInterval(load, 5000);
})();
