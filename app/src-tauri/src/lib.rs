use std::{
    fs,
    io::{Read, Write},
    net::{TcpStream, ToSocketAddrs},
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
    sync::{Mutex, TryLockError},
    time::{Duration, Instant},
};

use tauri::Manager;

mod update;

#[derive(Default, serde::Serialize, serde::Deserialize)]
struct DaemonConfig {
    #[serde(default)]
    url: String,
    #[serde(default)]
    token: String,
    /// Windows named-pipe path for the daemon API inside AppContainer modes.
    /// Empty for normal loopback TCP daemons.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pipe: String,
}

#[derive(Default)]
struct DaemonState {
    child: Mutex<Option<Child>>,
    governor: Mutex<Option<Child>>,
    stopping: std::sync::atomic::AtomicBool,
}

#[derive(serde::Deserialize)]
struct ServiceConfig {
    url: String,
}

fn governor_state_dir() -> Option<PathBuf> {
    if let Ok(dir) = std::env::var("QUILTMESH_GOVERNOR_STATE_DIR") {
        if !dir.is_empty() {
            return Some(PathBuf::from(dir));
        }
    }
    dirs::config_dir().map(|d| d.join("quiltmesh-governor"))
}

fn governor_config_path() -> Option<PathBuf> {
    governor_state_dir().map(|d| d.join("governor.json"))
}

/// The daemon's private state directory, matching `daemon_config_path`.
fn daemon_state_dir() -> Option<PathBuf> {
    if let Ok(dir) = std::env::var("QUILTMESH_STATE_DIR") {
        if !dir.is_empty() {
            return Some(PathBuf::from(dir));
        }
    }
    dirs::config_dir().map(|d| d.join("quiltmesh"))
}

fn daemon_config_path() -> Option<PathBuf> {
    daemon_state_dir().map(|d| d.join("daemon.json"))
}

/// A size-capped log file for a child's stderr. The packaged app used to send
/// child stderr to the null device, which lost the governor's own diagnostics
/// and anything the supervised daemon wrote outside its own log file. One
/// rotated copy is kept beside the live file, like the daemon's logfile
/// package. Prompt and output content never travels on these streams: stage
/// output is filtered by the daemon before it reaches stderr.
fn open_child_stderr_log(state_dir: &Path, name: &str) -> Option<fs::File> {
    open_child_stderr_log_capped(state_dir, name, 5 << 20)
}

fn open_child_stderr_log_capped(state_dir: &Path, name: &str, max_bytes: u64) -> Option<fs::File> {
    let dir = state_dir.join("logs");
    fs::create_dir_all(&dir).ok()?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&dir, fs::Permissions::from_mode(0o700));
    }
    let path = dir.join(name);
    if fs::metadata(&path).is_ok_and(|m| m.len() >= max_bytes) {
        let mut old = path.as_os_str().to_owned();
        old.push(".1");
        let _ = fs::remove_file(&old); // Windows rename does not replace
        let _ = fs::rename(&path, &old);
    }
    let file = fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(&path)
        .ok()?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&path, fs::Permissions::from_mode(0o600));
    }
    Some(file)
}

/// A child's stderr goes to `<state-dir>/logs/<name>`, beside the Go program's
/// own log file, or to the null device if that cannot be opened. A daemon
/// supervised by the governor inherits the governor's file instead, so its
/// direct stderr writes land in `governor.stderr.log` while its mirrored log
/// output stays in `daemon.log`.
fn child_stderr(state_dir: Option<&Path>, name: &str) -> Stdio {
    match state_dir.and_then(|dir| open_child_stderr_log(dir, name)) {
        Some(file) => Stdio::from(file),
        None => Stdio::null(),
    }
}

fn read_daemon_config() -> Result<DaemonConfig, String> {
    let path = daemon_config_path().ok_or_else(|| "cannot locate config directory".to_string())?;
    read_daemon_config_at(&path)
}

fn read_daemon_config_at(path: &Path) -> Result<DaemonConfig, String> {
    let raw = fs::read_to_string(path)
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
    let sidecar = dir.join(if cfg!(windows) {
        "qm-daemon.exe"
    } else {
        "qm-daemon"
    });
    if sidecar.exists() {
        return Some(sidecar);
    }
    Some(PathBuf::from(if cfg!(windows) {
        "qm-daemon.exe"
    } else {
        "qm-daemon"
    }))
}

fn daemon_reachable(cfg: &DaemonConfig) -> bool {
    if !cfg.pipe.is_empty() {
        return std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&cfg.pipe)
            .is_ok();
    }
    let Ok(u) = url::Url::parse(&cfg.url) else {
        return false;
    };
    let Some(host) = u.host_str() else {
        return false;
    };
    let Some(port) = u.port_or_known_default() else {
        return false;
    };
    let Ok(mut addrs) = (host, port).to_socket_addrs() else {
        return false;
    };
    let Some(addr) = addrs.next() else {
        return false;
    };
    TcpStream::connect_timeout(&addr, Duration::from_millis(300)).is_ok()
}

fn shared_inference_enabled() -> bool {
    cfg!(debug_assertions) || option_env!("QUILTMESH_SHARED_INFERENCE") == Some("1")
}

fn skippy_binary_name() -> &'static str {
    if cfg!(windows) {
        "skippy.exe"
    } else {
        "skippy"
    }
}

fn shared_args(
    enabled: bool,
    skippy_dir: Option<&Path>,
    skippy_gpu_dir: Option<&Path>,
) -> Vec<String> {
    if !enabled {
        return Vec::new();
    }
    let mut args = vec![
        "-shared-inference".to_string(),
        "-shared-relay".to_string(),
        "https://relay1.quiltmesh.com".to_string(),
        // Used while the first one does not answer.
        "-shared-relay".to_string(),
        "https://relay2.quiltmesh.com".to_string(),
    ];
    if let Some(dir) = skippy_dir {
        args.push("-skippy".to_string());
        args.push(dir.join(skippy_binary_name()).to_string_lossy().into_owned());
        args.push("-skippy-runtime".to_string());
        args.push(dir.join("runtime").to_string_lossy().into_owned());
        args.push("-chain-port-base".to_string());
        args.push("7300".to_string());
    }
    if let Some(dir) = skippy_gpu_dir {
        args.push("-skippy-gpu-runtime".to_string());
        args.push(dir.join("runtime").to_string_lossy().into_owned());
    }
    args
}

fn daemon_args() -> Vec<String> {
    let mut args = vec![
        "-addr".to_string(),
        "127.0.0.1:0".to_string(),
        "-watch-stdin".to_string(),
        "-tracker".to_string(),
        "https://tracker.quiltmesh.com".to_string(),
        // Donors and seeders announce to both; it is asked when the first fails.
        "-tracker".to_string(),
        "https://tracker2.quiltmesh.com".to_string(),
        // Introduces two PCs that are both behind home routers, so they can
        // connect directly. Used only while sharing or fetching from peers.
        "-relay-url".to_string(),
        "https://iroh.quiltmesh.com".to_string(),
    ];
    if cfg!(debug_assertions) {
        args.push("-allow-origin".to_string());
        args.push("http://127.0.0.1:1420".to_string());
    }
    let skippy_dir = std::env::var_os("QUILTMESH_SKIPPY_DIR")
        .filter(|v| !v.is_empty())
        .map(PathBuf::from);
    let skippy_gpu_dir = std::env::var_os("QUILTMESH_SKIPPY_GPU_DIR")
        .filter(|v| !v.is_empty())
        .map(PathBuf::from);
    args.extend(shared_args(
        shared_inference_enabled(),
        skippy_dir.as_deref(),
        skippy_gpu_dir.as_deref(),
    ));
    args
}

#[cfg(windows)]
fn hide_child_console(command: &mut Command) {
    use std::os::windows::process::CommandExt;
    const CREATE_NO_WINDOW: u32 = 0x08000000;
    command.creation_flags(CREATE_NO_WINDOW);
}

#[cfg(not(windows))]
fn hide_child_console(_command: &mut Command) {}

fn stop_child(child: &mut Child, grace: Duration) {
    // Closing stdin triggers the child's -watch-stdin shutdown path; the
    // supervisor then stops its systemd unit / daemon gracefully before we
    // fall back to SIGKILL.
    drop(child.stdin.take());
    let deadline = Instant::now() + grace;
    loop {
        match child.try_wait() {
            Ok(Some(_)) => return,
            Ok(None) => {}
            Err(_) => break,
        }
        if Instant::now() >= deadline {
            break;
        }
        std::thread::sleep(Duration::from_millis(50));
    }
    let _ = child.kill();
    let _ = child.wait();
}

/// Release bundles ship llama-server (with its libraries) under
/// `<resources>/llama/`. Point the governor and daemon at it through the
/// environment they inherit, unless the user already chose one.
fn use_bundled_llama_server(app: &tauri::App) {
    if std::env::var_os("QUILTMESH_LLAMA_SERVER").is_some_and(|v| !v.is_empty()) {
        return;
    }
    let Ok(dir) = app.path().resource_dir() else {
        return;
    };
    let exe = dir.join("llama").join(if cfg!(windows) {
        "llama-server.exe"
    } else {
        "llama-server"
    });
    if exe.is_file() {
        std::env::set_var("QUILTMESH_LLAMA_SERVER", exe);
    }
}

fn env_unset(name: &str) -> bool {
    !std::env::var_os(name).is_some_and(|v| !v.is_empty())
}

/// Linux and Windows release bundles ship the pinned Skippy install (binary
/// and CPU runtime) under `<resources>/skippy/`, and the Vulkan runtime under
/// `<resources>/skippy-vulkan/`. Point the daemon at them unless the user
/// chose directories through QUILTMESH_SKIPPY_DIR / QUILTMESH_SKIPPY_GPU_DIR.
fn use_bundled_skippy(app: &tauri::App) {
    let Ok(dir) = app.path().resource_dir() else {
        return;
    };
    let skippy = dir.join("skippy");
    if env_unset("QUILTMESH_SKIPPY_DIR")
        && skippy.join(skippy_binary_name()).is_file()
        && skippy.join("runtime").is_dir()
    {
        std::env::set_var("QUILTMESH_SKIPPY_DIR", &skippy);
    }
    let vulkan = dir.join("skippy-vulkan");
    if env_unset("QUILTMESH_SKIPPY_GPU_DIR")
        && vulkan.join(skippy_binary_name()).is_file()
        && vulkan.join("runtime").is_dir()
    {
        std::env::set_var("QUILTMESH_SKIPPY_GPU_DIR", vulkan);
    }
}

/// Reports whether the daemon that `path` describes answers. If not, the file
/// is left over from a killed app or daemon and is removed.
fn daemon_running_or_remove_config(path: &Path) -> bool {
    if read_daemon_config_at(path).is_ok_and(|cfg| daemon_reachable(&cfg)) {
        return true;
    }
    let _ = fs::remove_file(path);
    false
}

fn spawn_daemon_if_needed() -> Option<Child> {
    if daemon_config_path().is_some_and(|path| daemon_running_or_remove_config(&path)) {
        return None; // an existing daemon is running
    }
    let binary = daemon_binary()?;
    let mut command = service_command(&binary);
    command.args(daemon_args());
    command
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(child_stderr(
            daemon_state_dir().as_deref(),
            "daemon.stderr.log",
        ));
    hide_child_console(&mut command);
    match command.spawn() {
        Ok(child) => Some(child),
        Err(err) => {
            eprintln!("Quiltmesh: could not start {:?}: {err}", binary);
            None
        }
    }
}

fn governor_binary() -> Option<PathBuf> {
    if let Ok(path) = std::env::var("QUILTMESH_GOVERNOR") {
        if !path.is_empty() {
            return Some(PathBuf::from(path));
        }
    }
    let exe = std::env::current_exe().ok()?;
    let dir = exe.parent()?;
    let sidecar = dir.join(if cfg!(windows) {
        "qm-governor.exe"
    } else {
        "qm-governor"
    });
    if sidecar.exists() {
        return Some(sidecar);
    }
    Some(PathBuf::from(if cfg!(windows) {
        "qm-governor.exe"
    } else {
        "qm-governor"
    }))
}

fn service_url_reachable(raw: &str) -> bool {
    let Ok(u) = url::Url::parse(raw) else {
        return false;
    };
    let Some(host) = u.host_str() else {
        return false;
    };
    if host != "127.0.0.1" && host != "localhost" && host != "::1" {
        return false;
    }
    let Some(port) = u.port_or_known_default() else {
        return false;
    };
    let Ok(mut addrs) = (host, port).to_socket_addrs() else {
        return false;
    };
    let Some(addr) = addrs.next() else {
        return false;
    };
    TcpStream::connect_timeout(&addr, Duration::from_millis(300)).is_ok()
}

fn governor_config_reachable(path: &Path) -> bool {
    let Ok(raw) = fs::read_to_string(path) else {
        return false;
    };
    let Ok(cfg) = serde_json::from_str::<ServiceConfig>(&raw) else {
        return false;
    };
    service_url_reachable(&cfg.url)
}

/// A command without the AppImage's library path, which stops system programs
/// such as systemd-run from starting.
fn service_command(binary: &Path) -> Command {
    let mut command = Command::new(binary);
    if std::env::var_os("APPDIR").is_some() {
        command.env_remove("LD_LIBRARY_PATH");
    }
    command
}

fn spawn_governor_if_needed() -> Option<Child> {
    if let Some(path) = governor_config_path() {
        if path.exists() {
            if governor_config_reachable(&path) {
                return None; // an existing governor watchdog is running
            }
            let _ = fs::remove_file(&path);
        }
    }
    let binary = governor_binary()?;
    let mut command = service_command(&binary);
    command.arg("-addr").arg("127.0.0.1:0").arg("-watch-stdin");
    // The governor supervisor launches the daemon under the platform adapter
    // (Linux cgroup v2 + Landlock/seccomp, Windows Job Object limits, macOS
    // Seatbelt + QoS + watchdog) or reports degraded layers honestly.
    if cfg!(any(target_os = "linux", target_os = "windows", target_os = "macos")) {
        if let Some(daemon) = daemon_binary() {
            command.arg("-supervise-daemon").arg(&daemon).arg("--");
            command.args(daemon_args());
        }
    }
    // The supervised daemon and any child helper inherit this stderr file,
    // so nothing they write outside their own log files is discarded.
    command
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(child_stderr(
            governor_state_dir().as_deref(),
            "governor.stderr.log",
        ));
    hide_child_console(&mut command);
    match command.spawn() {
        Ok(child) => Some(child),
        Err(err) => {
            eprintln!("Quiltmesh: could not start {:?}: {err}", binary);
            None
        }
    }
}

fn wait_for_governor_config(timeout: Duration) {
    let Some(path) = governor_config_path() else {
        return;
    };
    let deadline = std::time::Instant::now() + timeout;
    while std::time::Instant::now() < deadline {
        if path.exists() && governor_config_reachable(&path) {
            return;
        }
        std::thread::sleep(Duration::from_millis(50));
    }
}

#[cfg(windows)]
mod pipe_bridge {
    use std::sync::{Mutex, OnceLock};
    use std::time::Duration;

    static TARGET: Mutex<Option<String>> = Mutex::new(None);
    static BRIDGE_URL: OnceLock<String> = OnceLock::new();
    static BRIDGE_INIT: Mutex<()> = Mutex::new(());

    pub fn ensure(pipe: &str) -> Result<String, String> {
        let normalized = pipe.trim().to_string();
        if !normalized.to_ascii_lowercase().starts_with(r"\\.\pipe\") {
            return Err("invalid daemon named-pipe path".to_string());
        }
        *TARGET
            .lock()
            .map_err(|_| "daemon pipe state lock failed".to_string())? = Some(normalized);
        if let Some(url) = BRIDGE_URL.get() {
            return Ok(url.clone());
        }
        let _guard = BRIDGE_INIT
            .lock()
            .map_err(|_| "daemon bridge init lock failed".to_string())?;
        if let Some(url) = BRIDGE_URL.get() {
            return Ok(url.clone());
        }
        let listener = std::net::TcpListener::bind(("127.0.0.1", 0))
            .map_err(|e| format!("cannot bind daemon loopback bridge: {e}"))?;
        let port = listener
            .local_addr()
            .map_err(|e| format!("cannot read daemon bridge address: {e}"))?
            .port();
        listener
            .set_nonblocking(true)
            .map_err(|e| format!("cannot configure daemon bridge listener: {e}"))?;
        let url = format!("http://127.0.0.1:{port}");
        let _ = BRIDGE_URL.set(url.clone());
        tauri::async_runtime::spawn(async move {
            let listener = match tokio::net::TcpListener::from_std(listener) {
                Ok(l) => l,
                Err(_) => return,
            };
            loop {
                let (mut tcp, _) = match listener.accept().await {
                    Ok(v) => v,
                    Err(_) => {
                        tokio::time::sleep(Duration::from_millis(20)).await;
                        continue;
                    }
                };
                tokio::spawn(async move {
                    let _ = tcp.set_nodelay(true);
                    let target = TARGET
                        .lock()
                        .ok()
                        .and_then(|guard| guard.clone());
                    let Some(target) = target else {
                        return;
                    };
                    let mut client = None;
                    for _ in 0..50 {
                        match tokio::net::windows::named_pipe::ClientOptions::new().open(&target) {
                            Ok(c) => {
                                client = Some(c);
                                break;
                            }
                            Err(_) => tokio::time::sleep(Duration::from_millis(20)).await,
                        }
                    }
                    let Some(mut client) = client else {
                        return;
                    };
                    let _ = tokio::io::copy_bidirectional(&mut tcp, &mut client).await;
                });
            }
        });
        Ok(url)
    }
}

#[cfg(not(windows))]
fn ensure_pipe_bridge(pipe: &str) -> Result<String, String> {
    if pipe.is_empty() {
        return Ok(String::new());
    }
    Err("daemon named-pipe transport is only supported on Windows".to_string())
}

#[cfg(windows)]
fn ensure_pipe_bridge(pipe: &str) -> Result<String, String> {
    pipe_bridge::ensure(pipe)
}

/// Starts the governor and the daemon unless they already run.
fn start_services(state: &DaemonState) {
    // Before a new governor starts a daemon that writes its own.
    if let Some(path) = daemon_config_path() {
        daemon_running_or_remove_config(&path);
    }
    let governor = spawn_governor_if_needed();
    let spawned_governor = governor.is_some();
    if let Some(child) = governor {
        *state.governor.lock().expect("governor state mutex") = Some(child);
    }
    if spawned_governor {
        wait_for_governor_config(Duration::from_secs(3));
    }
    // A freshly spawned governor supervises the daemon on Linux, Windows and
    // macOS; only spawn the daemon directly when an external governor was
    // already running without it or on an unsupported platform.
    let governor_supervises = spawned_governor
        && cfg!(any(
            target_os = "linux",
            target_os = "windows",
            target_os = "macos"
        ));
    if !governor_supervises {
        if let Some(child) = spawn_daemon_if_needed() {
            *state.child.lock().expect("daemon state mutex") = Some(child);
        }
    }
}

fn has_ended(child: &Mutex<Option<Child>>) -> bool {
    let mut child = child.lock().expect("child state mutex");
    matches!(child.as_mut().map(Child::try_wait), Some(Ok(Some(_))))
}

/// Starts the services again if one that this app started has ended. A
/// supervising governor ends together with its daemon.
fn restart_ended_services(state: &DaemonState) {
    static RESTART: Mutex<()> = Mutex::new(());
    let _one = RESTART.lock().unwrap_or_else(|err| err.into_inner());
    if state.stopping.load(std::sync::atomic::Ordering::SeqCst) {
        return;
    }
    if has_ended(&state.governor) || has_ended(&state.child) {
        start_services(state);
    }
}

// Commands that wait run off the main thread, which draws the window.
#[tauri::command(async)]
fn daemon_config(state: tauri::State<'_, DaemonState>) -> Result<DaemonConfig, String> {
    restart_ended_services(&state);
    // The daemon is normally spawned in setup by the governor supervisor;
    // allow up to 15s for config creation (slower VMs/AV scans can exceed 5s)
    // so the first webview call does not fail before the daemon is ready.
    let mut last = String::new();
    for _ in 0..150 {
        match read_daemon_config() {
            Ok(cfg) if !daemon_reachable(&cfg) => last = "daemon is not answering yet".to_string(),
            Ok(mut cfg) => {
                if cfg.pipe.is_empty() {
                    return Ok(cfg);
                }
                let url = ensure_pipe_bridge(&cfg.pipe)?;
                cfg.url = url;
                cfg.pipe.clear();
                return Ok(cfg);
            }
            Err(err) => last = err,
        }
        std::thread::sleep(Duration::from_millis(100));
    }
    Err(last)
}

fn native_token_path() -> Result<PathBuf, String> {
    if let Ok(raw) = std::env::var("QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE") {
        let trimmed = raw.trim();
        if !trimmed.is_empty() {
            return Ok(PathBuf::from(trimmed));
        }
    }
    let dir =
        governor_state_dir().ok_or_else(|| "cannot locate governor state directory".to_string())?;
    Ok(dir.join("native-approval.token"))
}

fn read_native_token(path: &Path) -> Result<String, String> {
    let meta = fs::metadata(path).map_err(|e| {
        format!(
            "native approval token unavailable ({}): {e}",
            path.display()
        )
    })?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        if meta.permissions().mode() & 0o077 != 0 {
            return Err(format!(
                "native approval token file {} is group/world accessible (want 0600)",
                path.display()
            ));
        }
    }
    let _ = meta;
    let raw = fs::read_to_string(path).map_err(|e| {
        format!(
            "could not read native approval token file {}: {e}",
            path.display()
        )
    })?;
    let token = raw.trim().to_string();
    if token.is_empty() {
        return Err(format!(
            "native approval token file {} is empty",
            path.display()
        ));
    }
    Ok(token)
}

fn json_at<'a>(value: &'a serde_json::Value, path: &[&str]) -> Option<&'a serde_json::Value> {
    let mut cur = value;
    for key in path {
        cur = cur.as_object()?.get(*key)?;
    }
    Some(cur)
}

fn json_bool_at(value: &serde_json::Value, path: &[&str]) -> Result<bool, String> {
    json_at(value, path)
        .and_then(serde_json::Value::as_bool)
        .ok_or_else(|| "invalid governor envelope".to_string())
}

fn json_number_at(value: &serde_json::Value, path: &[&str]) -> Result<f64, String> {
    json_at(value, path)
        .and_then(serde_json::Value::as_f64)
        .filter(|n| n.is_finite())
        .ok_or_else(|| "invalid governor envelope".to_string())
}

fn governor_confirmation_text(env: &serde_json::Value) -> Result<String, String> {
    if !env.is_object() {
        return Err("invalid governor envelope".to_string());
    }
    let shared = json_bool_at(env, &["sharedMode"])?;
    let net = json_bool_at(env, &["resources", "network", "enabled"])?;
    let up_pct = json_number_at(env, &["resources", "network", "upPct"])?;
    let down_pct = json_number_at(env, &["resources", "network", "downPct"])?;
    let month_bytes = json_number_at(env, &["resources", "uploadBytesMonth"])?;
    let cpu = json_bool_at(env, &["resources", "cpu", "enabled"])?;
    let cpu_pct = json_number_at(env, &["resources", "cpu", "dutyPct"])?;
    let gpu = json_bool_at(env, &["resources", "gpu", "enabled"])?;
    let gpu_pct = json_number_at(env, &["resources", "gpu", "dutyPct"])?;
    let ram_bytes = json_number_at(env, &["resources", "ram", "maxBytes"])?;
    let vram_bytes = json_number_at(env, &["resources", "gpu", "vramBytes"])?;
    let operator = json_at(env, &["operator"])
        .and_then(serde_json::Value::as_bool)
        .unwrap_or(false);
    // Donation slider (06 #60). Absent in older envelopes, where it means 0.
    let share_pct = match json_at(env, &["sharePct"]) {
        None | Some(serde_json::Value::Null) => 0.0,
        Some(_) => json_number_at(env, &["sharePct"])?,
    };
    let when = if json_bool_at(env, &["guards", "idleOnly"])? {
        "Only while you are not using this PC."
    } else {
        "Also while you are using this PC."
    };
    let disk_bytes = json_number_at(env, &["resources", "disk", "maxBytes"])?;
    let gib = 1024.0 * 1024.0 * 1024.0;
    if !shared && !net {
        return Ok("Turn off all sharing?\n\nChats run only on this PC.".to_string());
    }
    let mut parts = vec!["Use these sharing settings?".to_string()];
    if cpu || gpu {
        // Donating is for adults (06 #10).
        parts.push("Only for people aged 18 or over.".to_string());
        // The share caps both, as the governor does. A maintainer's PC has none.
        let cap = |pct: f64| if operator { pct } else { pct.min(share_pct) };
        let mut uses = Vec::new();
        if cpu {
            uses.push(format!("{:.0}% of the processor", cap(cpu_pct)));
        }
        if gpu {
            uses.push(format!(
                "{:.0}% of the graphics card and {:.1} GB of its memory",
                cap(gpu_pct),
                vram_bytes / gib
            ));
        }
        uses.push(format!("{:.1} GB of memory", ram_bytes / gib));
        uses.push(format!("{:.0} GB of disk", disk_bytes / gib));
        uses.push(format!("{down_pct:.0}% of the download speed"));
        parts.push(format!(
            "This PC helps run models for others, with up to:\n\u{2022} {}\n{when}",
            uses.join("\n\u{2022} ")
        ));
    }
    // Sharing exposes this PC's address, in either mode (06 #47).
    if net {
        // 0 is a maintainer's "no limit" and 1 PiB the highest a user can set.
        let month = if month_bytes <= 0.0 || month_bytes >= (1u64 << 50) as f64 {
            "no monthly limit".to_string()
        } else {
            format!("{:.0} GB a month", month_bytes / 1e9)
        };
        parts.push(format!(
            "Models you downloaded are shared, with up to {up_pct:.0}% of your upload speed and {month}. The people downloading them and our servers can see your IP address and which models you share."
        ));
    }
    if shared {
        parts.push("The PCs that help with a Shared chat can read it.".to_string());
    }
    parts.push("You can change this at any time.".to_string());
    Ok(parts.join("\n\n"))
}

#[cfg(target_os = "linux")]
fn run_confirm_program(program: &str, args: &[&str]) -> Result<Option<bool>, String> {
    match Command::new(program).args(args).output() {
        Ok(out) => {
            if out.status.success() {
                return Ok(Some(true));
            }
            if out.status.code() == Some(1) {
                return Ok(Some(false));
            }
            Err(format!(
                "{program} exited with status {:?}",
                out.status.code()
            ))
        }
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(err) => Err(format!("failed to run {program}: {err}")),
    }
}

#[cfg(target_os = "linux")]
fn confirm_native_dialog(summary: &str) -> Result<bool, String> {
    if let Some(v) = run_confirm_program(
        "zenity",
        &[
            "--question",
            "--title",
            "Quiltmesh",
            "--width",
            "480",
            "--ok-label",
            "Approve",
            "--cancel-label",
            "Cancel",
            "--text",
            summary,
        ],
    )? {
        return Ok(v);
    }
    if let Some(v) = run_confirm_program(
        "kdialog",
        &["--title", "Quiltmesh", "--yesno", summary],
    )? {
        return Ok(v);
    }
    if let Some(v) = run_confirm_program(
        "yad",
        &[
            "--title",
            "Quiltmesh",
            "--text",
            summary,
            "--button=Cancel:1",
            "--button=Approve:0",
        ],
    )? {
        return Ok(v);
    }
    Err("native confirmation dialog unavailable (install zenity or kdialog)".to_string())
}

#[cfg(target_os = "macos")]
fn confirm_native_dialog(summary: &str) -> Result<bool, String> {
    let script = r#"on run argv
display dialog (item 1 of argv) with title "Quiltmesh" buttons {"Cancel", "Approve"} default button "Approve" cancel button "Cancel"
end run"#;
    let out = Command::new("osascript")
        .args(["-e", script, summary])
        .output()
        .map_err(|e| format!("failed to run native confirmation dialog: {e}"))?;
    if out.status.success() {
        return Ok(String::from_utf8_lossy(&out.stdout).contains("Approve"));
    }
    let stderr = String::from_utf8_lossy(&out.stderr);
    if stderr.contains("User canceled") || stderr.contains("-128") {
        return Ok(false);
    }
    Err("native confirmation dialog failed".to_string())
}

#[cfg(target_os = "windows")]
fn confirm_native_dialog(summary: &str) -> Result<bool, String> {
    let script = "Add-Type -AssemblyName PresentationFramework; $r=[System.Windows.MessageBox]::Show($env:QUILTMESH_DIALOG_TEXT,'Quiltmesh',[System.Windows.MessageBoxButton]::YesNo,[System.Windows.MessageBoxImage]::Warning); if ($r -eq [System.Windows.MessageBoxResult]::Yes) { Write-Output 'Yes' } else { Write-Output 'No' }";
    let mut command = Command::new("powershell.exe");
    command
        .args(["-NoProfile", "-Sta", "-Command", script])
        .env("QUILTMESH_DIALOG_TEXT", summary);
    hide_child_console(&mut command);
    let out = command
        .output()
        .map_err(|e| format!("failed to run native confirmation dialog: {e}"))?;
    if !out.status.success() {
        return Err("native confirmation dialog failed".to_string());
    }
    Ok(String::from_utf8_lossy(&out.stdout)
        .trim()
        .eq_ignore_ascii_case("Yes"))
}

#[cfg(not(any(target_os = "linux", target_os = "macos", target_os = "windows")))]
fn confirm_native_dialog(_summary: &str) -> Result<bool, String> {
    Err("native confirmation dialog unavailable on this platform".to_string())
}

fn decode_chunked(mut data: &[u8]) -> Result<Vec<u8>, String> {
    let mut out = Vec::new();
    loop {
        let line_end = data
            .windows(2)
            .position(|w| w == b"\r\n")
            .ok_or_else(|| "invalid chunked response".to_string())?;
        let line = std::str::from_utf8(&data[..line_end])
            .map_err(|_| "invalid chunked response".to_string())?;
        let size_str = line.split(';').next().unwrap_or("").trim();
        let size = usize::from_str_radix(size_str, 16)
            .map_err(|_| "invalid chunked response".to_string())?;
        data = &data[line_end + 2..];
        if size == 0 {
            break;
        }
        if data.len() < size + 2 {
            return Err("invalid chunked response".to_string());
        }
        out.extend_from_slice(&data[..size]);
        data = &data[size + 2..];
    }
    Ok(out)
}

fn connect_daemon_pipe(path: &str, timeout: Duration) -> Result<std::fs::File, String> {
    let deadline = Instant::now() + timeout;
    loop {
        match std::fs::OpenOptions::new().read(true).write(true).open(path) {
            Ok(f) => return Ok(f),
            Err(err) => {
                if Instant::now() >= deadline {
                    return Err(format!("cannot open daemon pipe {path}: {err}"));
                }
                std::thread::sleep(Duration::from_millis(25));
            }
        }
    }
}

fn parse_daemon_http_response(raw: &[u8]) -> Result<serde_json::Value, String> {
    if raw.is_empty() {
        return Err("empty daemon response".to_string());
    }
    let split = raw
        .windows(4)
        .position(|w| w == b"\r\n\r\n")
        .ok_or_else(|| "invalid daemon response".to_string())?;
    let head = String::from_utf8_lossy(&raw[..split]).to_string();
    let status_line = head.lines().next().unwrap_or("");
    let status = status_line
        .split_whitespace()
        .nth(1)
        .and_then(|s| s.parse::<u16>().ok())
        .ok_or_else(|| "invalid daemon response status".to_string())?;
    let raw_body = &raw[split + 4..];
    let body_bytes = if head
        .to_ascii_lowercase()
        .contains("transfer-encoding: chunked")
    {
        decode_chunked(raw_body)?
    } else {
        raw_body.to_vec()
    };
    if (200..300).contains(&status) {
        serde_json::from_slice(&body_bytes)
            .map_err(|e| format!("invalid native approval response: {e}"))
    } else {
        let msg = serde_json::from_slice::<serde_json::Value>(&body_bytes)
            .ok()
            .and_then(|v| v.get("error").and_then(|e| e.as_str()).map(str::to_string))
            .unwrap_or_else(|| format!("HTTP {status}"));
        Err(format!("native approval failed: {msg}"))
    }
}

fn put_governor_native(
    cfg: &DaemonConfig,
    native_token: &str,
    envelope: &serde_json::Value,
) -> Result<serde_json::Value, String> {
    let body = serde_json::to_string(envelope).map_err(|e| format!("encode envelope: {e}"))?;
    let mut raw = Vec::new();
    if !cfg.pipe.is_empty() {
        let mut stream = connect_daemon_pipe(&cfg.pipe, Duration::from_secs(5))?;
        let request = format!(
            "PUT /api/governor/native HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer {}\r\nX-QM-Native-Approval: {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
            cfg.token,
            native_token,
            body.len(),
            body
        );
        stream
            .write_all(request.as_bytes())
            .map_err(|e| format!("failed to send native approval: {e}"))?;
        let _ = stream.flush();
        stream
            .read_to_end(&mut raw)
            .map_err(|e| format!("failed to read native approval response: {e}"))?;
        return parse_daemon_http_response(&raw);
    }
    let url = url::Url::parse(&cfg.url).map_err(|_| "invalid daemon URL".to_string())?;
    if url.scheme() != "http" {
        return Err("daemon URL must use loopback http".to_string());
    }
    let host = url
        .host_str()
        .ok_or_else(|| "invalid daemon URL".to_string())?;
    if host != "127.0.0.1" && host != "localhost" {
        return Err("daemon URL must be loopback".to_string());
    }
    let port = url
        .port_or_known_default()
        .ok_or_else(|| "invalid daemon URL port".to_string())?;
    let mut addrs = (host, port)
        .to_socket_addrs()
        .map_err(|e| format!("cannot resolve daemon address: {e}"))?;
    let addr = addrs
        .next()
        .ok_or_else(|| "cannot resolve daemon address".to_string())?;
    let mut stream = TcpStream::connect_timeout(&addr, Duration::from_secs(5))
        .map_err(|e| format!("cannot reach daemon: {e}"))?;
    let _ = stream.set_read_timeout(Some(Duration::from_secs(10)));
    let _ = stream.set_write_timeout(Some(Duration::from_secs(10)));
    let base = url.path().trim_end_matches('/');
    let path = format!("{base}/api/governor/native");
    let host_header = format!("{host}:{port}");
    let request = format!(
        "PUT {path} HTTP/1.1\r\nHost: {host_header}\r\nAuthorization: Bearer {}\r\nX-QM-Native-Approval: {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
        cfg.token,
        native_token,
        body.len(),
        body
    );
    stream
        .write_all(request.as_bytes())
        .map_err(|e| format!("failed to send native approval: {e}"))?;
    let _ = stream.flush();
    stream
        .read_to_end(&mut raw)
        .map_err(|e| format!("failed to read native approval response: {e}"))?;
    parse_daemon_http_response(&raw)
}

/// Asks the daemon to refresh the signed model catalogue when the user runs
/// an update check. Failures are ignored and never affect the update check;
/// no user, model or prompt information is sent (the daemon does its own GET
/// of the fixed project catalogue URL when keys are pinned).
pub(crate) fn refresh_catalogue_in_background() {
    let Ok(cfg) = read_daemon_config() else {
        return;
    };
    std::thread::spawn(move || {
        let _ = post_catalogue_refresh(&cfg);
    });
}

fn post_catalogue_refresh(cfg: &DaemonConfig) -> Result<serde_json::Value, String> {
    let mut raw = Vec::new();
    if !cfg.pipe.is_empty() {
        let mut stream = connect_daemon_pipe(&cfg.pipe, Duration::from_secs(5))?;
        let request = format!(
            "POST /api/catalog/refresh HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer {}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
            cfg.token
        );
        stream
            .write_all(request.as_bytes())
            .map_err(|e| format!("failed to send catalogue refresh: {e}"))?;
        let _ = stream.flush();
        stream
            .read_to_end(&mut raw)
            .map_err(|e| format!("failed to read catalogue refresh response: {e}"))?;
        return parse_daemon_http_response(&raw);
    }
    let url = url::Url::parse(&cfg.url).map_err(|_| "invalid daemon URL".to_string())?;
    if url.scheme() != "http" {
        return Err("daemon URL must use loopback http".to_string());
    }
    let host = url
        .host_str()
        .ok_or_else(|| "invalid daemon URL".to_string())?;
    if host != "127.0.0.1" && host != "localhost" {
        return Err("daemon URL must be loopback".to_string());
    }
    let port = url
        .port_or_known_default()
        .ok_or_else(|| "invalid daemon URL port".to_string())?;
    let mut addrs = (host, port)
        .to_socket_addrs()
        .map_err(|e| format!("cannot resolve daemon address: {e}"))?;
    let addr = addrs
        .next()
        .ok_or_else(|| "cannot resolve daemon address".to_string())?;
    let mut stream = TcpStream::connect_timeout(&addr, Duration::from_secs(5))
        .map_err(|e| format!("cannot reach daemon: {e}"))?;
    let _ = stream.set_read_timeout(Some(Duration::from_secs(30)));
    let _ = stream.set_write_timeout(Some(Duration::from_secs(10)));
    let base = url.path().trim_end_matches('/');
    let path = format!("{base}/api/catalog/refresh");
    let host_header = format!("{host}:{port}");
    let request = format!(
        "POST {path} HTTP/1.1\r\nHost: {host_header}\r\nAuthorization: Bearer {}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
        cfg.token
    );
    stream
        .write_all(request.as_bytes())
        .map_err(|e| format!("failed to send catalogue refresh: {e}"))?;
    let _ = stream.flush();
    stream
        .read_to_end(&mut raw)
        .map_err(|e| format!("failed to read catalogue refresh response: {e}"))?;
    parse_daemon_http_response(&raw)
}

fn approve_governor_envelope_impl<F, P>(
    envelope: &serde_json::Value,
    cfg: &DaemonConfig,
    native_token: &str,
    confirm: F,
    prepare: P,
) -> Result<serde_json::Value, String>
where
    F: FnOnce(&str) -> Result<bool, String>,
    P: FnOnce() -> Result<(), String>,
{
    let summary = governor_confirmation_text(envelope)?;
    if !confirm(&summary)? {
        return Err("native approval cancelled".to_string());
    }
    prepare()?;
    put_governor_native(cfg, native_token, envelope)
}

/// On Windows 10 a chain stage's Skippy runtime needs the daemon package SID
/// allowed on the object namespace for path canonicalization. Check with an
/// unelevated helper, and only if that fails ask for elevation once (UAC).
#[cfg(windows)]
fn prepare_stage_objects(envelope: &serde_json::Value) -> Result<(), String> {
    if envelope.get("sharedMode").and_then(serde_json::Value::as_bool) != Some(true) {
        return Ok(());
    }
    let helper = governor_binary().ok_or_else(|| "cannot locate qm-governor".to_string())?;
    let mut check = service_command(&helper);
    check.arg("prepare-stage-objects");
    hide_child_console(&mut check);
    if check
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status()
        .is_ok_and(|status| status.success())
    {
        return Ok(());
    }
    let script = "$p = Start-Process -FilePath $env:QM_PREPARE_HELPER -ArgumentList 'prepare-stage-objects' -Verb RunAs -Wait -PassThru -WindowStyle Hidden; exit $p.ExitCode";
    let mut elevate = service_command(Path::new("powershell.exe"));
    elevate.args(["-NoProfile", "-NonInteractive", "-Command", script]);
    elevate.env("QM_PREPARE_HELPER", &helper);
    hide_child_console(&mut elevate);
    let status = elevate
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status()
        .map_err(|e| format!("cannot prepare the chain sandbox: {e}"))?;
    if status.success() {
        Ok(())
    } else {
        Err("Shared mode needs one-time permission to prepare the Windows 10 chain sandbox".to_string())
    }
}

#[cfg(not(windows))]
fn prepare_stage_objects(_envelope: &serde_json::Value) -> Result<(), String> {
    Ok(())
}

/// Native-governor approval command. The webview cannot read the 0600 token
/// file directly; this command shows an OS-native confirmation dialog and
/// calls the daemon's native approval endpoint only after the user approves.
#[tauri::command(async)]
fn approve_governor_envelope(envelope: serde_json::Value) -> Result<serde_json::Value, String> {
    static OPEN: Mutex<()> = Mutex::new(());
    let _open = match OPEN.try_lock() {
        Ok(guard) => guard,
        Err(TryLockError::Poisoned(err)) => err.into_inner(),
        Err(TryLockError::WouldBlock) => {
            return Err("another approval request is already open".to_string())
        }
    };
    let cfg = read_daemon_config()?;
    let token_path = native_token_path()?;
    let native_token = read_native_token(&token_path)?;
    approve_governor_envelope_impl(&envelope, &cfg, &native_token, confirm_native_dialog, || {
        prepare_stage_objects(&envelope)
    })
}

/// With NVIDIA's driver, WebKitGTK's DMA-BUF renderer crashes while the window
/// closes, and the desktop reports a system error. The other renderer does not.
/// A value the user has set wins.
#[cfg(target_os = "linux")]
fn avoid_nvidia_webkit_crash() {
    const SETTING: &str = "WEBKIT_DISABLE_DMABUF_RENDERER";
    if std::env::var_os(SETTING).is_none()
        && std::path::Path::new("/proc/driver/nvidia/version").exists()
    {
        std::env::set_var(SETTING, "1");
    }
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    // Before anything starts a thread that could read the environment.
    #[cfg(target_os = "linux")]
    avoid_nvidia_webkit_crash();
    let app = tauri::Builder::default()
        .manage(DaemonState::default())
        .invoke_handler(tauri::generate_handler![
            daemon_config,
            approve_governor_envelope,
            update::update_supported,
            update::update_check,
            update::update_install
        ])
        .plugin(tauri_plugin_updater::Builder::new().build())
        .setup(|app| {
            use_bundled_llama_server(app);
            use_bundled_skippy(app);
            start_services(&app.state::<DaemonState>());
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("error while building Quiltmesh");

    app.run(|app_handle, event| {
        if let tauri::RunEvent::Exit = event {
            stop_services(app_handle);
            update::reopen_appimage();
        }
    });
}

/// Stops the services this app started, for good: a window that is still open
/// must not start them again while the app is being replaced or closed.
pub(crate) fn stop_services(app_handle: &tauri::AppHandle) {
    let Some(state) = app_handle.try_state::<DaemonState>() else {
        return;
    };
    state.stopping.store(true, std::sync::atomic::Ordering::SeqCst);
    if let Ok(mut guard) = state.child.lock() {
        if let Some(mut child) = guard.take() {
            stop_child(&mut child, Duration::from_secs(3));
            if let Some(path) = daemon_config_path() {
                let _ = fs::remove_file(path);
            }
        }
    }
    if let Ok(mut guard) = state.governor.lock() {
        if let Some(mut child) = guard.take() {
            stop_child(&mut child, Duration::from_secs(6));
            if let Some(path) = governor_config_path() {
                let _ = fs::remove_file(path);
            }
        }
    };
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};
    use std::net::TcpListener;
    use std::thread;

    fn sample_envelope() -> Value {
        json!({
            "v": 0,
            "sharedMode": true,
            "resources": {
                "cpu": {"enabled": false, "dutyPct": 10, "windowMs": 10000, "burstMs": 250},
                "gpu": {"enabled": false, "dutyPct": 10, "windowMs": 10000, "burstMs": 250, "vramBytes": 1073741824u64},
                "ram": {"enabled": false, "maxBytes": 2147483648u64},
                "disk": {"enabled": false, "maxBytes": 53687091200u64, "maxFreePct": 10},
                "network": {"enabled": true, "upPct": 10, "downPct": 10, "upKbpsOverride": null, "downKbpsOverride": null},
                "uploadBytesMonth": 53687091200u64
            },
            "guards": {"idleOnly": true, "idleThresholdSec": 300, "pauseOnBattery": true, "pauseOnMetered": true, "foregroundEvict": true},
            "leaseMs": 2000
        })
    }

    fn read_request(stream: &mut TcpStream) -> String {
        stream
            .set_read_timeout(Some(Duration::from_secs(2)))
            .unwrap();
        let mut buf = Vec::new();
        let mut tmp = [0u8; 4096];
        loop {
            let n = match stream.read(&mut tmp) {
                Ok(0) => break,
                Ok(n) => n,
                Err(_) => break,
            };
            buf.extend_from_slice(&tmp[..n]);
            if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
                let head = String::from_utf8_lossy(&buf[..pos]).to_ascii_lowercase();
                let content_length = head
                    .lines()
                    .find_map(|l| l.strip_prefix("content-length:"))
                    .and_then(|v| v.trim().parse::<usize>().ok())
                    .unwrap_or(0);
                if buf.len() >= pos + 4 + content_length {
                    break;
                }
            }
        }
        String::from_utf8_lossy(&buf).to_string()
    }

    #[test]
    fn summary_contains_expected_fields_and_rejects_malformed() {
        let summary = governor_confirmation_text(&sample_envelope()).unwrap();
        assert!(summary.contains("shared, with up to 10% of your upload speed and 54 GB a month."));
        let mut unlimited = sample_envelope();
        unlimited["resources"]["uploadBytesMonth"] = json!(1u64 << 50);
        assert!(governor_confirmation_text(&unlimited).unwrap().contains("upload speed and no monthly limit."));
        assert!(summary.contains("see your IP address"));
        assert!(summary.contains("The PCs that help with a Shared chat can read it."));
        assert!(!summary.contains("helps run models"));
        assert!(!summary.contains("aged 18"));
        let mut shared = sample_envelope();
        shared["resources"]["network"]["enabled"] = json!(false);
        shared["resources"]["cpu"] = json!({"enabled": true, "dutyPct": 50});
        // An envelope without a share shows 0%.
        let summary = governor_confirmation_text(&shared).unwrap();
        assert!(summary.contains("0% of the processor"));
        assert!(summary.contains("aged 18 or over"));
        assert!(!summary.contains("IP address"));
        assert!(!summary.contains("graphics card"));
        shared["resources"]["gpu"]["enabled"] = json!(true);
        shared["resources"]["gpu"]["dutyPct"] = json!(50);
        shared["sharePct"] = json!(25);
        let summary = governor_confirmation_text(&shared).unwrap();
        assert!(summary.contains("25% of the processor"));
        assert!(summary.contains("25% of the graphics card and 1.0 GB of its memory"));
        assert!(summary.contains("2.0 GB of memory"));
        assert!(summary.contains("50 GB of disk"));
        assert!(summary.contains("10% of the download speed"));
        assert!(summary.contains("Only while you are not using this PC."));
        shared["guards"]["idleOnly"] = json!(false);
        let summary = governor_confirmation_text(&shared).unwrap();
        assert!(summary.contains("Also while you are using this PC."));
        shared["sharePct"] = json!("lots");
        assert!(governor_confirmation_text(&shared).is_err());
        shared["sharePct"] = json!(25);
        shared["operator"] = json!(true);
        let summary = governor_confirmation_text(&shared).unwrap();
        assert!(summary.contains("50% of the processor"));
        let mut off = sample_envelope();
        off["sharedMode"] = json!(false);
        off["resources"]["network"]["enabled"] = json!(false);
        assert!(governor_confirmation_text(&off).unwrap().starts_with("Turn off all sharing?"));
        assert!(governor_confirmation_text(&json!({"sharedMode": true})).is_err());
        assert!(governor_confirmation_text(&json!([])).is_err());
    }

    #[test]
    fn approval_calls_native_endpoint_with_token_and_returns_updated_envelope() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let response_body = r#"{"v":0,"sharedMode":true,"approved":true}"#.to_string();
        let handle = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let req = read_request(&mut stream);
            let response = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                response_body.len(),
                response_body
            );
            stream.write_all(response.as_bytes()).unwrap();
            stream.flush().unwrap();
            req
        });
        let cfg = DaemonConfig {
            url: format!("http://127.0.0.1:{}", addr.port()),
            token: "local-secret".to_string(),
            ..Default::default()
        };
        let env = sample_envelope();
        let mut shown = String::new();
        let mut prepared = false;
        let out = approve_governor_envelope_impl(
            &env,
            &cfg,
            "native-secret",
            |text| {
                shown = text.to_string();
                Ok(true)
            },
            || {
                prepared = true;
                Ok(())
            },
        )
        .unwrap();
        assert!(prepared);
        assert_eq!(out["approved"], true);
        assert!(shown.contains("Use these sharing settings?"));
        let req = handle.join().unwrap();
        assert!(req.starts_with("PUT /api/governor/native HTTP/1.1\r\n"));
        assert!(req.contains("Authorization: Bearer local-secret\r\n"));
        assert!(req.contains("X-QM-Native-Approval: native-secret\r\n"));
        assert!(req.contains("Content-Type: application/json\r\n"));
        let body = req.split("\r\n\r\n").nth(1).unwrap();
        let sent: Value = serde_json::from_str(body).unwrap();
        assert_eq!(sent, env);
    }

    #[test]
    fn catalogue_refresh_posts_to_daemon_with_token_and_no_body() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let handle = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let req = read_request(&mut stream);
            let body = r#"{"updated":true,"serial":2,"entries":13}"#;
            let response = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                body.len(),
                body
            );
            stream.write_all(response.as_bytes()).unwrap();
            stream.flush().unwrap();
            req
        });
        let cfg = DaemonConfig {
            url: format!("http://127.0.0.1:{}", addr.port()),
            token: "local-secret".to_string(),
            ..Default::default()
        };
        let out = post_catalogue_refresh(&cfg).unwrap();
        assert_eq!(out["updated"], true);
        assert_eq!(out["serial"], 2);
        let req = handle.join().unwrap();
        assert!(req.starts_with("POST /api/catalog/refresh HTTP/1.1\r\n"));
        assert!(req.contains("Authorization: Bearer local-secret\r\n"));
        assert!(req.contains("Content-Length: 0\r\n"));
        assert_eq!(req.split("\r\n\r\n").nth(1).unwrap(), "");
    }

    #[test]
    fn cancellation_makes_no_request() {
        let cfg = DaemonConfig {
            // Closed port: if cancellation were ignored this would fail with a
            // connection error instead of the cancellation error.
            url: "http://127.0.0.1:1".to_string(),
            token: "local-secret".to_string(),
            ..Default::default()
        };
        let err = approve_governor_envelope_impl(
            &sample_envelope(),
            &cfg,
            "native-secret",
            |_| Ok(false),
            || Ok(()),
        )
        .unwrap_err();
        assert!(err.contains("cancelled"));
        let err = approve_governor_envelope_impl(
            &sample_envelope(),
            &cfg,
            "native-secret",
            |_| Err("dialog unavailable".to_string()),
            || Ok(()),
        )
        .unwrap_err();
        assert!(err.contains("dialog unavailable"));
    }

    #[test]
    fn daemon_args_include_loopback_api_and_production_tracker() {
        let args = daemon_args();
        let has_pair = |flag: &str, value: &str| {
            args.windows(2)
                .any(|pair| pair[0] == flag && pair[1] == value)
        };
        assert!(has_pair("-addr", "127.0.0.1:0"));
        assert!(has_pair("-tracker", "https://tracker.quiltmesh.com"));
        assert!(has_pair("-tracker", "https://tracker2.quiltmesh.com"));
        assert!(has_pair("-relay-url", "https://iroh.quiltmesh.com"));
        assert!(args.iter().any(|arg| arg == "-watch-stdin"));
    }

    #[test]
    fn shared_args_are_empty_when_disabled() {
        assert!(shared_args(false, None, None).is_empty());
        assert!(shared_args(
            false,
            Some(Path::new("/opt/quiltmesh/skippy")),
            Some(Path::new("/opt/quiltmesh/skippy-vulkan"))
        )
        .is_empty());
    }

    #[test]
    fn shared_args_add_relay_without_skippy() {
        let args = shared_args(true, None, None);
        let has_pair = |flag: &str, value: &str| {
            args.windows(2)
                .any(|pair| pair[0] == flag && pair[1] == value)
        };
        assert!(args.iter().any(|arg| arg == "-shared-inference"));
        assert!(has_pair("-shared-relay", "https://relay1.quiltmesh.com"));
        assert!(has_pair("-shared-relay", "https://relay2.quiltmesh.com"));
        assert!(!args.iter().any(|arg| arg == "-skippy"));
        assert!(!args.iter().any(|arg| arg == "-skippy-runtime"));
    }

    #[test]
    fn shared_args_add_bundled_skippy_paths() {
        let dir = Path::new("/opt/quiltmesh/skippy");
        let args = shared_args(true, Some(dir), None);
        let has_pair = |flag: &str, value: &str| {
            args.windows(2)
                .any(|pair| pair[0] == flag && pair[1] == value)
        };
        assert!(args.iter().any(|arg| arg == "-shared-inference"));
        assert!(has_pair("-shared-relay", "https://relay1.quiltmesh.com"));
        assert!(has_pair(
            "-skippy",
            &dir.join(skippy_binary_name()).to_string_lossy()
        ));
        assert!(has_pair(
            "-skippy-runtime",
            &dir.join("runtime").to_string_lossy()
        ));
        assert!(has_pair("-chain-port-base", "7300"));
        assert!(!args.iter().any(|arg| arg == "-skippy-gpu-runtime"));
    }

    #[test]
    fn shared_args_add_bundled_gpu_runtime() {
        let dir = Path::new("/opt/quiltmesh/skippy");
        let gpu = Path::new("/opt/quiltmesh/skippy-vulkan");
        let args = shared_args(true, Some(dir), Some(gpu));
        assert!(args.windows(2).any(|pair| {
            pair[0] == "-skippy" && pair[1] == dir.join(skippy_binary_name()).to_string_lossy()
        }));
        assert!(args.windows(2).any(|pair| {
            pair[0] == "-skippy-runtime" && pair[1] == dir.join("runtime").to_string_lossy()
        }));
        assert!(args.windows(2).any(|pair| {
            pair[0] == "-skippy-gpu-runtime"
                && pair[1] == gpu.join("runtime").to_string_lossy()
        }));
    }

    #[test]
    fn governor_config_reachability_checks_loopback_listener() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let path = std::env::temp_dir().join(format!(
            "qm-governor-config-test-{}-{}.json",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let cfg = format!(
            "{{\"url\":\"http://127.0.0.1:{}\",\"token\":\"secret\"}}",
            port
        );
        fs::write(&path, cfg).unwrap();
        assert!(governor_config_reachable(&path));
        assert!(!service_url_reachable("http://example.com:80"));
        assert!(!service_url_reachable("ftp://127.0.0.1:1"));
        let _ = fs::remove_file(&path);
        assert!(!governor_config_reachable(&path));
    }

    #[cfg(unix)]
    #[test]
    fn only_a_child_that_exited_has_ended() {
        let child = Mutex::new(None);
        assert!(!has_ended(&child));
        *child.lock().unwrap() = Some(Command::new("sleep").arg("30").spawn().unwrap());
        assert!(!has_ended(&child));
        child.lock().unwrap().as_mut().unwrap().kill().unwrap();
        let deadline = Instant::now() + Duration::from_secs(5);
        while !has_ended(&child) {
            assert!(Instant::now() < deadline);
            std::thread::sleep(Duration::from_millis(10));
        }
    }

    #[test]
    fn leftover_daemon_config_is_removed_and_a_live_one_kept() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        let path = std::env::temp_dir().join(format!("qm-daemon-config-test-{}.json", std::process::id()));
        fs::write(&path, json!({"url": url, "token": "t"}).to_string()).unwrap();
        assert!(daemon_running_or_remove_config(&path));
        assert!(path.exists());
        let addr = listener.local_addr().unwrap();
        drop(listener);
        // A process another test is starting holds a copy until it execs.
        let deadline = Instant::now() + Duration::from_secs(5);
        while TcpStream::connect(addr).is_ok() {
            assert!(Instant::now() < deadline);
            std::thread::sleep(Duration::from_millis(5));
        }
        assert!(!daemon_running_or_remove_config(&path));
        assert!(!path.exists());
        assert!(!daemon_running_or_remove_config(&path));
    }

    #[test]
    fn daemon_config_accepts_optional_pipe_and_omits_it_when_empty() {
        let with_pipe: DaemonConfig = serde_json::from_str(
            r#"{"url":"","token":"tok","pipe":"\\\\.\\pipe\\quiltmesh-daemon-abc"}"#,
        )
        .unwrap();
        assert_eq!(with_pipe.token, "tok");
        assert!(with_pipe.pipe.ends_with("quiltmesh-daemon-abc"));
        let old: DaemonConfig = serde_json::from_str(r#"{"url":"http://127.0.0.1:1","token":"t"}"#).unwrap();
        assert!(old.pipe.is_empty());
        let serialized = serde_json::to_string(&old).unwrap();
        assert!(!serialized.contains("pipe"));
    }

    #[cfg(unix)]
    #[test]
    fn native_token_file_permissions_are_enforced() {
        use std::os::unix::fs::PermissionsExt;
        let path = std::env::temp_dir().join(format!(
            "qm-native-token-test-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        fs::write(&path, "secret-token\n").unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(read_native_token(&path).unwrap(), "secret-token");
        fs::set_permissions(&path, fs::Permissions::from_mode(0o644)).unwrap();
        assert!(read_native_token(&path).is_err());
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        fs::write(&path, "\n").unwrap();
        assert!(read_native_token(&path).is_err());
        let _ = fs::remove_file(&path);
    }
    #[cfg(windows)]
    fn spawn_http_pipe_server(
        pipe: String,
        body: &'static str,
    ) -> (
        std::sync::mpsc::Receiver<()>,
        std::thread::JoinHandle<String>,
    ) {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        let (ready_tx, ready_rx) = std::sync::mpsc::channel();
        let handle = std::thread::spawn(move || {
            let rt = tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
                .unwrap();
            rt.block_on(async move {
                let mut server = tokio::net::windows::named_pipe::ServerOptions::new()
                    .first_pipe_instance(true)
                    .create(&pipe)
                    .unwrap();
                ready_tx.send(()).unwrap();
                server.connect().await.unwrap();
                let mut data = Vec::new();
                let mut buf = [0u8; 4096];
                loop {
                    let n = server.read(&mut buf).await.unwrap_or(0);
                    if n == 0 {
                        break;
                    }
                    data.extend_from_slice(&buf[..n]);
                    let text = String::from_utf8_lossy(&data);
                    if let Some(pos) = text.find("\r\n\r\n") {
                        let head = text[..pos].to_ascii_lowercase();
                        let len = head
                            .lines()
                            .find_map(|l| l.strip_prefix("content-length:"))
                            .and_then(|v| v.trim().parse::<usize>().ok())
                            .unwrap_or(0);
                        if data.len() >= pos + 4 + len {
                            break;
                        }
                    }
                }
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    body.len(),
                    body
                );
                let _ = server.write_all(resp.as_bytes()).await;
                let _ = server.flush().await;
                String::from_utf8_lossy(&data).to_string()
            })
        });
        (ready_rx, handle)
    }

    #[cfg(windows)]
    #[test]
    fn pipe_native_approval_roundtrip() {
        let pipe = format!(
            r"\\.\pipe\qm-native-test-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        );
        let body = r#"{"v":0,"sharedMode":true}"#;
        let (ready, server) = spawn_http_pipe_server(pipe.clone(), body);
        ready
            .recv_timeout(Duration::from_secs(5))
            .expect("pipe server ready");
        let cfg = DaemonConfig {
            pipe,
            token: "local-secret".to_string(),
            ..Default::default()
        };
        let out = put_governor_native(&cfg, "native-secret", &serde_json::json!({"v":0})).unwrap();
        assert_eq!(out["sharedMode"], true);
        let req = server.join().unwrap();
        assert!(req.starts_with("PUT /api/governor/native HTTP/1.1\r\n"));
        assert!(req.contains("Host: 127.0.0.1\r\n"));
        assert!(req.contains("Authorization: Bearer local-secret\r\n"));
        assert!(req.contains("X-QM-Native-Approval: native-secret\r\n"));
    }

    #[cfg(windows)]
    #[test]
    fn pipe_bridge_forwards_loopback_tcp_to_named_pipe() {
        use std::io::{Read as _, Write as _};
        let pipe = format!(
            r"\\.\pipe\qm-bridge-test-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        );
        let body = "ok";
        let (ready, server) = spawn_http_pipe_server(pipe.clone(), body);
        ready
            .recv_timeout(Duration::from_secs(5))
            .expect("pipe server ready");
        let url = pipe_bridge::ensure(&pipe).unwrap();
        let u = url::Url::parse(&url).unwrap();
        let addr = (u.host_str().unwrap(), u.port().unwrap());
        let mut tcp = TcpStream::connect(addr).unwrap();
        tcp.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        tcp.set_write_timeout(Some(Duration::from_secs(5))).unwrap();
        tcp.write_all(b"GET /api/health HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n")
            .unwrap();
        let mut raw = Vec::new();
        tcp.read_to_end(&mut raw).unwrap();
        let text = String::from_utf8_lossy(&raw);
        assert!(text.starts_with("HTTP/1.1 200 OK"), "response={text}");
        assert!(text.ends_with("ok"), "response={text}");
        let req = server.join().unwrap();
        assert!(req.starts_with("GET /api/health HTTP/1.1\r\n"), "request={req}");
    }

    #[test]
    fn child_stderr_log_is_private_appends_and_rotates() {
        let root = std::env::temp_dir().join(format!(
            "qm-child-stderr-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let live = root.join("logs").join("governor.stderr.log");
        let rotated = root.join("logs").join("governor.stderr.log.1");
        // A tiny cap makes the rotation observable.
        let mut f = open_child_stderr_log_capped(&root, "governor.stderr.log", 4).unwrap();
        f.write_all(b"0123456789").unwrap();
        drop(f);
        drop(open_child_stderr_log_capped(
            &root,
            "governor.stderr.log",
            4,
        ));
        assert_eq!(fs::read_to_string(&rotated).unwrap(), "0123456789");
        assert_eq!(fs::read_to_string(&live).unwrap(), "");
        // Later opens append: earlier bytes stay.
        let mut f = open_child_stderr_log_capped(&root, "governor.stderr.log", 4096).unwrap();
        f.write_all(b"first\n").unwrap();
        drop(f);
        let mut f = open_child_stderr_log_capped(&root, "governor.stderr.log", 4096).unwrap();
        f.write_all(b"second\n").unwrap();
        drop(f);
        assert_eq!(fs::read_to_string(&live).unwrap(), "first\nsecond\n");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            assert_eq!(fs::metadata(&live).unwrap().permissions().mode() & 0o777, 0o600);
            assert_eq!(
                fs::metadata(root.join("logs")).unwrap().permissions().mode() & 0o777,
                0o700
            );
        }
        let _ = fs::remove_dir_all(&root);
    }

}
