use std::io::{Read, Write};
use std::net::TcpStream;
use std::path::Path;
use std::sync::Mutex;
use std::time::Duration;

use serde::Serialize;
use tauri::{AppHandle, Emitter, Manager, State};
use tauri_plugin_shell::process::CommandEvent;
use tauri_plugin_shell::ShellExt;

pub const ADMIN_ADDR: &str = "127.0.0.1:3456";

pub struct SidecarState {
    pub token: String,
    pub child: Mutex<Option<tauri_plugin_shell::process::CommandChild>>,
    pub epoch: Mutex<u64>,
}

impl Default for SidecarState {
    fn default() -> Self {
        use rand::RngCore;
        let mut b = [0u8; 16];
        rand::thread_rng().fill_bytes(&mut b);
        Self {
            token: b.iter().map(|x| format!("{x:02x}")).collect(),
            child: Mutex::new(None),
            epoch: Mutex::new(0),
        }
    }
}

#[derive(Clone, Serialize)]
struct LogPayload {
    stream: &'static str,
    line: String,
}

#[tauri::command]
pub fn get_admin_token(state: State<SidecarState>) -> String {
    state.token.clone()
}

pub fn spawn(app: &AppHandle, cfg_path: &Path) -> Result<(), String> {
    let state = app.state::<SidecarState>();
    if state.child.lock().unwrap().is_some() {
        return Ok(());
    }
    let my_epoch = {
        let mut e = state.epoch.lock().unwrap();
        *e += 1;
        *e
    };
    let token = state.token.clone();
    let pid = std::process::id().to_string();
    let (mut rx, child) = app
        .shell()
        .sidecar("freetokens")
        .map_err(|e| e.to_string())?
        .args([
            "serve",
            "-config",
            &cfg_path.to_string_lossy(),
            "-parent-pid",
            &pid,
        ])
        .envs([("FREETOKENS_ADMIN_TOKEN", token.as_str())])
        .spawn()
        .map_err(|e| e.to_string())?;
    *state.child.lock().unwrap() = Some(child);

    let app2 = app.clone();
    tauri::async_runtime::spawn(async move {
        while let Some(ev) = rx.recv().await {
            match ev {
                CommandEvent::Stderr(b) => {
                    let line = String::from_utf8_lossy(&b).to_string();
                    let _ = app2.emit("sidecar-log", LogPayload { stream: "err", line });
                }
                CommandEvent::Stdout(b) => {
                    let line = String::from_utf8_lossy(&b).to_string();
                    let _ = app2.emit("sidecar-log", LogPayload { stream: "out", line });
                }
                CommandEvent::Terminated(p) => {
                    let st = app2.state::<SidecarState>();
                    let latest = *st.epoch.lock().unwrap() == my_epoch;
                    if latest {
                        let _ = st.child.lock().unwrap().take();
                    }
                    if latest {
                        let _ = app2.emit("sidecar-down", p.code);
                    }
                }
                _ => {}
            }
        }
    });
    Ok(())
}

fn post_shutdown(token: &str) -> std::io::Result<()> {
    let mut s = TcpStream::connect(ADMIN_ADDR)?;
    s.set_read_timeout(Some(Duration::from_secs(2)))?;
    s.write_all(
        format!(
            "POST /admin/shutdown HTTP/1.1\r\nHost: {ADMIN_ADDR}\r\nAuthorization: Bearer {token}\r\nContent-Length: 0\r\n\r\n"
        )
        .as_bytes(),
    )?;
    let mut buf = [0u8; 128];
    let _ = s.read(&mut buf);
    Ok(())
}

pub fn stop(app: &AppHandle) {
    let token = app.state::<SidecarState>().token.clone();
    let _ = post_shutdown(&token);
    std::thread::sleep(Duration::from_millis(1200));
    if let Some(child) = app.state::<SidecarState>().child.lock().unwrap().take() {
        let _ = child.kill();
    }
}

#[tauri::command]
pub fn restart_sidecar(app: AppHandle) -> Result<(), String> {
    stop(&app);
    let cfg = crate::config_store::ensure_config(&app)?;
    spawn(&app, &cfg)
}
