use serde::Deserialize;
use std::io::{BufRead, BufReader};
use std::os::windows::process::CommandExt;
use std::path::Path;
use std::process::{ChildStdin, Command, Stdio};
use std::sync::{atomic::{AtomicBool, Ordering}, Arc, Mutex};
use std::time::Duration;
use tauri::{Manager, WebviewUrl, WebviewWindowBuilder};
use tauri_plugin_opener::OpenerExt;
use url::Url;

#[link(name = "user32")]
extern "system" {
    fn MessageBoxW(window: isize, text: *const u16, title: *const u16, kind: u32) -> i32;
}

fn native_message(message: &str) {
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
        && url.port() == setup.port()
}

fn sibling_cli() -> Result<std::path::PathBuf, String> {
    let app = std::env::current_exe().map_err(|_| "Cannot locate desktop app")?;
    let path = app.parent().ok_or("Cannot locate desktop app folder")?.join("citadel.exe");
    if !path.is_file() { return Err("citadel.exe is missing beside the desktop app".into()); }
    Ok(path)
}

// Browser-mode setup waits for a signal, so give it a visible console whose
// Close button owns that lifetime after the desktop app exits.
const CREATE_NEW_CONSOLE: u32 = 0x00000010;

fn browser_fallback_command(cli: &Path) -> Command {
    let mut command = Command::new(cli);
    command.args(["local", "setup"]).creation_flags(CREATE_NEW_CONSOLE);
    command
}

fn browser_fallback() -> Result<(), String> {
    let cli = sibling_cli()?;
    browser_fallback_command(&cli).spawn()
        .map(|_| ())
        .map_err(|error| format!("Could not open browser setup: {error}"))
}

fn supervise_setup(app: tauri::AppHandle, allowed: Arc<Mutex<Option<Url>>>,
    stdin: Arc<Mutex<Option<ChildStdin>>>, closing: Arc<AtomicBool>) {
    std::thread::spawn(move || {
        while !closing.load(Ordering::SeqCst) {
            let cli = match sibling_cli() {
                Ok(path) => path,
                Err(error) => {
                    native_message(&error);
                    app.exit(1);
                    break;
                }
            };
            let mut child = match Command::new(cli).args(["local", "setup", "--app-hosted"])
                .stdin(Stdio::piped()).stdout(Stdio::piped()).stderr(Stdio::inherit()).spawn() {
                Ok(child) => child,
                Err(error) => { eprintln!("Could not start local setup: {error}"); break; }
            };
            let pid = child.id();
            if let Ok(mut slot) = stdin.lock() { *slot = child.stdin.take(); }
            let mut line = String::new();
            let result = child.stdout.take().and_then(|stdout| {
                BufReader::new(stdout).read_line(&mut line).ok().map(|_| ())
            }).and_then(|_| setup_url(&line, pid).ok());
            if let Some(url) = result {
                if !closing.load(Ordering::SeqCst) {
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
            std::thread::sleep(Duration::from_secs(1));
        }
    });
}

pub fn run() {
    let stdin = Arc::new(Mutex::new(None));
    let closing = Arc::new(AtomicBool::new(false));
    let stdin_for_exit = stdin.clone();
    let closing_for_exit = closing.clone();
    tauri::Builder::default()
        .plugin(tauri_plugin_single_instance::init(|app, _args, _cwd| {
            if let Some(window) = app.get_webview_window("main") {
                let _ = window.show();
                let _ = window.set_focus();
            }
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
                .on_navigation(move |url| {
                    if url.path() == "/windows.html"
                        && ((url.scheme() == "tauri" && url.host_str() == Some("localhost"))
                            || (url.scheme() == "http" && url.host_str() == Some("tauri.localhost"))
                            || (cfg!(dev) && url.scheme() == "http"
                                && url.host_str() == Some("127.0.0.1") && url.port() == Some(1420)))
                    { return true; }
                    if let Ok(slot) = allowed_for_nav.lock() {
                        if slot.as_ref().is_some_and(|setup| same_setup_origin(url, setup)) {
                            return true;
                        }
                    }
                    if url.scheme() == "http" || url.scheme() == "https" {
                        let _ = app_for_nav.opener().open_url(url.as_str(), None::<&str>);
                    }
                    false
                })
                .on_new_window(move |url, _| {
                    if url.scheme() == "http" || url.scheme() == "https" {
                        let _ = app_for_popup.opener().open_url(url.as_str(), None::<&str>);
                    }
                    tauri::webview::NewWindowResponse::Deny
                })
                .build();
            if window.is_err() {
                native_message("The desktop window could not open. Citadel setup will open in your browser with a console window. Close that console window to stop setup. If WebView2 is missing, install it from https://developer.microsoft.com/microsoft-edge/webview2/ and try again.");
                match browser_fallback() {
                    Ok(()) => app.handle().exit(0),
                    Err(error) => { native_message(&error); app.handle().exit(1); }
                }
                return Ok(());
            }
            supervise_setup(app.handle().clone(), allowed, stdin.clone(), closing.clone());
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("Citadel desktop failed to start")
        .run(move |_app, event| {
            if matches!(event, tauri::RunEvent::ExitRequested { .. } | tauri::RunEvent::Exit) {
                closing_for_exit.store(true, Ordering::SeqCst);
                if let Ok(mut slot) = stdin_for_exit.lock() { slot.take(); }
            }
        });
}

#[cfg(test)]
mod tests {
    use super::*;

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
    fn browser_fallback_has_a_visible_closeable_lifetime() {
        let command = browser_fallback_command(Path::new(r"C:\Citadel\citadel.exe"));
        assert_eq!(command.get_program(), Path::new(r"C:\Citadel\citadel.exe").as_os_str());
        assert_eq!(command.get_args().collect::<Vec<_>>(),
            [std::ffi::OsStr::new("local"), std::ffi::OsStr::new("setup")]);
        assert_eq!(CREATE_NEW_CONSOLE, 0x00000010);
    }
}
