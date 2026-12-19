use serde_json::json;
use std::fs;
use std::io::Write;
use std::process::{Command, Stdio};
use std::time::{SystemTime, UNIX_EPOCH};

#[test]
fn p3_p6_sidecar_never_logs_or_persists_prompt_reply_canaries() {
    let prompt = "QM-SIDECAR-P3-PROMPT-9f2a7c";
    let reply = "QM-SIDECAR-P6-REPLY-4b8d1e";
    let stamp = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let dir = std::env::temp_dir().join(format!("qm-sidecar-privacy-{}-{stamp}", std::process::id()));
    fs::create_dir_all(&dir).unwrap();
    let bin = env!("CARGO_BIN_EXE_qm-transfer");
    let mut child = Command::new(bin)
        .current_dir(&dir)
        .env("QM_P3_CANARY_PROMPT", prompt)
        .env("QM_P6_CANARY_REPLY", reply)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn qm-transfer");
    {
        let mut stdin = child.stdin.take().unwrap();
        // Unknown fields carry canaries: serde must reject them without
        // echoing either value to stderr or the JSON event stream.
        let bad_seed = json!({
            "cmd": "seed",
            "id": 1,
            "file": "ignored",
            "tiles": [],
            "man": "ignored",
            "prompt": prompt
        });
        let bad_shutdown = json!({
            "cmd": "shutdown",
            "id": 2,
            "reply": reply
        });
        writeln!(stdin, "{bad_seed}").unwrap();
        writeln!(stdin, "{bad_shutdown}").unwrap();
        writeln!(stdin, "{}", json!({"cmd": "shutdown", "id": 3})).unwrap();
        stdin.flush().unwrap();
    }
    let out = child.wait_with_output().expect("sidecar output");
    let stdout = String::from_utf8_lossy(&out.stdout);
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert!(out.status.success(), "sidecar exit {:?} stderr={stderr}", out.status);
    assert!(stdout.contains("\"ev\":\"ready\""), "missing ready event: {stdout}");
    assert!(stderr.contains("qm-transfer: bad command"), "missing sanitized stderr: {stderr}");
    for (label, text) in [("stdout", &*stdout), ("stderr", &*stderr)] {
        assert!(!text.contains(prompt), "{label} leaked prompt canary: {text}");
        assert!(!text.contains(reply), "{label} leaked reply canary: {text}");
        assert!(!text.contains("QM-SIDECAR"), "{label} leaked canary marker: {text}");
    }
    let leftovers: Vec<_> = fs::read_dir(&dir)
        .unwrap()
        .filter_map(|e| e.ok())
        .map(|e| e.file_name().to_string_lossy().into_owned())
        .collect();
    assert!(leftovers.is_empty(), "sidecar persisted files: {leftovers:?}");
    let _ = fs::remove_dir_all(&dir);
}
