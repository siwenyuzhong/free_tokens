use std::io::{Read, Write};
use std::net::TcpStream;
use std::time::Duration;

use tauri::menu::{IconMenuItem, IconMenuItemBuilder, Menu, MenuEvent, MenuItem, PredefinedMenuItem};
use tauri::tray::{TrayIcon, TrayIconBuilder};
use tauri::{AppHandle, Manager};

use crate::sidecar::{self, SidecarState, ADMIN_ADDR};

pub struct TrayState {
    pub tray: TrayIcon,
    visible: std::sync::atomic::AtomicBool,
    status: IconMenuItem<tauri::Wry>,
    toggle: MenuItem<tauri::Wry>,
    checkin: MenuItem<tauri::Wry>,
}

fn http(
    method: &str,
    path: &str,
    token: Option<&str>,
    body: Option<&str>,
    timeout: Duration,
) -> Result<(String, String), String> {
    let addr = ADMIN_ADDR.parse::<std::net::SocketAddr>().map_err(|e| e.to_string())?;
    let mut s = TcpStream::connect_timeout(&addr, Duration::from_millis(800))
        .map_err(|_| "网关未运行（127.0.0.1:3456 连不上）".to_string())?;
    s.set_read_timeout(Some(timeout)).map_err(|e| e.to_string())?;
    s.set_write_timeout(Some(Duration::from_secs(5))).map_err(|e| e.to_string())?;
    let body = body.unwrap_or("");
    let mut req = format!("{method} {path} HTTP/1.1\r\nHost: {ADMIN_ADDR}\r\nConnection: close\r\n");
    if let Some(t) = token {
        req.push_str(&format!("Authorization: Bearer {t}\r\n"));
    }
    if !body.is_empty() {
        req.push_str("Content-Type: application/json\r\n");
    }
    req.push_str(&format!("Content-Length: {}\r\n\r\n{body}", body.len()));
    s.write_all(req.as_bytes()).map_err(|e| e.to_string())?;
    let mut resp = Vec::new();
    s.read_to_end(&mut resp).map_err(|e| e.to_string())?;
    let text = String::from_utf8_lossy(&resp);
    let (head, body) = text.split_once("\r\n\r\n").unwrap_or((text.as_ref(), ""));
    let status = head.lines().next().unwrap_or("").to_string();
    Ok((status, body.to_string()))
}

fn gateway_running() -> bool {
    http("GET", "/healthz", None, None, Duration::from_millis(800))
        .map(|(status, _)| status.contains("200"))
        .unwrap_or(false)
}

fn dot_image(rgb: [u8; 3]) -> tauri::image::Image<'static> {
    // muda scales menu icons to 18pt height: a 24px dot on a 36px canvas
    // renders as a 12pt dot, clearly visible next to the status text.
    const S: u32 = 36;
    let mut rgba = vec![0u8; (S * S * 4) as usize];
    let c = (S as f64 - 1.0) / 2.0;
    for y in 0..S {
        for x in 0..S {
            let d = ((x as f64 - c).powi(2) + (y as f64 - c).powi(2)).sqrt();
            let a = (12.0 - d + 0.5).clamp(0.0, 1.0);
            let i = ((y * S + x) * 4) as usize;
            rgba[i..i + 3].copy_from_slice(&rgb);
            rgba[i + 3] = (a * 255.0) as u8;
        }
    }
    tauri::image::Image::new_owned(rgba, S, S)
}

#[cfg(target_os = "macos")]
fn set_status_title(up: bool, label: &str) -> bool {
    use objc2_app_kit::{
        NSColor, NSFont, NSFontAttributeName, NSForegroundColorAttributeName, NSStatusBar,
        NSStatusItem,
    };
    use objc2_foundation::{
        MainThreadMarker, NSMutableAttributedString, NSArray, NSObjectNSKeyValueCoding, NSRange,
        NSString,
    };

    let Some(mtm) = MainThreadMarker::new() else { return false };
    // macOS NSMenu drops custom IconMenuItem images on highlighted rows;
    // draw a small (9pt) green/gray dot as an attributed title glyph.
    let text = format!("●  {label}");
    let ns_text = NSString::from_str(&text);
    let attr = NSMutableAttributedString::initWithString(mtm.alloc(), &ns_text);
    unsafe {
        let full = NSRange::new(0, ns_text.length());
        attr.addAttribute_value_range(NSFontAttributeName, &NSFont::menuFontOfSize(0.0), full);
        attr.addAttribute_value_range(NSForegroundColorAttributeName, &NSColor::labelColor(), full);
        let dot_range = NSRange::new(0, "●  ".encode_utf16().count());
        attr.addAttribute_value_range(NSFontAttributeName, &NSFont::menuFontOfSize(9.0), dot_range);
        let color = if up { NSColor::systemGreenColor() } else { NSColor::systemGrayColor() };
        attr.addAttribute_value_range(NSForegroundColorAttributeName, &color, dot_range);
    }
    // Find the status item's menu via NSStatusBar's KVC list (the app's
    // own tray item is the one whose menu holds our status label).
    let bar = NSStatusBar::systemStatusBar();
    let key = NSString::from_str("_statusItems");
    let Some(items) = (unsafe { bar.valueForKey(&key) }) else { return false };
    let Ok(items) = items.downcast::<NSArray>() else { return false };
    for i in 0..items.count() {
        let item = unsafe { items.objectAtIndex(i) };
        let Ok(item) = item.downcast::<NSStatusItem>() else { continue };
        let Some(menu) = item.menu(mtm) else { continue };
        let applied = unsafe { apply_status_title(&menu, &attr) };
        if applied {
            return true;
        }
    }
    false
}

#[cfg(target_os = "macos")]
unsafe fn apply_status_title(
    menu: &objc2::rc::Retained<objc2_app_kit::NSMenu>,
    attr: &objc2::rc::Retained<objc2_foundation::NSMutableAttributedString>,
) -> bool {
    for i in 0..menu.numberOfItems() {
        if let Some(mi) = menu.itemAtIndex(i) {
            let title = mi.title().to_string();
            if title.contains("网关运行中") || title.contains("网关未运行") || title.contains("●") {
                mi.setAttributedTitle(Some(attr.as_ref()));
                return true;
            }
        }
    }
    false
}

pub fn refresh(app: &AppHandle) {
    let st = app.state::<TrayState>();
    let up = gateway_running();
    let label = if up { "网关运行中 · 127.0.0.1:3456" } else { "网关未运行" };
    let _ = st.status.set_text(if up { format!("🟢 {label}") } else { format!("⚪ {label}") });
    #[cfg(target_os = "macos")]
    if set_status_title(up, label) {
        // Attributed title replaced the emoji with a smaller colored dot.
    } else {
        // KVC fallback failed; the 🟢/⚪ text above stays visible.
    }
    let _ = st.toggle.set_text(if up { "关闭网关" } else { "启动网关" });
    let _ = st.tray.set_tooltip(Some(if up { "FreeTokens · 网关运行中" } else { "FreeTokens · 网关未运行" }));
}

fn error_message(body: &str) -> String {
    serde_json::from_str::<serde_json::Value>(body)
        .ok()
        .and_then(|v| v["error"]["message"].as_str().map(String::from))
        .unwrap_or_else(|| body.chars().take(120).collect())
}

fn run_checkin(app: AppHandle) {
    let st = app.state::<TrayState>();
    let _ = st.checkin.set_text("签到中…");
    let _ = st.checkin.set_enabled(false);
    let _ = st.tray.set_title(Some("签到中…"));

    let token = app.state::<SidecarState>().token.clone();
    let summary = match http(
        "POST",
        "/admin/checkin",
        Some(&token),
        Some(r#"{"provider":"","force":false}"#),
        Duration::from_secs(120),
    ) {
        Ok((status, body)) if status.contains("200") => {
            let rows: Vec<serde_json::Value> = serde_json::from_str(&body).unwrap_or_default();
            let ok = rows.iter().filter(|r| r["status"] == "ok").count();
            let skip = rows.iter().filter(|r| r["status"] == "skip").count();
            let err = rows.len() - ok - skip;
            let mut parts = Vec::new();
            if ok > 0 { parts.push(format!("{ok}✓")); }
            if skip > 0 { parts.push(format!("{skip}跳过")); }
            if err > 0 { parts.push(format!("{err}✗")); }
            if parts.is_empty() { "无账号".to_string() } else { format!("签到 {}", parts.join(" ")) }
        }
        Ok((_, body)) => format!("签到失败：{}", error_message(&body)),
        Err(e) => format!("签到失败：{e}"),
    };

    let _ = st.tray.set_title(Some(summary.as_str()));
    let _ = st.tray.set_tooltip(Some(format!("FreeTokens · {summary}")));
    let _ = st.checkin.set_text("立即签到");
    let _ = st.checkin.set_enabled(true);

    std::thread::spawn(move || {
        std::thread::sleep(Duration::from_secs(6));
        let _ = app.state::<TrayState>().tray.set_title(None::<String>);
        refresh(&app);
    });
}

fn on_menu(app: &AppHandle, event: MenuEvent) {
    match event.id().as_ref() {
        "toggle" => {
            let app = app.clone();
            std::thread::spawn(move || {
                if gateway_running() {
                    sidecar::stop(&app);
                } else if let Ok(cfg) = crate::config_store::ensure_config(&app) {
                    let _ = sidecar::spawn(&app, &cfg);
                }
                std::thread::sleep(Duration::from_millis(800));
                refresh(&app);
            });
        }
        "checkin" => {
            let app = app.clone();
            std::thread::spawn(move || run_checkin(app));
        }
        "show" => {
            let _ = exit_light_mode(app.clone());
        }
        "quit" => app.exit(0),
        _ => {}
    }
}

pub fn create(app: &AppHandle) -> Result<(), Box<dyn std::error::Error>> {
    let status = IconMenuItemBuilder::with_id("status", "网关未运行")
        .icon(dot_image([142, 142, 147]))
        .build(app)?;
    let toggle = MenuItem::with_id(app, "toggle", "启动网关", true, None::<&str>)?;
    let checkin = MenuItem::with_id(app, "checkin", "立即签到", true, None::<&str>)?;
    let show = MenuItem::with_id(app, "show", "显示主界面", true, None::<&str>)?;
    let quit = MenuItem::with_id(app, "quit", "退出 FreeTokens", true, None::<&str>)?;
    let menu = Menu::with_items(
        app,
        &[
            &status,
            &PredefinedMenuItem::separator(app)?,
            &toggle,
            &checkin,
            &PredefinedMenuItem::separator(app)?,
            &show,
            &quit,
        ],
    )?;
    let tray = TrayIconBuilder::with_id("freetokens-tray")
        .icon(tauri::image::Image::from_bytes(include_bytes!("../icons/tray.png"))?)
        .icon_as_template(false)
        .tooltip("FreeTokens")
        .menu(&menu)
        .show_menu_on_left_click(true)
        .on_menu_event(on_menu)
        .build(app)?;
    tray.set_visible(false)?;
    app.manage(TrayState {
        tray,
        visible: std::sync::atomic::AtomicBool::new(false),
        status,
        toggle,
        checkin,
    });

    let app2 = app.clone();
    std::thread::spawn(move || loop {
        std::thread::sleep(Duration::from_secs(3));
        if app2.state::<TrayState>().visible.load(std::sync::atomic::Ordering::Relaxed) {
            refresh(&app2);
        }
    });
    Ok(())
}

#[tauri::command]
pub fn enter_light_mode(app: AppHandle) -> Result<(), String> {
    #[cfg(target_os = "macos")]
    app.set_activation_policy(tauri::ActivationPolicy::Accessory).map_err(|e| e.to_string())?;
    if let Some(w) = app.get_webview_window("main") {
        w.hide().map_err(|e| e.to_string())?;
    }
    let st = app.state::<TrayState>();
    st.tray.set_visible(true).map_err(|e| e.to_string())?;
    st.visible.store(true, std::sync::atomic::Ordering::Relaxed);
    refresh(&app);
    Ok(())
}

#[tauri::command]
pub fn exit_light_mode(app: AppHandle) -> Result<(), String> {
    let st = app.state::<TrayState>();
    let _ = st.tray.set_visible(false);
    st.visible.store(false, std::sync::atomic::Ordering::Relaxed);
    #[cfg(target_os = "macos")]
    app.set_activation_policy(tauri::ActivationPolicy::Regular).map_err(|e| e.to_string())?;
    if let Some(w) = app.get_webview_window("main") {
        w.show().map_err(|e| e.to_string())?;
        let _ = w.set_focus();
    }
    Ok(())
}