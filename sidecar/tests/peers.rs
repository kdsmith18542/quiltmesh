use serde_json::{Value, json};
use std::io::{BufRead, BufReader, Write};
use std::process::{Command, Stdio};

#[test]
fn outboard_command_reports_no_peers() {
    let bin = env!("CARGO_BIN_EXE_qm-transfer");
    let mut child = Command::new(bin)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn qm-transfer");
    let mut stdin = child.stdin.take().unwrap();
    let mut out = BufReader::new(child.stdout.take().unwrap());
    let mut line = String::new();
    out.read_line(&mut line).unwrap();
    assert!(line.contains("\"ev\":\"ready\""), "ready line: {line}");

    let tile = format!("tile:{}", "ab".repeat(32));
    writeln!(
        stdin,
        "{}",
        json!({"cmd": "outboard", "id": 7, "tile_id": tile, "peers": []})
    )
    .unwrap();
    stdin.flush().unwrap();
    loop {
        line.clear();
        assert!(
            out.read_line(&mut line).unwrap() > 0,
            "sidecar exited early"
        );
        let v: Value = serde_json::from_str(&line).unwrap();
        if v.get("id").and_then(Value::as_u64) == Some(7) {
            assert_eq!(v.get("ev").and_then(Value::as_str), Some("error"));
            assert!(v["msg"].as_str().unwrap().contains("no peers"));
            break;
        }
    }
    writeln!(stdin, "{}", json!({"cmd": "shutdown", "id": 8})).unwrap();
    stdin.flush().unwrap();
    drop(stdin);
    assert!(child.wait().unwrap().success());
}

fn addr(i: u8) -> Value {
    let mut raw = [0u8; 32];
    raw[0] = i;
    raw[31] = i.wrapping_mul(7).wrapping_add(1);
    let key = iroh::SecretKey::from_bytes(&raw);
    serde_json::to_value(iroh::EndpointAddr::new(key.public())).unwrap()
}

#[test]
fn peers_command_caps_and_dedupes_exchange_directory() {
    let bin = env!("CARGO_BIN_EXE_qm-transfer");
    let mut child = Command::new(bin)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn qm-transfer");
    let mut stdin = child.stdin.take().unwrap();
    let mut out = BufReader::new(child.stdout.take().unwrap());
    let mut line = String::new();
    out.read_line(&mut line).unwrap();
    assert!(line.contains("\"ev\":\"ready\""), "ready line: {line}");

    let peers: Vec<Value> = (0..25u8).map(addr).collect();
    let cmd = json!({"cmd": "peers", "id": 1, "man": "man:test", "peers": peers});
    writeln!(stdin, "{cmd}").unwrap();
    stdin.flush().unwrap();

    let event: Value = loop {
        line.clear();
        assert!(
            out.read_line(&mut line).unwrap() > 0,
            "sidecar exited before peers event"
        );
        let v: Value = serde_json::from_str(&line).unwrap();
        if v.get("ev").and_then(Value::as_str) == Some("peers") {
            break v;
        }
    };
    let listed = event["peers"].as_array().unwrap();
    assert_eq!(listed.len(), 20);
    assert_eq!(listed[0], addr(5));
    assert_eq!(listed[19], addr(24));

    // Duplicate node ids do not grow the list.
    let dup = json!({"cmd": "peers", "id": 2, "man": "man:test", "peers": [addr(24), addr(24)]});
    writeln!(stdin, "{dup}").unwrap();
    stdin.flush().unwrap();
    let dup_event: Value = loop {
        line.clear();
        assert!(
            out.read_line(&mut line).unwrap() > 0,
            "sidecar exited before duplicate peers event"
        );
        let v: Value = serde_json::from_str(&line).unwrap();
        if v.get("id").and_then(Value::as_u64) == Some(2) {
            break v;
        }
    };
    assert_eq!(dup_event["peers"].as_array().unwrap().len(), 20);

    writeln!(stdin, "{}", json!({"cmd": "shutdown", "id": 3})).unwrap();
    stdin.flush().unwrap();
    drop(stdin);
    let status = child.wait().unwrap();
    assert!(status.success(), "sidecar exit: {status:?}");
}
