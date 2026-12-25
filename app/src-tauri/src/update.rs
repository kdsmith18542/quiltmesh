//! In-app updates. Nothing is checked unless the window asks, and nothing is
//! installed until the user presses Update. A download is installed only if it
//! is signed with the update key for the version it is announced as.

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
    update
        .download_and_install(|_, _| {}, || {})
        .await
        .map_err(|err| err.to_string())?;
    // Raises RunEvent::Exit, which stops the services first.
    app.request_restart();
    Ok(())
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
}
