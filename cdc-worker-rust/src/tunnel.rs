// Sources whose database is only reachable through an SSH server. The helper program
// `fusion-tunnel` (folder tunnel/) keeps the SSH connection and offers the database at a port of
// this machine. It checks the key of the SSH server, and logs in again when the connection broke.
use crate::message::format2;
use crate::position::SourceError;
use crate::sources::SourceAssignment;
use crate::tls::{TlsMode, TlsSettings};
use serde::Deserialize;
use serde_json::{json, Value};
use std::io::{BufRead, BufReader, Write};
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::Duration;

const PAUSE: Duration = Duration::from_secs(2);

/// An open tunnel. It is closed when the last user of it is gone.
pub struct Tunnel {
    pub port: u16,
    helper: Arc<Mutex<Helper>>,
}

impl PartialEq for Tunnel {
    fn eq(&self, other: &Self) -> bool {
        self.port == other.port
    }
}

struct Helper {
    child: Child,
    ended: bool,
}

/// What the helper says about its start.
#[derive(Deserialize)]
struct Answer {
    port: Option<u16>,
    #[serde(default)]
    error: String,
    #[serde(default)]
    stop: bool,
}

pub fn is_wanted(source: &SourceAssignment) -> bool {
    !text(source, "tunnel_host").is_empty()
}

fn text(source: &SourceAssignment, key: &str) -> String {
    match source.ssh_config.as_ref().and_then(|c| c.get(key)) {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Number(n)) => n.to_string(),
        _ => String::new(),
    }
}

/// Opens the tunnel of a source, when it has one.
pub fn open(source: &SourceAssignment) -> Result<Option<Arc<Tunnel>>, SourceError> {
    if !is_wanted(source) {
        return Ok(None);
    }
    refuse_what_cannot_work(source)?;
    let with_key = text(source, "tunnel_auth_method") == "key";
    let given = |used: bool, key: &str| if used { text(source, key) } else { String::new() };
    let mut order = json!({
        "host": text(source, "tunnel_host").trim(),
        "port": text(source, "tunnel_port").parse::<u16>().unwrap_or(22),
        "user": text(source, "tunnel_username"),
        "password": given(!with_key, "tunnel_password"),
        "private_key": given(with_key, "tunnel_private_key"),
        "passphrase": given(with_key, "tunnel_passphrase"),
        "host_key": text(source, "tunnel_host_key"),
        "target_host": source.host,
        "target_port": source.port,
    });
    if with_key && text(source, "tunnel_private_key").trim().is_empty() {
        return Err(SourceError::Stop("the SSH tunnel needs a private key".to_string()));
    }
    let (child, port) = start(&order)?;
    let helper = Arc::new(Mutex::new(Helper { child, ended: false }));
    order["listen_port"] = json!(port);
    let (watched, id) = (helper.clone(), source.source_id.clone());
    std::thread::spawn(move || keep(&watched, &order, &id));
    log::info!("source {}: its database is reached through the SSH server {}", source.source_id, text(source, "tunnel_host"));
    Ok(Some(Arc::new(Tunnel { port, helper })))
}

fn refuse_what_cannot_work(source: &SourceAssignment) -> Result<(), SourceError> {
    let stop = |why: &str| Err(SourceError::Stop(why.to_string()));
    if !format2() {
        return stop("this source is behind an SSH tunnel, which needs a capture worker with CDC_EVENT_FORMAT=2");
    }
    let kind = source.connector_type.to_lowercase();
    match TlsSettings::new(source)?.mode {
        TlsMode::VerifyFull if kind.starts_with("mysql") || kind == "mariadb" => {
            stop("through an SSH tunnel the name in the certificate of a MySQL server cannot be checked. Choose the TLS mode verify-ca")
        }
        TlsMode::VerifyFull | TlsMode::VerifyCa if kind.starts_with("mongo") => {
            stop("through an SSH tunnel the certificate of a MongoDB server cannot be checked. Choose the TLS mode require")
        }
        _ => Ok(()),
    }
}

/// Starts the helper. The settings go to its standard input, so they are in no file and in no
/// list of processes.
fn start(order: &Value) -> Result<(Child, u16), SourceError> {
    let program = std::env::var("SSH_TUNNEL_PROGRAM").unwrap_or_else(|_| "fusion-tunnel".to_string());
    let mut child = Command::new(&program)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .map_err(|e| SourceError::Stop(format!("the program for SSH tunnels ({program}) cannot be started on this capture worker: {e}")))?;
    let mut line = String::new();
    let sent = child.stdin.as_mut().map(|to| writeln!(to, "{order}"));
    let read = child.stdout.take().map(|from| BufReader::new(from).read_line(&mut line));
    let answer = match (sent, read, serde_json::from_str::<Answer>(&line)) {
        (Some(Ok(())), Some(Ok(_)), Ok(answer)) => answer,
        _ => Answer { port: None, error: "the program for SSH tunnels ended without an answer".to_string(), stop: false },
    };
    if let Some(port) = answer.port {
        return Ok((child, port));
    }
    let _ = child.kill();
    let _ = child.wait();
    Err(if answer.stop { SourceError::Stop(answer.error) } else { SourceError::Retry(answer.error) })
}

/// Starts the helper again when it ended by itself, at the same port: readers that wait for
/// their database find it again.
fn keep(helper: &Mutex<Helper>, order: &Value, source_id: &str) {
    loop {
        std::thread::sleep(PAUSE);
        let mut now = helper.lock().unwrap();
        if now.ended {
            return;
        }
        if !matches!(now.child.try_wait(), Ok(None)) {
            match start(order) {
                Ok((child, _)) => {
                    log::warn!("source {source_id}: the SSH tunnel had ended and runs again");
                    now.child = child;
                }
                Err(e) => log::error!("source {source_id}: the SSH tunnel had ended and cannot be opened again: {e}"),
            }
        }
    }
}

impl Drop for Tunnel {
    fn drop(&mut self) {
        let mut helper = self.helper.lock().unwrap();
        helper.ended = true;
        let _ = helper.child.kill();
        let _ = helper.child.wait();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn source(kind: &str, tls: &str) -> SourceAssignment {
        serde_json::from_value(json!({
            "source_id": "s", "connector_type": kind, "host": "db", "port": 1, "database_name": "d", "username": "u", "password": "p", "bank_id": "", "tenant_id": "",
            "ssl_enabled": !tls.is_empty(), "ssl_config": {"ssl_mode": tls}, "ssh_config": {"tunnel_host": "bastion", "tunnel_port": "22"},
        }))
        .unwrap()
    }

    #[test]
    fn a_source_without_a_tunnel_needs_none() {
        let mut direct = source("mysql", "");
        direct.ssh_config = Some(json!({}));
        assert!(open(&direct).is_ok_and(|t| t.is_none()));
    }

    #[test]
    fn certificates_that_cannot_be_checked_are_refused() {
        let refused = |kind, tls| matches!(refuse_what_cannot_work(&source(kind, tls)), Err(SourceError::Stop(_)));
        // The tests run without CDC_EVENT_FORMAT=2 unless it is set outside.
        if !format2() {
            assert!(refused("postgres", ""));
            return;
        }
        assert!(refused("mysql", "verify-full") && refused("mariadb", "verify-full") && refused("mongodb", "verify-ca"));
        assert!(!refused("mysql", "verify-ca") && !refused("mongodb", "require") && !refused("postgres", "verify-full"));
    }
}
