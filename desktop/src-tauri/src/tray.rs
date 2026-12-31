//! The Windows tray icon: the worker's state, Pause and Resume, the app's own
//! sign-in entry, the log folder and Quit. Everything about the worker goes
//! through the citadel.exe beside the app; this file runs only fixed commands.

use crate::tray_state::{badge, sign_in_command, sign_in_on, switched_off, view, Inputs, Light,
    Progress, Report, View, WorkerReport, SIGN_IN_VALUE};
use crate::windows::{hidden_command, native_message, sibling_cli};
use std::path::Path;
use std::process::{ChildStdin, Stdio};
use std::sync::{atomic::{AtomicBool, Ordering}, mpsc, Arc, Mutex};
use std::time::{Duration, Instant};
use tauri::image::Image;
use tauri::menu::{CheckMenuItem, MenuBuilder, MenuItem};
use tauri::tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent};
use tauri::{AppHandle, Manager, Wry};
use tauri_plugin_opener::OpenerExt;
use windows_registry::CURRENT_USER;

const RUN_KEY: &str = r"Software\Microsoft\Windows\CurrentVersion\Run";
const APPROVED_KEY: &str = r"Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run";
const POLL: Duration = Duration::from_secs(10);
/// A self-update moves citadel.exe for a moment, so one failed read is not news.
const FAILED_READS: u32 = 3;

#[link(name = "shell32")]
extern "system" {
    fn IsUserAnAdmin() -> i32;
}

pub enum Wake { Refresh, Pause, ToggleSignIn, OpenLogs }

/// What the setup supervisor and the tray share.
pub struct SetupLink {
    pub progress: Mutex<Progress>,
    pub failed: AtomicBool,
    /// Resume was asked for. The supervisor clears it once it has run.
    pub resume: AtomicBool,
    /// The setup child's stdin. Dropping it asks the child to stop.
    pub stdin: Arc<Mutex<Option<ChildStdin>>>,
    wake: mpsc::Sender<Wake>,
}

impl SetupLink {
    pub fn new(stdin: Arc<Mutex<Option<ChildStdin>>>) -> (Arc<Self>, mpsc::Receiver<Wake>) {
        let (wake, woken) = mpsc::channel();
        (Arc::new(Self { progress: Mutex::default(), failed: AtomicBool::new(false),
            resume: AtomicBool::new(false), stdin, wake }), woken)
    }

    pub fn wake(&self, wake: Wake) { let _ = self.wake.send(wake); }

    pub fn set_progress(&self, progress: Progress) {
        if let Ok(mut slot) = self.progress.lock() { *slot = progress; }
        self.wake(Wake::Refresh);
    }

    /// The setup child may still hold this PC's AceTeam connection from an
    /// enrollment, and one node key must have one endpoint. So the child stops
    /// first, and its supervisor starts the worker before the next child.
    fn request_resume(&self) {
        self.resume.store(true, Ordering::SeqCst);
        if let Ok(mut slot) = self.stdin.lock() { slot.take(); }
        self.wake(Wake::Refresh);
    }
}

/// Shows a message without blocking the caller.
fn notify(message: &'static str) {
    std::thread::spawn(move || native_message(message));
}

fn run_quietly(cli: &Path, args: &[&str]) -> bool {
    hidden_command(cli, args).stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null())
        .status().is_ok_and(|status| status.success())
}

fn read_report(cli: &Path) -> Option<WorkerReport> {
    let output = hidden_command(cli, &["worker", "state"])
        .stdin(Stdio::null()).stderr(Stdio::null()).output().ok()?;
    if !output.status.success() { return None; }
    serde_json::from_slice(&output.stdout).ok()
}

/// Starts the per-user worker. Only the setup supervisor calls it, while no
/// setup child runs. The state is read again: it may have changed since the
/// menu was drawn.
pub fn resume_worker(cli: &Path) {
    if unsafe { IsUserAnAdmin() } != 0 {
        notify("Citadel is running as administrator, so it did not start the worker. Quit Citadel, open it normally, then resume.");
        return;
    }
    if !read_report(cli).is_some_and(|report| report.can_resume) {
        notify("The worker can't be resumed right now. Open Citadel to see its status.");
        return;
    }
    if !run_quietly(cli, &["work", "--background"]) {
        notify("Citadel could not start the worker. Open the log folder from the tray menu for details.");
    }
}

fn app_exe() -> String {
    std::env::current_exe().ok().and_then(|path| path.to_str().map(str::to_owned)).unwrap_or_default()
}

fn approved(name: &str) -> Option<Vec<u8>> {
    CURRENT_USER.open(APPROVED_KEY).ok()?.get_value(name).ok().map(|value| value.to_vec())
}

fn sign_in_enabled(name: &str, exe: &str) -> bool {
    let value = CURRENT_USER.open(RUN_KEY).and_then(|key| key.get_string(name)).ok();
    sign_in_on(value.as_deref(), approved(name).as_deref(), exe)
}

fn set_sign_in(name: &str, exe: &str, on: bool) -> Result<(), &'static str> {
    const FAILED: &str = "Citadel could not change its sign-in setting.";
    let key = CURRENT_USER.create(RUN_KEY).map_err(|_| FAILED)?;
    if !on { return key.remove_value(name).map_err(|_| FAILED); }
    let command = sign_in_command(exe)
        .ok_or("Citadel starts at sign-in only when it is installed on a local drive.")?;
    key.set_string(name, &command).map_err(|_| FAILED)?;
    if switched_off(approved(name).as_deref()) {
        return Err("Citadel is switched off in Windows Settings > Apps > Startup. Turn it on there.");
    }
    Ok(())
}

pub fn show_window(app: &AppHandle) {
    if let Some(window) = app.get_webview_window("main") {
        let _ = window.unminimize();
        let _ = window.show();
        let _ = window.set_focus();
    }
}

struct Items {
    status: MenuItem<Wry>,
    pause: MenuItem<Wry>,
    resume: MenuItem<Wry>,
    sign_in: CheckMenuItem<Wry>,
}

fn state_icon(app: &AppHandle, light: Light) -> Option<Image<'static>> {
    let icon = app.default_window_icon()?;
    Some(Image::new_owned(badge(icon.rgba(), icon.width(), icon.height(), light), icon.width(), icon.height()))
}

const TRAY_ID: &str = "citadel";

/// Adds the tray icon and starts the thread that keeps it current.
pub fn install(app: &AppHandle, link: Arc<SetupLink>, woken: mpsc::Receiver<Wake>) -> tauri::Result<()> {
    let item = |id: &str, text: &str, enabled| MenuItem::with_id(app, id, text, enabled, None::<&str>);
    let items = Items {
        status: item("status", "Checking status", false)?,
        pause: item("pause", "Pause node", false)?,
        resume: item("resume", "Resume node", false)?,
        sign_in: CheckMenuItem::with_id(app, "sign-in", "Start Citadel when I sign in", false, false, None::<&str>)?,
    };
    let menu = MenuBuilder::new(app)
        .item(&item("open", "Open Citadel", true)?).item(&items.status).separator()
        .item(&items.pause).item(&items.resume).separator()
        .item(&items.sign_in).item(&item("logs", "Open log folder", true)?).separator()
        .item(&item("quit", "Quit", true)?).build()?;
    let clicks = link.clone();
    let mut tray = TrayIconBuilder::with_id(TRAY_ID).menu(&menu).tooltip("Citadel")
        .show_menu_on_left_click(false)
        .on_menu_event(move |app, event| match event.id().as_ref() {
            "open" => show_window(app),
            "pause" => clicks.wake(Wake::Pause),
            "resume" => clicks.request_resume(),
            "sign-in" => clicks.wake(Wake::ToggleSignIn),
            "logs" => clicks.wake(Wake::OpenLogs),
            "quit" => app.exit(0),
            _ => {}
        })
        .on_tray_icon_event(|tray, event| {
            if let TrayIconEvent::Click { button: MouseButton::Left, button_state: MouseButtonState::Up, .. } = event {
                show_window(tray.app_handle());
            }
        });
    if let Some(icon) = state_icon(app, Light::Grey) { tray = tray.icon(icon); }
    tray.build(app)?;
    let app = app.clone();
    std::thread::spawn(move || keep_current(&app, &items, &link, &woken));
    Ok(())
}

fn keep_current(app: &AppHandle, items: &Items, link: &SetupLink, woken: &mpsc::Receiver<Wake>) {
    let exe = app_exe();
    let mut report: Option<WorkerReport> = None;
    let mut failures = 0;
    let mut silent_since: Option<Instant> = None;
    let mut shown: Option<(View, bool, bool)> = None;
    let mut pausing = false;
    loop {
        if !pausing {
            match sibling_cli().ok().and_then(|cli| read_report(&cli)) {
                Some(fresh) => { report = Some(fresh); failures = 0; }
                None => {
                    failures += 1;
                    if failures >= FAILED_READS { report = None; }
                }
            }
        }
        let silent = report.as_ref().and_then(|r| r.worker.as_ref())
            .is_some_and(|worker| worker.running && worker.connected.is_none());
        silent_since = if silent { silent_since.or_else(|| Some(Instant::now())) } else { None };
        let progress = link.progress.lock().map(|slot| slot.clone()).unwrap_or_default();
        let view = view(&Inputs {
            report: match &report {
                Some(report) => Report::Ready(report),
                None if failures >= FAILED_READS => Report::Failed,
                None => Report::Pending,
            },
            progress: &progress,
            setup_failed: link.failed.load(Ordering::SeqCst),
            silent: silent_since.map_or(Duration::ZERO, |since| since.elapsed()),
            busy: if pausing { Some("Pausing") }
                else if link.resume.load(Ordering::SeqCst) { Some("Resuming") } else { None },
        });
        let sign_in = sign_in_enabled(SIGN_IN_VALUE, &exe);
        let offer_sign_in = sign_in || report.as_ref().is_some_and(|r| r.enrolled);
        let next = (view, sign_in, offer_sign_in);
        if shown.as_ref() != Some(&next) {
            show(app, items, &next);
            shown = Some(next);
        }
        if pausing {
            if !sibling_cli().is_ok_and(|cli| run_quietly(&cli, &["worker", "stop"])) {
                notify("Citadel could not stop the worker. Try again, or open the log folder for details.");
            }
            pausing = false;
            continue;
        }
        match woken.recv_timeout(POLL) {
            Ok(Wake::Refresh) | Err(mpsc::RecvTimeoutError::Timeout) => {}
            Ok(Wake::Pause) => pausing = true,
            Ok(Wake::ToggleSignIn) => {
                if let Err(message) = set_sign_in(SIGN_IN_VALUE, &exe, !sign_in) { notify(message); }
                // Windows already flipped the check mark; draw the real state.
                shown = None;
            }
            Ok(Wake::OpenLogs) => {
                let dir = report.as_ref().map_or("", |report| report.log_dir.as_str());
                if !Path::new(dir).is_dir() {
                    notify("There is no log folder yet. The worker creates it when it first starts.");
                } else if app.opener().open_path(dir, None::<&str>).is_err() {
                    notify("Citadel could not open the log folder.");
                }
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => return,
        }
    }
}

fn show(app: &AppHandle, items: &Items, (view, sign_in, offer_sign_in): &(View, bool, bool)) {
    let _ = items.status.set_text(&view.status);
    let _ = items.pause.set_enabled(view.can_pause);
    let _ = items.resume.set_enabled(view.can_resume);
    let _ = items.sign_in.set_checked(*sign_in);
    let _ = items.sign_in.set_enabled(*offer_sign_in);
    if let Some(tray) = app.tray_by_id(TRAY_ID) {
        let _ = tray.set_tooltip(Some(format!("Citadel: {}", view.status)));
        let _ = tray.set_icon(state_icon(app, view.light));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Uses a test-only value name; it never touches the app's real entry.
    #[test]
    fn sign_in_entry_round_trips_through_the_registry() {
        let name = format!("CitadelDesktopTest-{}", std::process::id());
        let exe = r"C:\Users\Test User\AppData\Local\Citadel\citadel-desktop.exe";
        assert!(!sign_in_enabled(&name, exe));
        set_sign_in(&name, exe, true).unwrap();
        let on = sign_in_enabled(&name, exe);
        let elsewhere = sign_in_enabled(&name, r"C:\Other\citadel-desktop.exe");
        set_sign_in(&name, exe, false).unwrap();
        assert!(on && !elsewhere);
        assert!(!sign_in_enabled(&name, exe));
    }

    #[test]
    fn resume_closes_the_setup_childs_stdin_first() {
        let mut child = hidden_command(Path::new("cmd.exe"), &["/c", "more"])
            .stdin(Stdio::piped()).stdout(Stdio::null()).spawn().unwrap();
        let (link, woken) = SetupLink::new(Arc::new(Mutex::new(child.stdin.take())));
        link.request_resume();
        assert!(link.resume.load(Ordering::SeqCst));
        assert!(link.stdin.lock().unwrap().is_none());
        assert!(matches!(woken.try_recv(), Ok(Wake::Refresh)));
        assert!(child.wait().unwrap().success());
    }
}
