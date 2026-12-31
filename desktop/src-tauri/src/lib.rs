mod config_store;
mod sidecar;
mod tray;

#[tauri::command]
fn app_version() -> String {
    env!("CARGO_PKG_VERSION").to_string()
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    tauri::Builder::default()
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_shell::init())
        .plugin(tauri_plugin_dialog::init())
        .manage(sidecar::SidecarState::default())
        .invoke_handler(tauri::generate_handler![
            app_version,
            sidecar::get_admin_token,
            sidecar::restart_sidecar,
            config_store::import_config,
            tray::enter_light_mode,
            tray::exit_light_mode
        ])
        .setup(|app| {
            let handle = app.handle().clone();
            let cfg = config_store::ensure_config(&handle)?;
            sidecar::spawn(&handle, &cfg)?;
            tray::create(&handle)?;
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("error while building tauri application")
        .run(|app, event| {
            if let tauri::RunEvent::ExitRequested { .. } = event {
                sidecar::stop(app);
            }
        });
}
