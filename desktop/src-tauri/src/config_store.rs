use std::fs;
use std::path::PathBuf;

use tauri::{AppHandle, Manager};

fn app_dir(app: &AppHandle) -> Result<PathBuf, String> {
    let dir = app.path().app_data_dir().map_err(|e| e.to_string())?;
    fs::create_dir_all(&dir).map_err(|e| e.to_string())?;
    Ok(dir)
}

fn private(path: &std::path::Path) {
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(path, fs::Permissions::from_mode(0o600));
    }
}

const SEED: &str = r#"{
  "listen": "127.0.0.1:3456",
  "db_path": "freetokens.db",
  "admin_token": "",
  "providers": []
}
"#;

pub fn ensure_config(app: &AppHandle) -> Result<PathBuf, String> {
    let path = app_dir(app)?.join("config.json");
    if !path.exists() {
        fs::write(&path, SEED).map_err(|e| format!("写入种子配置失败: {e}"))?;
        private(&path);
    }
    Ok(path)
}

/// Copy a CLI-side config.json (and its sibling database, so sk / check-in
/// history / stored tickets come along) into the app data directory.
#[tauri::command]
pub fn import_config(app: AppHandle, src: String) -> Result<String, String> {
    let raw = fs::read_to_string(&src).map_err(|e| format!("读取 {src} 失败: {e}"))?;
    let mut value: serde_json::Value =
        serde_json::from_str(&raw).map_err(|e| format!("配置解析失败: {e}"))?;

    let src_dir = PathBuf::from(&src)
        .parent()
        .ok_or_else(|| "无法定位源目录".to_string())?
        .to_path_buf();
    let db_rel = value
        .get("db_path")
        .and_then(|v| v.as_str())
        .unwrap_or("freetokens.db")
        .to_string();
    let src_db = if PathBuf::from(&db_rel).is_absolute() {
        PathBuf::from(&db_rel)
    } else {
        src_dir.join(&db_rel)
    };

    let dir = app_dir(&app)?;
    if src_db.exists() {
        fs::copy(&src_db, dir.join("freetokens.db")).map_err(|e| e.to_string())?;
        // WAL sidecars hold the freshest writes; copy them only if the
        // source gateway is stopped (documented in the UI).
        for suffix in ["-wal", "-shm"] {
            let p = PathBuf::from(format!("{}{suffix}", src_db.display()));
            if p.exists() {
                let _ = fs::copy(&p, PathBuf::from(format!("{}{suffix}", dir.join("freetokens.db").display())));
            }
        }
    }

    // anchor db_path back to the app data dir (Go's config.Load resolves
    // relative paths against the config file's directory)
    value["db_path"] = serde_json::Value::String("freetokens.db".into());
    let out = dir.join("config.json");
    fs::write(&out, serde_json::to_string_pretty(&value).map_err(|e| e.to_string())?)
        .map_err(|e| e.to_string())?;
    private(&out);
    Ok(out.display().to_string())
}
