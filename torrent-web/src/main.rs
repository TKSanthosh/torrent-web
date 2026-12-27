use std::{
    collections::{HashMap, HashSet},
    net::SocketAddr,
    num::NonZeroU32,
    path::PathBuf,
    sync::{
        Arc,
        atomic::{AtomicUsize, Ordering},
    },
    time::Duration,
};

use axum::{
    Json, Router,
    extract::{DefaultBodyLimit, Multipart, Path, Query, State},
    http::StatusCode,
    response::{Html, IntoResponse, Response},
    routing::{delete, get, post},
};
use librqbit::{
    AddTorrent, AddTorrentOptions, ConnectionOptions, ListenerMode, ListenerOptions,
    PeerConnectionOptions, Session, SessionOptions, SessionPersistenceConfig, TorrentStatsState,
    api::TorrentIdOrHash,
};
use serde::{Deserialize, Serialize};
use tokio::sync::RwLock;
use tower_http::cors::CorsLayer;

const INDEX_HTML: &str = include_str!("index.html");
const DEFAULT_METADATA_TIMEOUT_SECS: u64 = 3600;
const MIN_METADATA_TIMEOUT_SECS: u64 = 5;
const MAX_METADATA_TIMEOUT_SECS: u64 = 86400;

#[derive(Clone)]
struct PendingTorrent {
    uri: String,
    name: String,
    state: &'static str,
    error: Option<String>,
    timeout_secs: u64,
    abort: tokio::task::AbortHandle,
}

#[derive(Clone)]
struct AppState {
    session: Arc<Session>,
    pending: Arc<RwLock<HashMap<usize, PendingTorrent>>>,
    next_pending_id: Arc<AtomicUsize>,
    download_dir: PathBuf,
}

#[derive(Serialize)]
struct ErrorBody {
    error: String,
}

struct AppError(StatusCode, String);

impl AppError {
    fn bad_request(msg: impl std::fmt::Display) -> Self {
        Self(StatusCode::BAD_REQUEST, msg.to_string())
    }

    fn not_found(msg: impl Into<String>) -> Self {
        Self(StatusCode::NOT_FOUND, msg.into())
    }

    fn internal(err: impl std::fmt::Display) -> Self {
        Self(StatusCode::INTERNAL_SERVER_ERROR, err.to_string())
    }
}

impl IntoResponse for AppError {
    fn into_response(self) -> Response {
        (self.0, Json(ErrorBody { error: self.1 })).into_response()
    }
}

#[derive(Deserialize)]
struct MagnetRequest {
    uri: String,
    metadata_timeout_secs: Option<u64>,
}

#[derive(Deserialize)]
struct DeleteQuery {
    #[serde(default)]
    delete_files: bool,
}

#[derive(Deserialize)]
struct LimitsRequest {
    download_bps: Option<u32>,
    upload_bps: Option<u32>,
    #[serde(default)]
    stop_upload: bool,
}

#[derive(Serialize)]
struct LimitsResponse {
    download_bps: Option<u32>,
    upload_bps: Option<u32>,
    stop_upload: bool,
}

const MIN_SAFE_RATELIMIT_BPS: u32 = 16_384;

#[derive(Serialize)]
struct InfoResponse {
    download_dir: String,
    version: &'static str,
}

#[derive(Serialize)]
struct TorrentSummary {
    id: usize,
    name: String,
    state: &'static str,
    progress_bytes: u64,
    total_bytes: u64,
    finished: bool,
    download_speed_bps: u64,
    upload_speed_bps: u64,
    peers_live: u32,
    peers_seeders: u32,
    peers_connecting: u32,
    peers_seen: u32,
    eta: Option<String>,
    error: Option<String>,
}

#[derive(Serialize)]
struct AddedResponse {
    id: Option<usize>,
    status: &'static str,
}

fn map_state(state: &TorrentStatsState) -> &'static str {
    match state {
        TorrentStatsState::Initializing { paused: true } | TorrentStatsState::Paused => "paused",
        TorrentStatsState::Initializing { paused: false } => "initializing",
        TorrentStatsState::Live => "live",
        TorrentStatsState::Error => "error",
    }
}

fn is_supported_torrent_uri(uri: &str) -> bool {
    uri.starts_with("magnet:")
        || uri.starts_with("http://")
        || uri.starts_with("https://")
        || (uri.len() == 40 && uri.bytes().all(|b| b.is_ascii_hexdigit()))
}

fn extract_magnet_name(uri: &str) -> String {
    if let Ok(parsed) = url::Url::parse(uri) {
        for (k, v) in parsed.query_pairs() {
            if k == "dn" {
                let trimmed = v.trim();
                if !trimmed.is_empty() {
                    return trimmed.to_owned();
                }
            }
        }
    }
    uri.chars().take(64).collect()
}

async fn index() -> impl IntoResponse {
    (
        [(axum::http::header::CACHE_CONTROL, "no-store")],
        Html(INDEX_HTML),
    )
}

async fn app_info(State(state): State<AppState>) -> Json<InfoResponse> {
    Json(InfoResponse {
        download_dir: state.download_dir.display().to_string(),
        version: env!("CARGO_PKG_VERSION"),
    })
}

async fn get_limits(State(state): State<AppState>) -> Json<LimitsResponse> {
    let ul = state.session.ratelimits.get_upload_bps().map(|v| v.get());
    Json(LimitsResponse {
        download_bps: state.session.ratelimits.get_download_bps().map(|v| v.get()),
        upload_bps: ul,
        stop_upload: ul == Some(MIN_SAFE_RATELIMIT_BPS),
    })
}

async fn set_limits(
    State(state): State<AppState>,
    Json(payload): Json<LimitsRequest>,
) -> Json<LimitsResponse> {
    let dl = payload
        .download_bps
        .map(|v| v.max(MIN_SAFE_RATELIMIT_BPS))
        .and_then(NonZeroU32::new);
    let ul = if payload.stop_upload {
        NonZeroU32::new(MIN_SAFE_RATELIMIT_BPS)
    } else {
        payload
            .upload_bps
            .map(|v| v.max(MIN_SAFE_RATELIMIT_BPS))
            .and_then(NonZeroU32::new)
    };
    state.session.ratelimits.set_download_bps(dl);
    state.session.ratelimits.set_upload_bps(ul);
    Json(LimitsResponse {
        download_bps: dl.map(|v| v.get()),
        upload_bps: ul.map(|v| v.get()),
        stop_upload: payload.stop_upload,
    })
}

async fn list_torrents(State(state): State<AppState>) -> Json<Vec<TorrentSummary>> {
    let mut items = state.session.with_torrents(|iter| {
        iter.map(|(id, handle)| {
            let stats = handle.stats();
            let (dl, ul, peers_live, peers_seeders, peers_connecting, peers_seen, eta) =
                match &stats.live {
                    Some(live) => (
                        live.download_speed.as_bytes(),
                        live.upload_speed.as_bytes(),
                        live.snapshot.peer_stats.live,
                        live.snapshot.peer_stats.live_seeders,
                        live.snapshot.peer_stats.connecting,
                        live.snapshot.peer_stats.seen,
                        live.time_remaining.as_ref().map(|d| d.to_string()),
                    ),
                    None => (0, 0, 0, 0, 0, 0, None),
                };
            TorrentSummary {
                id,
                name: handle.name().unwrap_or_else(|| format!("Torrent #{id}")),
                state: map_state(&stats.state),
                progress_bytes: stats.progress_bytes,
                total_bytes: stats.total_bytes,
                finished: stats.finished,
                download_speed_bps: dl,
                upload_speed_bps: ul,
                peers_live,
                peers_seeders,
                peers_connecting,
                peers_seen,
                eta,
                error: stats.error,
            }
        })
        .collect::<Vec<_>>()
    });
    items.sort_by_key(|t| t.id);

    let pending_snapshot: Vec<TorrentSummary> = {
        let guard = state.pending.read().await;
        guard
            .iter()
            .map(|(&pid, p)| TorrentSummary {
                id: pid,
                name: p.name.clone(),
                state: p.state,
                progress_bytes: 0,
                total_bytes: 0,
                finished: false,
                download_speed_bps: 0,
                upload_speed_bps: 0,
                peers_live: 0,
                peers_seeders: 0,
                peers_connecting: 0,
                peers_seen: 0,
                eta: None,
                error: p.error.clone(),
            })
            .collect()
    };
    items.extend(pending_snapshot);

    Json(items)
}

async fn add_magnet(
    State(state): State<AppState>,
    Json(payload): Json<MagnetRequest>,
) -> Result<Json<AddedResponse>, AppError> {
    let uri = payload.uri.trim().to_string();
    if uri.is_empty() {
        return Err(AppError::bad_request("magnet URI or URL cannot be empty"));
    }
    if !is_supported_torrent_uri(&uri) {
        return Err(AppError::bad_request(
            "expected a magnet: link, http(s):// .torrent URL, or 40-char infohash",
        ));
    }

    // Deduplicate identical in-flight requests and clear any prior errored entry for the same URI.
    {
        let mut guard = state.pending.write().await;
        if let Some((&existing_id, _)) = guard
            .iter()
            .find(|(_, p)| p.uri == uri && p.state != "error")
        {
            return Ok(Json(AddedResponse {
                id: Some(existing_id),
                status: "already_queued",
            }));
        }
        guard.retain(|_, p| !(p.uri == uri && p.state == "error"));
    }

    let pending_id = state.next_pending_id.fetch_add(1, Ordering::Relaxed);
    let display_name = extract_magnet_name(&uri);
    let timeout_secs = payload
        .metadata_timeout_secs
        .unwrap_or(DEFAULT_METADATA_TIMEOUT_SECS)
        .clamp(MIN_METADATA_TIMEOUT_SECS, MAX_METADATA_TIMEOUT_SECS);

    let handle = spawn_magnet_task(
        state.session.clone(),
        state.pending.clone(),
        pending_id,
        uri.clone(),
        timeout_secs,
    );

    state.pending.write().await.insert(
        pending_id,
        PendingTorrent {
            uri,
            name: display_name,
            state: "fetching metadata",
            error: None,
            timeout_secs,
            abort: handle.abort_handle(),
        },
    );

    Ok(Json(AddedResponse {
        id: Some(pending_id),
        status: "queued",
    }))
}

fn spawn_magnet_task(
    session: Arc<Session>,
    pending: Arc<RwLock<HashMap<usize, PendingTorrent>>>,
    pending_id: usize,
    uri: String,
    timeout_secs: u64,
) -> tokio::task::JoinHandle<()> {
    tokio::spawn(async move {
        let opts = AddTorrentOptions {
            overwrite: true,
            ..Default::default()
        };
        let res = tokio::time::timeout(
            Duration::from_secs(timeout_secs),
            session.add_torrent(AddTorrent::from_url(&uri), Some(opts)),
        )
        .await;

        match res {
            Ok(Ok(_)) => {
                pending.write().await.remove(&pending_id);
            }
            Ok(Err(err)) => {
                if let Some(entry) = pending.write().await.get_mut(&pending_id) {
                    entry.state = "error";
                    entry.error = Some(err.to_string());
                }
            }
            Err(_) => {
                if let Some(entry) = pending.write().await.get_mut(&pending_id) {
                    entry.state = "error";
                    entry.error = Some(format!(
                        "Metadata fetch timed out after {timeout_secs}s (no reachable peers)"
                    ));
                }
            }
        }
    })
}

async fn upload_torrent(
    State(state): State<AppState>,
    mut multipart: Multipart,
) -> Result<Json<AddedResponse>, AppError> {
    while let Some(field) = multipart
        .next_field()
        .await
        .map_err(|e| AppError::bad_request(e.to_string()))?
    {
        if field.name() == Some("file") {
            let bytes = field
                .bytes()
                .await
                .map_err(|e| AppError::bad_request(e.to_string()))?;

            if bytes.is_empty() {
                return Err(AppError::bad_request("uploaded .torrent file is empty"));
            }

            let opts = AddTorrentOptions {
                overwrite: true,
                ..Default::default()
            };

            let res = state
                .session
                .add_torrent(AddTorrent::TorrentFileBytes(bytes), Some(opts))
                .await
                .map_err(AppError::bad_request)?;

            return Ok(Json(AddedResponse {
                id: res.into_handle().map(|h| h.id()),
                status: "added",
            }));
        }
    }

    Err(AppError::bad_request("missing 'file' multipart field"))
}

async fn pause_torrent(
    State(state): State<AppState>,
    Path(id): Path<usize>,
) -> Result<StatusCode, AppError> {
    let handle = state
        .session
        .get(TorrentIdOrHash::Id(id))
        .ok_or_else(|| AppError::not_found("torrent not found"))?;
    state
        .session
        .pause(&handle)
        .await
        .map_err(AppError::internal)?;
    Ok(StatusCode::NO_CONTENT)
}

async fn resume_torrent(
    State(state): State<AppState>,
    Path(id): Path<usize>,
) -> Result<StatusCode, AppError> {
    let handle = state
        .session
        .get(TorrentIdOrHash::Id(id))
        .ok_or_else(|| AppError::not_found("torrent not found"))?;
    state
        .session
        .unpause(&handle)
        .await
        .map_err(AppError::internal)?;
    Ok(StatusCode::NO_CONTENT)
}

async fn retry_torrent(
    State(state): State<AppState>,
    Path(id): Path<usize>,
) -> Result<StatusCode, AppError> {
    {
        let mut guard = state.pending.write().await;
        if let Some(entry) = guard.get_mut(&id) {
            entry.abort.abort();
            entry.state = "fetching metadata";
            entry.error = None;
            let handle = spawn_magnet_task(
                state.session.clone(),
                state.pending.clone(),
                id,
                entry.uri.clone(),
                entry.timeout_secs,
            );
            entry.abort = handle.abort_handle();
            return Ok(StatusCode::NO_CONTENT);
        }
    }

    let handle = state
        .session
        .get(TorrentIdOrHash::Id(id))
        .ok_or_else(|| AppError::not_found("torrent not found"))?;
    state
        .session
        .unpause(&handle)
        .await
        .map_err(AppError::internal)?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Serialize)]
struct LaunchResponse {
    status: &'static str,
    path: String,
}

fn pick_primary_media_path(base_dir: &std::path::Path, handle: &librqbit::ManagedTorrent) -> Option<PathBuf> {
    let video_exts = ["mkv", "mp4", "avi", "mov", "webm", "m4v", "ts", "flv"];
    let mut best_video: Option<(u64, PathBuf)> = None;
    let mut best_any: Option<(u64, PathBuf)> = None;

    let _ = handle.with_metadata(|meta| {
        for fd in meta.info.iter_file_details() {
            let rel = fd.filename.to_pathbuf();
            let full = base_dir.join(&rel);
            if !full.exists() {
                continue;
            }
            let is_video = rel
                .extension()
                .and_then(|e| e.to_str())
                .map(|e| video_exts.contains(&e.to_ascii_lowercase().as_str()))
                .unwrap_or(false);
            if is_video && best_video.as_ref().is_none_or(|(sz, _)| fd.len > *sz) {
                best_video = Some((fd.len, full.clone()));
            }
            if best_any.as_ref().is_none_or(|(sz, _)| fd.len > *sz) {
                best_any = Some((fd.len, full));
            }
        }
    });

    best_video.or(best_any).map(|(_, p)| p)
}

fn launch_in_vlc(path: &std::path::Path) -> anyhow::Result<()> {
    #[cfg(target_os = "windows")]
    {
        let candidates = [
            r"C:\Program Files\VideoLAN\VLC\vlc.exe",
            r"C:\Program Files (x86)\VideoLAN\VLC\vlc.exe",
        ];
        if let Some(vlc) = candidates.iter().find(|p| std::path::Path::new(p).exists()) {
            std::process::Command::new(vlc).arg(path).spawn()?;
            return Ok(());
        }
        if std::process::Command::new("vlc").arg(path).spawn().is_ok() {
            return Ok(());
        }
        std::process::Command::new("cmd")
            .args(["/C", "start", "", &path.to_string_lossy()])
            .spawn()?;
        Ok(())
    }
    #[cfg(target_os = "macos")]
    {
        if std::process::Command::new("open")
            .args(["-a", "VLC"])
            .arg(path)
            .spawn()
            .is_ok()
        {
            return Ok(());
        }
        std::process::Command::new("open").arg(path).spawn()?;
        return Ok(());
    }
    #[cfg(not(any(target_os = "windows", target_os = "macos")))]
    {
        if std::process::Command::new("vlc").arg(path).spawn().is_ok() {
            return Ok(());
        }
        std::process::Command::new("xdg-open").arg(path).spawn()?;
        Ok(())
    }
}

async fn open_in_vlc(
    State(state): State<AppState>,
    Path(id): Path<usize>,
) -> Result<Json<LaunchResponse>, AppError> {
    let handle = state
        .session
        .get(TorrentIdOrHash::Id(id))
        .ok_or_else(|| AppError::not_found("torrent not found"))?;

    let target = pick_primary_media_path(&state.download_dir, &handle)
        .ok_or_else(|| AppError::not_found("media file not created on disk yet"))?;

    launch_in_vlc(&target).map_err(AppError::internal)?;

    Ok(Json(LaunchResponse {
        status: "launched",
        path: target.display().to_string(),
    }))
}

async fn delete_torrent(
    State(state): State<AppState>,
    Path(id): Path<usize>,
    Query(query): Query<DeleteQuery>,
) -> Result<StatusCode, AppError> {
    if let Some(entry) = state.pending.write().await.remove(&id) {
        entry.abort.abort();
        return Ok(StatusCode::NO_CONTENT);
    }
    if state.session.get(TorrentIdOrHash::Id(id)).is_none() {
        return Err(AppError::not_found("torrent not found"));
    }
    state
        .session
        .delete(TorrentIdOrHash::Id(id), query.delete_files)
        .await
        .map_err(AppError::internal)?;
    Ok(StatusCode::NO_CONTENT)
}

fn default_trackers() -> HashSet<url::Url> {
    [
        "udp://tracker.opentrackr.org:1337/announce",
        "udp://open.stealth.si:80/announce",
        "udp://tracker.torrent.eu.org:451/announce",
        "udp://exodus.desync.com:6969/announce",
        "udp://tracker.openbittorrent.com:6969/announce",
        "udp://open.demonii.com:1337/announce",
        "udp://tracker.dler.org:6969/announce",
        "udp://explodie.org:6969/announce",
        "udp://tracker.theoks.net:6969/announce",
        "udp://tracker.qu.ax:6969/announce",
        "udp://tracker.bittor.pw:1337/announce",
        "udp://tracker-udp.gbitt.info:80/announce",
        "https://tracker.tamersunion.org:443/announce",
        "https://tracker.moeblog.cn:443/announce",
        "http://tracker.dler.com:6969/announce",
    ]
    .into_iter()
    .filter_map(|u| url::Url::parse(u).ok())
    .collect()
}

fn build_router(state: AppState) -> Router {
    Router::new()
        .route("/", get(index))
        .route("/api/info", get(app_info))
        .route("/api/limits", get(get_limits).post(set_limits))
        .route("/api/torrents", get(list_torrents))
        .route("/api/torrents/magnet", post(add_magnet))
        .route("/api/torrents/upload", post(upload_torrent))
        .route("/api/torrents/{id}/pause", post(pause_torrent))
        .route("/api/torrents/{id}/resume", post(resume_torrent))
        .route("/api/torrents/{id}/retry", post(retry_torrent))
        .route("/api/torrents/{id}/vlc", post(open_in_vlc))
        .route("/api/torrents/{id}", delete(delete_torrent))
        .layer(DefaultBodyLimit::max(32 * 1024 * 1024))
        .layer(CorsLayer::permissive())
        .with_state(state)
}

async fn shutdown_signal(session: Arc<Session>) {
    let _ = tokio::signal::ctrl_c().await;
    println!("Shutting down cleanly...");
    session.stop().await;
}

fn default_download_dir() -> PathBuf {
    if let Ok(dir) = std::env::var("TORRENT_DOWNLOAD_DIR") {
        return PathBuf::from(dir);
    }
    if let Ok(home) = std::env::var("USERPROFILE").or_else(|_| std::env::var("HOME")) {
        return PathBuf::from(home).join("Downloads");
    }
    PathBuf::from("./downloads")
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let download_dir = default_download_dir();
    let state_dir = std::env::var("TORRENT_STATE_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|_| PathBuf::from("./.torrent-web-state"));

    tokio::fs::create_dir_all(&download_dir).await?;
    tokio::fs::create_dir_all(&state_dir).await?;

    let worker_threads = std::thread::available_parallelism()
        .map(|n| (n.get() * 2).max(16))
        .unwrap_or(16);

    let listen_port: u16 = std::env::var("TORRENT_LISTEN_PORT")
        .ok()
        .and_then(|p| p.parse().ok())
        .unwrap_or_else(|| {
            if std::net::TcpListener::bind(("0.0.0.0", 6881)).is_ok() {
                6881
            } else {
                0
            }
        });

    let session_opts = SessionOptions {
        fastresume: true,
        persistence: Some(SessionPersistenceConfig::Json {
            folder: Some(state_dir),
        }),
        concurrent_init_limit: Some(8),
        runtime_worker_threads: Some(worker_threads),
        peer_limit: Some(250),
        trackers: default_trackers(),
        connect: Some(ConnectionOptions {
            enable_tcp: true,
            proxy_url: None,
            peer_opts: Some(PeerConnectionOptions {
                connect_timeout: Some(Duration::from_secs(3)),
                read_write_timeout: Some(Duration::from_secs(130)),
                keep_alive_interval: Some(Duration::from_secs(30)),
                max_request_window: Some(256),
            }),
        }),
        listen: Some(ListenerOptions {
            mode: ListenerMode::TcpAndUtp,
            listen_addr: (std::net::Ipv6Addr::UNSPECIFIED, listen_port).into(),
            enable_upnp_port_forwarding: true,
            ..Default::default()
        }),
        ..Default::default()
    };
    let session = Session::new_with_opts(download_dir.clone(), session_opts).await?;
    let state = AppState {
        session: session.clone(),
        pending: Arc::new(RwLock::new(HashMap::new())),
        next_pending_id: Arc::new(AtomicUsize::new(1_000_000)),
        download_dir: download_dir.clone(),
    };

    let app = build_router(state);

    let port: u16 = std::env::var("PORT")
        .ok()
        .and_then(|p| p.parse().ok())
        .unwrap_or(3000);
    let addr = SocketAddr::from(([0, 0, 0, 0], port));
    let listener = tokio::net::TcpListener::bind(addr).await?;

    println!(
        "TorrentWeb v{} running at http://localhost:{port} (downloads: {})",
        env!("CARGO_PKG_VERSION"),
        download_dir.display()
    );

    axum::serve(listener, app)
        .with_graceful_shutdown(shutdown_signal(session))
        .await?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[test]
    fn map_state_maps_all_variants() {
        assert_eq!(
            map_state(&TorrentStatsState::Initializing { paused: true }),
            "paused"
        );
        assert_eq!(
            map_state(&TorrentStatsState::Initializing { paused: false }),
            "initializing"
        );
        assert_eq!(map_state(&TorrentStatsState::Live), "live");
        assert_eq!(map_state(&TorrentStatsState::Paused), "paused");
        assert_eq!(map_state(&TorrentStatsState::Error), "error");
    }

    #[test]
    fn extract_magnet_name_decodes_percent_encoding() {
        let magnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Sample%20Movie%20%282026%29%201080p";
        assert_eq!(extract_magnet_name(magnet), "Sample Movie (2026) 1080p");
    }

    #[test]
    fn uri_validation_accepts_valid_and_rejects_garbage() {
        assert!(is_supported_torrent_uri(
            "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"
        ));
        assert!(is_supported_torrent_uri("https://example.com/a.torrent"));
        assert!(is_supported_torrent_uri(
            "0123456789abcdef0123456789abcdef01234567"
        ));
        assert!(!is_supported_torrent_uri("not a torrent link"));
    }

    #[tokio::test]
    async fn index_serves_html() {
        let resp = index().await.into_response();
        assert_eq!(resp.status(), StatusCode::OK);
    }

    #[tokio::test]
    async fn http_endpoints_respond_and_validate_inputs() {
        let temp_root =
            std::env::temp_dir().join(format!("torrent-web-test-{}", std::process::id()));
        tokio::fs::create_dir_all(&temp_root).await.unwrap();

        let session = Session::new_with_opts(
            temp_root.clone(),
            SessionOptions {
                dht: None,
                disable_trackers: true,
                disable_local_service_discovery: true,
                ..Default::default()
            },
        )
        .await
        .unwrap();

        let state = AppState {
            session: session.clone(),
            pending: Arc::new(RwLock::new(HashMap::new())),
            next_pending_id: Arc::new(AtomicUsize::new(1_000_000)),
            download_dir: temp_root.clone(),
        };
        let app = build_router(state);
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let server = tokio::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });

        // Verify GET /api/info
        let mut stream = tokio::net::TcpStream::connect(addr).await.unwrap();
        stream
            .write_all(b"GET /api/info HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
            .await
            .unwrap();
        let mut resp = String::new();
        stream.read_to_string(&mut resp).await.unwrap();
        assert!(resp.starts_with("HTTP/1.1 200 OK"));
        assert!(resp.contains("download_dir"));

        // Verify POST /api/torrents/magnet rejects invalid URI with 400
        let body = r#"{"uri":"invalid-link"}"#;
        let req = format!(
            "POST /api/torrents/magnet HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
            body.len(),
            body
        );
        let mut stream2 = tokio::net::TcpStream::connect(addr).await.unwrap();
        stream2.write_all(req.as_bytes()).await.unwrap();
        let mut resp2 = String::new();
        stream2.read_to_string(&mut resp2).await.unwrap();
        assert!(resp2.starts_with("HTTP/1.1 400 Bad Request"));

        // Verify DELETE /api/torrents/9999 returns 404
        let mut stream3 = tokio::net::TcpStream::connect(addr).await.unwrap();
        stream3
            .write_all(
                b"DELETE /api/torrents/9999 HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n",
            )
            .await
            .unwrap();
        let mut resp3 = String::new();
        stream3.read_to_string(&mut resp3).await.unwrap();
        assert!(resp3.starts_with("HTTP/1.1 404 Not Found"));

        server.abort();
        session.stop().await;
        let _ = tokio::fs::remove_dir_all(&temp_root).await;
    }
}
