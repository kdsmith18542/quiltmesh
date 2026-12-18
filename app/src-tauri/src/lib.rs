use std::{
    fs,
    net::{TcpStream, ToSocketAddrs},
    path::PathBuf,
    process::{Child, Command, Stdio},
    sync::Mutex,
    time::Duration,
};

use tauri::Manager;

#[derive(serde::Serialize, serde::Deserialize)]
struct DaemonConfig {
    url: String,
    token: String,
}

#[derive(Default)]
struct DaemonState {
    child: Mutex<Option<Child>>,
}

fn daemon_config_path() -> Option<PathBuf> {
    if let Ok(dir) = std::env::var("QUILTMESH_STATE_DIR") {
        if !dir.is_empty() {
            return Some(PathBuf::from(dir).join("daemon.json"));
        }
    }
    dirs::config_dir().map(|d| d.join("quiltmesh").join("daemon.json"))
}

fn read_daemon_config() -> Result<DaemonConfig, String> {
    let path = daemon_config_path().ok_or_else(|| "cannot locate config directory".to_string())?;
    let raw = fs::read_to_string(&path)
        .map_err(|e| format!("daemon not running ({}): {e}", path.display()))?;
    serde_json::from_str::<DaemonConfig>(&raw).map_err(|e| format!("invalid daemon config: {e}"))
}

fn daemon_binary() -> Option<PathBuf> {
    if let Ok(path) = std::env::var("QUILTMESH_DAEMON") {
        if !path.is_empty() {
            return Some(PathBuf::from(path));
        }
    }
    let exe = std::env::current_exe().ok()?;
    let dir = exe.parent()?;
    let sidecar = dir.join(if cfg!(windows) { "qm-daemon.exe" } else { "qm-daemon" });
    if sidecar.exists() {
        return Some(sidecar);
    }
    Some(PathBuf::from(if cfg!(windows) { "qm-daemon.exe" } else { "qm-daemon" }))
}

fn daemon_reachable(cfg: &DaemonConfig) -> bool {
    let Ok(u) = url::Url::parse(&cfg.url) else {
        return false;
    };
    let Some(host) = u.host_str() else { return false };
    let Some(port) = u.port_or_known_default() else { return false };
    let Ok(mut addrs) = (host, port).to_socket_addrs() else {
        return false;
    };
    let Some(addr) = addrs.next() else { return false };
    TcpStream::connect_timeout(&addr, Duration::from_millis(300)).is_ok()
}

fn spawn_daemon_if_needed() -> Option<Child> {
    if let Some(path) = daemon_config_path() {
        if path.exists() {
            if let Ok(cfg) = read_daemon_config() {
                if daemon_reachable(&cfg) {
                    return None; // an existing daemon is running
                }
            }
            // stale config from a killed app/daemon: remove and spawn fresh
            let _ = fs::remove_file(&path);
        }
    }
    let binary = daemon_binary()?;
    let mut command = Command::new(&binary);
    command
        .arg("-addr")
        .arg("127.0.0.1:0")
        .arg("-watch-stdin");
    if cfg!(debug_assertions) {
        command.arg("-allow-origin").arg("http://127.0.0.1:1420");
    }
    command
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    match command.spawn() {
        Ok(child) => Some(child),
        Err(err) => {
            eprintln!("Quiltmesh: could not start {:?}: {err}", binary);
            None
        }
    }
}

#[tauri::command]
fn daemon_config() -> Result<DaemonConfig, String> {
    // The daemon is normally spawned in setup; retry briefly so the webview
    // can call this as soon as it loads.
    let mut last = String::new();
    for _ in 0..50 {
        match read_daemon_config() {
            Ok(cfg) => return Ok(cfg),
            Err(err) => last = err,
        }
        std::thread::sleep(Duration::from_millis(100));
    }
    Err(last)
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    let app = tauri::Builder::default()
        .manage(DaemonState::default())
        .invoke_handler(tauri::generate_handler![daemon_config])
        .setup(|app| {
            if let Some(child) = spawn_daemon_if_needed() {
                let state = app.state::<DaemonState>();
                *state.child.lock().expect("daemon state mutex") = Some(child);
            }
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("error while building Quiltmesh");

    app.run(|app_handle, event| {
        if let tauri::RunEvent::Exit = event {
            if let Some(state) = app_handle.try_state::<DaemonState>() {
                if let Ok(mut guard) = state.child.lock() {
                    if let Some(mut child) = guard.take() {
                        let _ = child.kill();
                        let _ = child.wait();
                        if let Some(path) = daemon_config_path() {
                            let _ = fs::remove_file(path);
                        }
                    }
                }
            }
        }
    });
}
