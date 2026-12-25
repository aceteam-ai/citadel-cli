use crate::tray::{self, SetupLink, Wake};
use crate::tray_state::{Progress, HIDDEN_ARG};
use serde::Deserialize;
use std::io::{BufRead, BufReader, Read};
use std::os::windows::process::CommandExt;
use std::path::Path;
use std::process::{ChildStdout, Command, Stdio};
use std::sync::{atomic::{AtomicBool, Ordering}, mpsc, Arc, Mutex};
use std::time::{Duration, Instant};
use tauri::{Manager, WebviewUrl, WebviewWindowBuilder};
use tauri_plugin_opener::OpenerExt;
use url::Url;

#[link(name = "user32")]
extern "system" {
    fn MessageBoxW(window: isize, text: *const u16, title: *const u16, kind: u32) -> i32;
}

pub(crate) fn native_message(message: &str) {
    let text: Vec<u16> = message.encode_utf16().chain(std::iter::once(0)).collect();
    let title: Vec<u16> = "Citadel setup".encode_utf16().chain(std::iter::once(0)).collect();
    unsafe { MessageBoxW(0, text.as_ptr(), title.as_ptr(), 0x40); }
}

#[derive(Deserialize)]
struct SetupHandshake {
    url: String,
    version: String,
    pid: u32,
}

fn setup_url(line: &str, child_pid: u32) -> Result<Url, &'static str> {
    if line.len() > 4096 { return Err("Setup handshake is too long"); }
    let handshake: SetupHandshake = serde_json::from_str(line).map_err(|_| "Invalid setup handshake")?;
    let url = Url::parse(&handshake.url).map_err(|_| "Invalid setup URL")?;
    if handshake.pid != child_pid || handshake.version.is_empty()
        || url.scheme() != "http" || url.host_str() != Some("127.0.0.1")
        || url.port().is_none() || url.path() != "/open"
        || url.query().is_none() || url.fragment().is_some()
        || !url.username().is_empty() || url.password().is_some()
    {
        return Err("Untrusted setup URL");
    }
    Ok(url)
}

fn same_setup_origin(url: &Url, setup: &Url) -> bool {
    url.scheme() == "http" && url.host_str() == Some("127.0.0.1")
        && url.port() == setup.port() && url.username().is_empty() && url.password().is_none()
}

#[derive(Debug, PartialEq, Eq)]
enum Navigation { Allow, External, Deny }

fn navigation(url: &Url, setup: Option<&Url>, dev: bool) -> Navigation {
    let splash = url.path() == "/windows.html" && url.username().is_empty()
        && url.password().is_none() &&
        ((url.scheme() == "tauri" && url.host_str() == Some("localhost") && url.port().is_none())
            || (url.scheme() == "http" && url.host_str() == Some("tauri.localhost") && url.port().is_none())
            || (dev && url.scheme() == "http" && url.host_str() == Some("127.0.0.1")
                && url.port() == Some(1420)));
    if splash || setup.is_some_and(|origin| same_setup_origin(url, origin)) { return Navigation::Allow; }
    if url.scheme() == "http" || url.scheme() == "https" { return Navigation::External; }
    Navigation::Deny
}

// The setup page is laid out for a window at least this large.
const MIN_WIDTH: f64 = 720.0;
const MIN_HEIGHT: f64 = 560.0;

const CREATE_NO_WINDOW: u32 = 0x0800_0000;

pub(crate) fn hidden_command(cli: &Path, args: &[&str]) -> Command {
    let mut command = Command::new(cli);
    command.args(args).creation_flags(CREATE_NO_WINDOW);
    command
}

/// Reads the handshake line, then hands each later progress line to progress
/// until the child closes its stdout.
fn read_setup_handshake(stdout: ChildStdout, pid: u32,
    progress: impl Fn(Progress) + Send + 'static) -> Option<Url> {
    let (send, receive) = mpsc::sync_channel(1);
    std::thread::spawn(move || {
        let mut stdout = BufReader::new(stdout);
        let mut next = || {
            let mut line = String::new();
            let read = stdout.by_ref().take(4097).read_line(&mut line);
            read.ok().filter(|n| *n > 0).map(|_| line)
        };
        let _ = send.send(next().and_then(|line| setup_url(&line, pid).ok()));
        while let Some(line) = next() {
            if let Ok(update) = serde_json::from_str(&line) { progress(update); }
        }
    });
    receive.recv_timeout(Duration::from_secs(15)).ok().flatten()
}

pub(crate) fn sibling_cli() -> Result<std::path::PathBuf, String> {
    let app = std::env::current_exe().map_err(|_| "Cannot locate desktop app")?;
    let path = app.parent().ok_or("Cannot locate desktop app folder")?.join("citadel.exe");
    if !path.is_file() { return Err("citadel.exe is missing beside the desktop app".into()); }
    Ok(path)
}

fn webview_unavailable(notify: impl FnOnce(&str)) {
    // Keep this path free of CLI startup. Browser setup has its own visible
    // lifecycle through its own Start menu entry.
    notify("The Citadel desktop window could not open. The WebView2 runtime is required. Install it from https://developer.microsoft.com/microsoft-edge/webview2/ and try again. You can still open setup in your browser from the \"Citadel browser setup\" Start menu entry.");
}

fn start_after_window(window_opened: bool, start: impl FnOnce(), notify: impl FnOnce(&str),
    exit: impl FnOnce(i32)) {
    if !window_opened {
        webview_unavailable(notify);
        exit(1);
        return;
    }
    start();
}

fn supervise_setup(app: tauri::AppHandle, allowed: Arc<Mutex<Option<Url>>>,
    link: Arc<SetupLink>, closing: Arc<AtomicBool>) {
    std::thread::spawn(move || {
        let stdin = &link.stdin;
        let mut rapid_exits = 0u32;
        while !closing.load(Ordering::SeqCst) {
            let cli = match sibling_cli() {
                Ok(path) => path,
                Err(error) => {
                    native_message(&error);
                    app.exit(1);
                    break;
                }
            };
            if link.resume.load(Ordering::SeqCst) {
                tray::resume_worker(&cli);
                link.resume.store(false, Ordering::SeqCst);
                link.wake(Wake::Refresh);
            }
            let started = Instant::now();
            let mut child = match hidden_command(&cli, &["local", "setup", "--app-hosted"])
                .stdin(Stdio::piped()).stdout(Stdio::piped()).stderr(Stdio::inherit()).spawn() {
                Ok(child) => child,
                Err(error) => {
                    native_message(&format!("Could not start local setup: {error}"));
                    app.exit(1);
                    break;
                }
            };
            let pid = child.id();
            if let Ok(mut slot) = stdin.lock() {
                *slot = child.stdin.take();
                // Resume or quit found no child to stop, so stop this one.
                if link.resume.load(Ordering::SeqCst) || closing.load(Ordering::SeqCst) { slot.take(); }
            }
            let progress = link.clone();
            let result = child.stdout.take().and_then(|stdout|
                read_setup_handshake(stdout, pid, move |update| progress.set_progress(update)));
            if let Some(url) = result {
                if !closing.load(Ordering::SeqCst) {
                    link.failed.store(false, Ordering::SeqCst);
                    link.wake(Wake::Refresh);
                    if let Ok(mut slot) = allowed.lock() { *slot = Some(url.clone()); }
                    if let Some(window) = app.get_webview_window("main") {
                        let _ = window.navigate(url);
                    }
                }
            } else {
                eprintln!("Local setup did not return a trusted URL");
                if let Ok(mut slot) = stdin.lock() { slot.take(); }
                let _ = child.kill();
            }
            let _ = child.wait();
            if let Ok(mut slot) = stdin.lock() { slot.take(); }
            if let Ok(mut slot) = allowed.lock() { slot.take(); }
            if closing.load(Ordering::SeqCst) { break; }
            link.set_progress(Progress::default());
            if link.resume.load(Ordering::SeqCst) { continue; }
            link.failed.store(true, Ordering::SeqCst);
            link.wake(Wake::Refresh);
            rapid_exits = if started.elapsed() >= Duration::from_secs(30) { 1 } else { rapid_exits + 1 };
            if rapid_exits >= 3 {
                native_message("Local setup stopped repeatedly. Open \"Citadel browser setup\" from the Start menu, then try the desktop app again.");
                app.exit(1);
                break;
            }
            std::thread::sleep(Duration::from_secs(1 << rapid_exits));
        }
    });
}

// The installer runs a second copy with this argument. The single-instance
// plugin hands it to the running app, which exits and so closes setup's stdin.
const QUIT_ARG: &str = "--quit";
const QUIT_TIMEOUT: Duration = Duration::from_secs(10);

fn quit_requested(args: &[String]) -> bool {
    args.iter().skip(1).any(|arg| arg == QUIT_ARG)
}

/// Closing the window keeps the app in the tray; Quit there ends it.
fn hide_on_close(window: &tauri::WebviewWindow) {
    let hidden = window.clone();
    window.on_window_event(move |event| {
        if let tauri::WindowEvent::CloseRequested { api, .. } = event {
            api.prevent_close();
            let _ = hidden.hide();
        }
    });
}

pub fn run() {
    let quitting = quit_requested(&std::env::args().collect::<Vec<_>>());
    if quitting {
        // Delivery blocks on the running app. Never let a hung one block setup.
        std::thread::spawn(|| {
            std::thread::sleep(QUIT_TIMEOUT);
            std::process::exit(1);
        });
    }
    let stdin = Arc::new(Mutex::new(None));
    let closing = Arc::new(AtomicBool::new(false));
    let stdin_for_exit = stdin.clone();
    let closing_for_exit = closing.clone();
    let (link, woken) = SetupLink::new(stdin);
    let hidden = std::env::args().skip(1).any(|arg| arg == HIDDEN_ARG);
    let app = tauri::Builder::default()
        .plugin(tauri_plugin_single_instance::init(|app, args, _cwd| {
            if quit_requested(&args) {
                app.exit(0);
                return;
            }
            if !args.iter().any(|arg| arg == HIDDEN_ARG) { tray::show_window(app); }
        }))
        .plugin(tauri_plugin_opener::init())
        .setup(move |app| {
            let allowed = Arc::new(Mutex::new(None::<Url>));
            let allowed_for_nav = allowed.clone();
            let app_for_nav = app.handle().clone();
            let app_for_popup = app.handle().clone();
            let window = WebviewWindowBuilder::new(app, "main", WebviewUrl::App("windows.html".into()))
                .title("Citadel")
                .inner_size(1040.0, 720.0)
                .min_inner_size(MIN_WIDTH, MIN_HEIGHT)
                .visible(!hidden)
                .on_navigation(move |url| {
                    let decision = allowed_for_nav.lock().ok().map_or(Navigation::Deny,
                        |slot| navigation(url, slot.as_ref(), cfg!(dev)));
                    match decision {
                        Navigation::Allow => true,
                        Navigation::External => {
                            let _ = app_for_nav.opener().open_url(url.as_str(), None::<&str>);
                            false
                        },
                        Navigation::Deny => false,
                    }
                })
                .on_new_window(move |url, _| {
                    if url.scheme() == "http" || url.scheme() == "https" {
                        let _ = app_for_popup.opener().open_url(url.as_str(), None::<&str>);
                    }
                    tauri::webview::NewWindowResponse::Deny
                })
                .build();
            start_after_window(window.is_ok(), || {
                // Without a tray icon a hidden window could not be reached.
                let tray = tray::install(app.handle(), link.clone(), woken);
                if let Ok(window) = &window {
                    if tray.is_ok() { hide_on_close(window); } else { let _ = window.show(); }
                }
                supervise_setup(app.handle().clone(), allowed, link, closing.clone());
            }, native_message, |code| app.handle().exit(code));
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("Citadel desktop failed to start");
    if quitting {
        // Building the app delivers the request and exits when another copy
        // runs. Getting here means none does, so open no window.
        std::process::exit(0);
    }
    app.run(move |_app, event| {
        if matches!(event, tauri::RunEvent::ExitRequested { .. } | tauri::RunEvent::Exit) {
            closing_for_exit.store(true, Ordering::SeqCst);
            if let Ok(mut slot) = stdin_for_exit.lock() { slot.take(); }
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    #[link(name = "kernel32")]
    extern "system" {
        fn GetConsoleWindow() -> isize;
    }

    #[test]
    fn accepts_only_the_childs_loopback_open_url() {
        let good = r#"{"url":"http://127.0.0.1:41987/open?code=one-use","version":"2.264.0","pid":42}"#;
        let url = setup_url(good, 42).unwrap();
        assert!(same_setup_origin(&Url::parse("http://127.0.0.1:41987/setup").unwrap(), &url));
        assert!(!same_setup_origin(&Url::parse("http://127.0.0.1:41988/setup").unwrap(), &url));
        assert!(setup_url(good, 43).is_err());
        for bad in ["http://localhost:41987/open?code=x", "http://127.0.0.1:41987/other?code=x",
            "https://127.0.0.1:41987/open?code=x", "http://127.0.0.1:41987/open"] {
            let line = serde_json::json!({"url": bad, "version": "2.264.0", "pid": 42}).to_string();
            assert!(setup_url(&line, 42).is_err(), "{bad}");
        }
    }

    #[test]
    fn missing_webview_shows_help_without_starting_setup() {
        let mut messages = Vec::new();
        let mut starts = 0;
        let mut exits = Vec::new();
        start_after_window(false, || starts += 1,
            |message| messages.push(message.to_owned()), |code| exits.push(code));
        assert_eq!(starts, 0, "missing WebView2 must never start setup");
        assert_eq!(exits, [1]);
        assert_eq!(messages.len(), 1);
        assert!(messages[0].contains("WebView2 runtime is required"));
        assert!(messages[0].contains("\"Citadel browser setup\" Start menu entry"));
    }

    #[test]
    fn navigation_keeps_setup_and_splash_on_exact_origins() {
        let setup = Url::parse("http://127.0.0.1:41987/open?code=one-use").unwrap();
        for (address, expected) in [
            ("tauri://localhost/windows.html", Navigation::Allow),
            ("http://tauri.localhost/windows.html", Navigation::Allow),
            ("http://tauri.localhost:4200/windows.html", Navigation::External),
            ("http://127.0.0.1:41987/setup", Navigation::Allow),
            ("http://127.0.0.1:41988/setup", Navigation::External),
            ("http://localhost:41987/setup", Navigation::External),
            ("http://user@127.0.0.1:41987/setup", Navigation::External),
            ("https://example.com/", Navigation::External),
            ("file:///C:/setup.html", Navigation::Deny),
        ] {
            let url = Url::parse(address).unwrap();
            assert_eq!(navigation(&url, Some(&setup), false), expected, "{address}");
        }
        let dev = Url::parse("http://127.0.0.1:1420/windows.html").unwrap();
        assert_eq!(navigation(&dev, None, true), Navigation::Allow);
        assert_eq!(navigation(&dev, None, false), Navigation::External);
    }

    #[test]
    fn quit_is_an_exact_argument_after_the_program_name() {
        let args = |list: &[&str]| list.iter().map(|arg| arg.to_string()).collect::<Vec<_>>();
        assert!(quit_requested(&args(&["citadel-desktop.exe", "--quit"])));
        for other in [&["citadel-desktop.exe"][..], &["--quit"], &["citadel-desktop.exe", "--quit-now"],
            &["citadel-desktop.exe", "citadel://quit"], &[]] {
            assert!(!quit_requested(&args(other)), "{other:?}");
        }
    }

    #[test]
    fn progress_lines_follow_the_handshake() {
        let handshake = r#"{"url":"http://127.0.0.1:41987/open?code=x","version":"2.264.0","pid":42}"#;
        let file = std::env::temp_dir().join(format!("citadel-progress-{}", std::process::id()));
        std::fs::write(&file, format!("{handshake}\nnot json\n{}\n",
            r#"{"enroll_stage":"waiting","posture_retry":false}"#)).unwrap();
        let mut child = hidden_command(Path::new("cmd.exe"), &["/c", "type", file.to_str().unwrap()])
            .stdout(Stdio::piped()).spawn().unwrap();
        let (send, stages) = mpsc::channel();
        let url = read_setup_handshake(child.stdout.take().unwrap(), 42,
            move |update| { let _ = send.send(update.enroll_stage); });
        assert!(url.is_some());
        assert_eq!(stages.recv_timeout(Duration::from_secs(10)).unwrap(), "waiting");
        assert!(stages.recv_timeout(Duration::from_secs(10)).is_err(), "only progress lines count");
        let _ = child.wait();
        let _ = std::fs::remove_file(&file);
    }

    #[test]
    fn hidden_console_probe() {
        if let Some(path) = std::env::var_os("CITADEL_HIDDEN_CONSOLE_PROBE") {
            let state = if unsafe { GetConsoleWindow() } == 0 { "hidden" } else { "visible" };
            std::fs::write(path, state).unwrap();
        }
    }

    #[test]
    fn app_hosted_command_does_not_create_console() {
        let marker = std::env::temp_dir().join(format!("citadel-hidden-console-{}", std::process::id()));
        let status = hidden_command(&std::env::current_exe().unwrap(), &["hidden_console_probe"])
            .env("CITADEL_HIDDEN_CONSOLE_PROBE", &marker)
            .stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null())
            .status().unwrap();
        assert!(status.success());
        let state = std::fs::read_to_string(&marker).unwrap();
        let _ = std::fs::remove_file(&marker);
        assert_eq!(state, "hidden", "the app-hosted child opened a console window");
    }
}
