//! What the tray shows, decided from plain values so it is tested without a
//! tray: the CLI's `worker state` report, the setup child's enrollment
//! progress and the app's own sign-in entry.

use serde::Deserialize;
use std::time::Duration;

/// `citadel worker state` (cmd/worker_state.go). Unknown fields are ignored.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct WorkerReport {
    pub enrolled: bool,
    pub machine_service: bool,
    pub worker: Option<Worker>,
    pub can_resume: bool,
    pub update_available: String,
    pub log_dir: String,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct Worker {
    pub running: bool,
    pub connected: Option<bool>,
}

/// One line the setup child writes after its handshake.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct Progress {
    pub enroll_stage: String,
    pub posture_retry: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Light { Grey, Green, Amber, Blue, Red }

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct View {
    pub status: String,
    pub light: Light,
    pub can_pause: bool,
    pub can_resume: bool,
}

pub enum Report<'a> { Pending, Failed, Ready(&'a WorkerReport) }

/// How long a running worker may stay silent before the tray calls it an
/// error. It covers a normal start and the supervisor's first restarts.
pub const SILENT_LIMIT: Duration = Duration::from_secs(120);

pub struct Inputs<'a> {
    pub report: Report<'a>,
    pub progress: &'a Progress,
    pub setup_failed: bool,
    /// How long the running worker has not answered.
    pub silent: Duration,
    /// A pause or resume in progress.
    pub busy: Option<&'a str>,
}

pub fn view(input: &Inputs) -> View {
    let report = match input.report { Report::Ready(report) => Some(report), _ => None };
    let (mut light, mut status) = state(input, report);
    let update = report.map_or("", |report| report.update_available.as_str());
    if !update.is_empty() {
        status = format!("{status} (update {update} available)");
        if matches!(light, Light::Green | Light::Grey) { light = Light::Blue; }
    }
    let idle = input.busy.is_none();
    View {
        status, light,
        can_pause: idle && report.and_then(|r| r.worker.as_ref()).is_some_and(|w| w.running),
        can_resume: idle && report.is_some_and(|r| r.can_resume),
    }
}

fn state(input: &Inputs, report: Option<&WorkerReport>) -> (Light, String) {
    let (light, status) = if let Some(busy) = input.busy {
        (Light::Amber, busy)
    } else if input.setup_failed {
        (Light::Red, "Error: local setup stopped and is starting again")
    } else if input.progress.posture_retry {
        (Light::Red, "Error: safe settings were not saved. Open Citadel to retry")
    } else if matches!(input.progress.enroll_stage.as_str(), "starting" | "waiting" | "connecting") {
        (Light::Amber, "Connecting to AceTeam")
    } else {
        match (&input.report, report) {
            (Report::Pending, _) => (Light::Grey, "Checking status"),
            (_, None) => (Light::Red, "Error: the worker status could not be read"),
            (_, Some(report)) => worker_state(report, input.silent),
        }
    };
    (light, status.to_owned())
}

fn worker_state(report: &WorkerReport, silent: Duration) -> (Light, &'static str) {
    if report.machine_service { return (Light::Grey, "Managed by an administrator's Citadel service"); }
    if !report.enrolled { return (Light::Grey, "Not connected (local mode)"); }
    match &report.worker {
        None => (Light::Grey, "Connected to AceTeam, worker status not known"),
        Some(Worker { running: false, .. }) => (Light::Grey, "Paused"),
        Some(Worker { connected: Some(true), .. }) => (Light::Green, "Online"),
        Some(Worker { connected: Some(false), .. }) => (Light::Amber, "Offline, retrying"),
        Some(_) if silent < SILENT_LIMIT => (Light::Amber, "Starting"),
        Some(_) => (Light::Red, "Error: the worker is not answering. See the log folder"),
    }
}

/// Draws the state as a dot in the icon's bottom right corner.
pub fn badge(rgba: &[u8], width: u32, height: u32, light: Light) -> Vec<u8> {
    let color = match light {
        Light::Grey => [0x9a, 0xa4, 0xb2, 0xff],
        Light::Green => [0x2e, 0xb8, 0x5c, 0xff],
        Light::Amber => [0xf5, 0xa6, 0x23, 0xff],
        Light::Blue => [0x3b, 0x82, 0xf6, 0xff],
        Light::Red => [0xe0, 0x3e, 0x3e, 0xff],
    };
    let mut out = rgba.to_vec();
    let radius = (width.min(height) / 4) as i64;
    let (cx, cy) = (width as i64 - radius - 1, height as i64 - radius - 1);
    for (index, pixel) in out.chunks_exact_mut(4).enumerate() {
        let (x, y) = (index as i64 % width as i64, index as i64 / width as i64);
        if (x - cx).pow(2) + (y - cy).pow(2) <= radius.pow(2) { pixel.copy_from_slice(&color); }
    }
    out
}

/// The app's own HKCU Run value. The uninstaller removes this name when it
/// starts the installed app (windows/installer.nsi).
pub const SIGN_IN_VALUE: &str = "CitadelDesktop";
pub const HIDDEN_ARG: &str = "--hidden";

/// The Run value for exe, or None for a path that is not on a local drive.
pub fn sign_in_command(exe: &str) -> Option<String> {
    let bytes = exe.as_bytes();
    let local = bytes.len() >= 4 && bytes[0].is_ascii_alphabetic() && bytes[1] == b':' && bytes[2] == b'\\';
    (local && !exe.contains('"')).then(|| format!("\"{exe}\" {HIDDEN_ARG}"))
}

/// Whether the sign-in entry starts this app. approved is the entry's
/// StartupApproved value: an odd first byte means the user switched it off in
/// Windows Settings.
pub fn sign_in_on(value: Option<&str>, approved: Option<&[u8]>, exe: &str) -> bool {
    let ours = sign_in_command(exe);
    value.zip(ours.as_deref()).is_some_and(|(value, ours)| value.eq_ignore_ascii_case(ours))
        && !switched_off(approved)
}

pub fn switched_off(approved: Option<&[u8]>) -> bool {
    approved.and_then(|data| data.first()).is_some_and(|byte| byte & 1 == 1)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn report(json: &str) -> WorkerReport { serde_json::from_str(json).unwrap() }

    fn show(json: &str) -> View { show_after(json, Duration::ZERO) }

    fn show_after(json: &str, silent: Duration) -> View {
        view(&Inputs { report: Report::Ready(&report(json)), progress: &Progress::default(),
            setup_failed: false, silent, busy: None })
    }

    #[test]
    fn every_worker_state_has_its_line_light_and_actions() {
        for (json, status, light, pause, resume) in [
            (r#"{"enrolled":false,"worker":{"running":false,"autostart":"off","connected":null}}"#,
                "Not connected (local mode)", Light::Grey, false, false),
            (r#"{"enrolled":true,"worker":{"running":false},"can_resume":true}"#, "Paused", Light::Grey, false, true),
            (r#"{"enrolled":true,"worker":{"running":false},"can_resume":false}"#, "Paused", Light::Grey, false, false),
            (r#"{"enrolled":true,"worker":{"running":true,"connected":true},"new_field":1}"#,
                "Online", Light::Green, true, false),
            (r#"{"enrolled":true,"worker":{"running":true,"connected":false}}"#,
                "Offline, retrying", Light::Amber, true, false),
            (r#"{"enrolled":true,"worker":{"running":true,"connected":null}}"#, "Starting", Light::Amber, true, false),
            (r#"{"enrolled":true,"machine_service":true,"worker":{"running":false}}"#,
                "Managed by an administrator's Citadel service", Light::Grey, false, false),
            (r#"{"enrolled":true,"worker":null}"#,
                "Connected to AceTeam, worker status not known", Light::Grey, false, false),
            (r#"{"enrolled":true,"worker":{"running":true,"connected":true},"update_available":"v9.0.0"}"#,
                "Online (update v9.0.0 available)", Light::Blue, true, false),
            (r#"{"enrolled":true,"worker":{"running":true,"connected":false},"update_available":"v9.0.0"}"#,
                "Offline, retrying (update v9.0.0 available)", Light::Amber, true, false),
        ] {
            let want = View { status: status.into(), light, can_pause: pause, can_resume: resume };
            assert_eq!(show(json), want, "{json}");
        }
        let silent = show_after(r#"{"enrolled":true,"worker":{"running":true}}"#, SILENT_LIMIT);
        assert_eq!((silent.light, silent.can_pause), (Light::Red, true));
    }

    #[test]
    fn setup_progress_and_failures_come_before_the_worker() {
        let paused = report(r#"{"enrolled":true,"worker":{"running":false},"can_resume":true}"#);
        let none = Progress::default;
        let stage = |stage: &str, posture_retry| Progress { enroll_stage: stage.into(), posture_retry };
        let input = |progress: Progress, setup_failed, busy| view(&Inputs { report: Report::Ready(&paused),
            progress: &progress, setup_failed, silent: Duration::ZERO, busy });
        for name in ["starting", "waiting", "connecting"] {
            assert_eq!(input(stage(name, false), false, None).status, "Connecting to AceTeam");
        }
        assert_eq!(input(stage("connected", false), false, None).status, "Paused");
        assert_eq!(input(stage("connected", true), false, None).light, Light::Red);
        assert_eq!(input(none(), true, None).light, Light::Red);
        let busy = input(none(), false, Some("Pausing"));
        assert_eq!((busy.status.as_str(), busy.can_pause, busy.can_resume), ("Pausing", false, false));
        let missing = |report| view(&Inputs { report, progress: &none(), setup_failed: false,
            silent: Duration::ZERO, busy: None });
        assert_eq!(missing(Report::Pending).light, Light::Grey);
        assert_eq!(missing(Report::Failed).light, Light::Red);
    }

    #[test]
    fn badge_changes_only_the_bottom_right_corner() {
        let icon = vec![7u8; 32 * 32 * 4];
        let green = badge(&icon, 32, 32, Light::Green);
        assert_eq!(green.len(), icon.len());
        assert_eq!(green[..4], icon[..4]);
        let center = (23 * 32 + 23) * 4;
        assert_eq!(green[center..center + 4], [0x2e, 0xb8, 0x5c, 0xff]);
        assert_ne!(green, badge(&icon, 32, 32, Light::Red));
    }

    #[test]
    fn sign_in_entry_is_this_app_hidden_and_not_switched_off() {
        let exe = r"C:\Users\Test User\AppData\Local\Citadel\citadel-desktop.exe";
        let value = sign_in_command(exe).unwrap();
        assert_eq!(value, format!("\"{exe}\" --hidden"));
        assert!(sign_in_on(Some(&value), None, exe));
        assert!(sign_in_on(Some(&value.to_uppercase()), Some(&[2, 0]), exe));
        assert!(!sign_in_on(Some(&value), Some(&[3, 0]), exe));
        assert!(!sign_in_on(Some(r#""C:\Other\citadel-desktop.exe" --hidden"#), None, exe));
        assert!(!sign_in_on(None, None, exe));
        for bad in [r"\\server\share\app.exe", r"\\?\C:\app.exe", "app.exe", "C:\\a\"b.exe"] {
            assert_eq!(sign_in_command(bad), None, "{bad}");
        }
    }
}
