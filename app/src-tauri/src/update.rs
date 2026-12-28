//! In-app updates. Nothing is checked unless the window asks, and nothing is
//! installed until the user presses Update. A download is installed only if it
//! is signed with the update key for the version it is announced as.

use std::path::Path;
use std::sync::atomic::{AtomicBool, Ordering};

use serde::Serialize;
use tauri::utils::{config::BundleType, platform::bundle_type};
use tauri::AppHandle;
use tauri_plugin_updater::{Update, UpdaterExt};

const CHECK_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(15);

#[derive(Serialize)]
pub struct UpdateCheck {
    /// The newer version on offer, if there is one.
    version: Option<String>,
}

/// An update needs the public key in the build and an install type with a
/// published update file. macOS has none yet.
fn can_update(pubkey: &str, bundle: Option<BundleType>) -> bool {
    !pubkey.trim().is_empty()
        && matches!(
            bundle,
            Some(BundleType::AppImage | BundleType::Deb | BundleType::Msi | BundleType::Nsis)
        )
}

fn supported(app: &AppHandle) -> bool {
    let pubkey = app
        .config()
        .plugins
        .0
        .get("updater")
        .and_then(|updater| updater.get("pubkey"))
        .and_then(|key| key.as_str())
        .unwrap_or_default();
    can_update(pubkey, bundle_type())
}

async fn newer(app: &AppHandle) -> Result<Option<Update>, String> {
    let handle = app.clone();
    app.updater_builder()
        // Windows only: the installer replaces the services' files.
        .on_before_exit(move || crate::stop_services(&handle))
        .build()
        .map_err(|err| err.to_string())?
        .check()
        .await
        .map_err(|err| err.to_string())
}

/// Whether this install can update itself. Contacts no server.
#[tauri::command]
pub fn update_supported(app: AppHandle) -> bool {
    supported(&app)
}

#[tauri::command]
pub async fn update_check(app: AppHandle) -> Result<UpdateCheck, String> {
    if !supported(&app) {
        return Ok(UpdateCheck { version: None });
    }
    // Fetch the signed model catalogue alongside the update check; it is off
    // when update checks are off and failures never affect this result.
    crate::refresh_catalogue_in_background();
    let found = tokio::time::timeout(CHECK_TIMEOUT, newer(&app))
        .await
        .map_err(|_| "the update server did not answer".to_string())??;
    Ok(UpdateCheck {
        version: found.map(|update| update.version),
    })
}

/// Downloads, verifies and installs the newer version, then restarts the app.
#[tauri::command]
pub async fn update_install(app: AppHandle) -> Result<(), String> {
    if !supported(&app) {
        return Err("this install cannot update itself".to_string());
    }
    let update = newer(&app)
        .await?
        .ok_or_else(|| "there is no newer version".to_string())?;
    // The download is checked against the update key before it is returned.
    let package = update
        .download(|_, _| {}, || {})
        .await
        .map_err(|err| err.to_string())?;
    #[cfg(target_os = "linux")]
    let installed = bundle_type() == Some(BundleType::Deb) && install_deb(&package)?;
    #[cfg(not(target_os = "linux"))]
    let installed = false;
    if !installed {
        update.install(package).map_err(|err| err.to_string())?;
    }
    // Both raise RunEvent::Exit, which stops the services first.
    if std::env::var_os("APPIMAGE").is_some() {
        REOPEN.store(true, Ordering::SeqCst);
        app.exit(0);
    } else {
        app.request_restart();
    }
    Ok(())
}

/// Installs a checked .deb with the system's password window. The updater would
/// ask again in a window of its own after a refusal. Returns false if this
/// system has no such window, and the updater should try its other ways.
#[cfg(target_os = "linux")]
fn install_deb(package: &[u8]) -> Result<bool, String> {
    let dir = tempfile::Builder::new()
        .prefix("quiltmesh-update")
        .tempdir()
        .map_err(|err| err.to_string())?;
    let path = dir.path().join("package.deb");
    std::fs::write(&path, package).map_err(|err| err.to_string())?;
    match std::process::Command::new("pkexec")
        .args(["dpkg", "-i"])
        .arg(&path)
        .status()
    {
        Ok(status) => pkexec_result(status.code()),
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => Ok(false),
        Err(err) => Err(err.to_string()),
    }
}

/// pkexec exits with 126 when its window is closed and 127 when it could not
/// ask or was not allowed; any other code is dpkg's.
#[cfg(target_os = "linux")]
fn pkexec_result(code: Option<i32>) -> Result<bool, String> {
    match code {
        Some(0) => Ok(true),
        Some(126) => Err("the password window was closed".to_string()),
        Some(127) => Ok(false),
        _ => Err("the package could not be installed".to_string()),
    }
}

/// Set when an updated AppImage is to be opened once this one has exited.
static REOPEN: AtomicBool = AtomicBool::new(false);

/// Opens the updated AppImage if one is waiting. Tauri's own restart would hand
/// it this version's library path, with which system programs may not start.
pub(crate) fn reopen_appimage() {
    if !REOPEN.swap(false, Ordering::SeqCst) {
        return;
    }
    let Some(path) = std::env::var_os("APPIMAGE") else {
        return;
    };
    if let Err(err) = crate::service_command(Path::new(&path))
        .args(std::env::args_os().skip(1))
        .spawn()
    {
        eprintln!("could not reopen Quiltmesh: {err}");
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn updates_need_a_key_and_a_published_install_type() {
        assert!(can_update("key", Some(BundleType::AppImage)));
        assert!(can_update("key", Some(BundleType::Nsis)));
        assert!(!can_update("", Some(BundleType::Msi)));
        assert!(!can_update("key", Some(BundleType::App)));
        assert!(!can_update("key", None));
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn a_closed_password_window_is_not_asked_again() {
        assert_eq!(pkexec_result(Some(0)), Ok(true));
        assert!(pkexec_result(Some(126)).is_err());
        assert_eq!(pkexec_result(Some(127)), Ok(false));
        assert!(pkexec_result(Some(1)).is_err());
        assert!(pkexec_result(None).is_err());
    }
}
