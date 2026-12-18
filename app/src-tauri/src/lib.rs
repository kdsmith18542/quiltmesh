use std::{fs, path::PathBuf};

#[derive(serde::Serialize, serde::Deserialize)]
struct DaemonConfig {
    url: String,
    token: String,
}

fn daemon_config_path() -> Option<PathBuf> {
    if let Ok(dir) = std::env::var("QUILTMESH_STATE_DIR") {
        if !dir.is_empty() {
            return Some(PathBuf::from(dir).join("daemon.json"));
        }
    }
    dirs::config_dir().map(|d| d.join("quiltmesh").join("daemon.json"))
}

#[tauri::command]
fn daemon_config() -> Result<DaemonConfig, String> {
    let path = daemon_config_path().ok_or_else(|| "cannot locate config directory".to_string())?;
    let raw = fs::read_to_string(&path)
        .map_err(|e| format!("daemon not running ({}): {e}", path.display()))?;
    serde_json::from_str::<DaemonConfig>(&raw).map_err(|e| format!("invalid daemon config: {e}"))
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    tauri::Builder::default()
        .invoke_handler(tauri::generate_handler![daemon_config])
        .run(tauri::generate_context!())
        .expect("error while running Quiltmesh");
}
