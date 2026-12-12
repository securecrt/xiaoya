//! sodam-svc: headless Soda Music service for the xiaoya speaker.
//!
//! Wraps sodam-core (vendored, with a mixer-tap patch) in a small
//! HTTP API:
//!
//!   GET  /health        service + login state
//!   POST /login/qr      start QR login (returns the QR image)
//!   GET  /login/status  poll QR login progress (service polls the
//!                       Soda servers itself, at the rate-limit-safe
//!                       cadence the upstream probes established)
//!   GET  /search?q=     search tracks
//!   GET  /modes         listening modes (scene radios)
//!   POST /play_mode     {mode:"..."} start a mode radio (auto-refills)
//!   GET  /lyrics?id=    lyric lines (default: current track)
//!   POST /play          {tracks:[...], index:n} or {query:"..."}
//!   POST /play_index    {index:n} jump inside the live queue
//!   POST /pause /resume /toggle /stop /next /prev
//!   POST /seek          {position_seconds:n}
//!   POST /volume        {value: 0.0..=1.0}
//!   GET  /status        playback snapshot + queue + mode name
//!   GET  /track.mp3?id= whole track as MP3 (48 kHz stereo): the
//!                       speaker downloads it into memory and plays
//!                       locally, so Wi-Fi stalls cannot stutter it
//!   POST /playback/finished  speaker reports track end (advance)
//!   POST /playback/position  speaker reports playback position
//!
//! The speaker (xiaoya-ai) is the only intended client; the service
//! is meant to run on a trusted LAN (e.g. Docker on the home NUC).
//! Cookies and tokens are never logged.

use std::collections::HashSet;
use std::io::Read;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use libresoda::MediaPlayed;
use serde::{Deserialize, Serialize};
use sodam_core::library::{self, RecommendationSource, RecommendedBatch, SearchScope};
use sodam_core::login::LoginStatus;
use sodam_core::{Queue, Session, Settings, TrackItem};

/// Song search used for both /search and PlayQuery. The quick `Session::search`
/// only returns a handful of hits (often 4), so prefer the official search
/// page's combined search (up to 30 per page) and fall back to the quick
/// search when that yields no tracks or fails.
fn search_tracks(session: &Session, query: &str) -> Result<Vec<TrackItem>, String> {
    match session.search_scope(query, SearchScope::All) {
        Ok(results) if !results.tracks.is_empty() => Ok(results.tracks),
        _ => session.search(query).map_err(|e| e.to_string()),
    }
}

// ---------------------------------------------------------------------------
// Shared service state
// ---------------------------------------------------------------------------

#[derive(Default, Clone, Serialize)]
struct LoginState {
    phase: String, // none | waiting | scanned | success | expired | failed
    message: String,
    need_second_verify: bool,
    qr_image: String,
    scan_url: String,
}

#[derive(Default, Clone, Serialize)]
struct ServiceStatus {
    logged_in: bool,
    state: String, // stopped | loading | playing | paused
    track: Option<TrackItem>,
    position_seconds: f64,
    duration_seconds: f64,
    volume: f32,
    quality: String,
    preview: bool,
    queue_index: usize,
    queue_len: usize,
    queue: Vec<TrackItem>,
    mode_name: String,
    queue_gen: u64,
    playback_seq: u64,
    error: String,
}

struct Shared {
    settings: Mutex<Settings>,
    login: Mutex<LoginState>,
    status: Mutex<ServiceStatus>,
    cmd_tx: std::sync::mpsc::Sender<PlayerCmd>,
    next_queue_gen: AtomicU64,
    vip_cache: Mutex<Option<(bool, Instant)>>,
    transcode_lock: Mutex<()>,
}

impl Shared {
    /// Every new queue (play / play_mode request) claims the next
    /// generation number. The player adopts it, /status reports it,
    /// and the speaker releases its stream player only for the
    /// generation it belongs to — queue identity is a handshake,
    /// never something inferred from timing.
    fn claim_queue_gen(&self) -> u64 {
        self.next_queue_gen.fetch_add(1, Ordering::SeqCst) + 1
    }

    fn logged_in(&self) -> bool {
        !self.settings.lock().unwrap().cookie.trim().is_empty()
    }
    fn settings_snapshot(&self) -> Settings {
        self.settings.lock().unwrap().clone()
    }

    /// VIP state changes rarely; probing it over the network on
    /// every track load put a full round trip in front of even
    /// cache-hit playback. Cache it for ten minutes.
    fn vip(&self, session: &Session) -> Option<bool> {
        if let Some((vip, at)) = *self.vip_cache.lock().unwrap() {
            if at.elapsed() < Duration::from_secs(600) {
                return Some(vip);
            }
        }
        let vip = session.is_vip().ok()?;
        *self.vip_cache.lock().unwrap() = Some((vip, Instant::now()));
        Some(vip)
    }
}

// ---------------------------------------------------------------------------
// Player: owns the queue and desired playback state. The speaker
// owns the playback clock (whole track in memory); this service
// never decodes audio. Blocking session work (search /
// download) runs on short-lived worker threads, mirroring how the
// upstream GUI drives the same core.
// ---------------------------------------------------------------------------

enum PlayerCmd {
    PlayTracks(Vec<TrackItem>, usize, u64),
    PlayIndex(usize),
    PlayModeTracks(Vec<TrackItem>, String, RecommendationSource, u64),
    AppendModeTracks(RecommendedBatch, u64),
    ModeRefillFailed(u64),
    PlayQuery(String, u64),
    Next,
    Prev,
    Pause,
    Resume,
    Toggle,
    StopPlayback,
    Seek(f64),
    SetVolume(f32),
    LoadFailed(String),
    TrackReady(String, String, bool),
    Finished(u64, String),
    ReportPosition(u64, String, f64),
}

struct Player {
    shared: Arc<Shared>,
    queue: Queue,
    queue_tracks: Vec<TrackItem>,
    queue_gen: u64,
    mode_name: String,
    mode_source: Option<RecommendationSource>,
    mode_gen: u64,
    played: Vec<MediaPlayed>,
    refill_in_flight: bool,
    starved: bool,
    failed: HashSet<String>,
    load_gen: Arc<AtomicU64>,
    loading: bool,
    // Desired state the speaker reconciles against. playback_seq
    // bumps on every directive (play/pause/seek/track change) so
    // the speaker can tell a seek from clock drift.
    state: String,
    position_seconds: f64,
    volume: f32,
    quality: String,
    preview: bool,
    playback_seq: u64,
}

impl Player {
    fn run(mut self, rx: std::sync::mpsc::Receiver<PlayerCmd>) {
        let mut last_heartbeat = Instant::now();
        loop {
            match rx.recv_timeout(Duration::from_millis(20)) {
                Ok(cmd) => {
                    self.handle(cmd);
                    last_heartbeat = Instant::now();
                }
                Err(std::sync::mpsc::RecvTimeoutError::Timeout) => {}
                Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => return,
            }
            if last_heartbeat.elapsed() >= Duration::from_millis(200) {
                self.heartbeat();
                last_heartbeat = Instant::now();
            }
        }
    }

    fn handle(&mut self, cmd: PlayerCmd) {
        match cmd {
            PlayerCmd::PlayTracks(tracks, index, gen) => {
                if gen < self.queue_gen {
                    return; // superseded by a newer queue before it landed
                }
                self.queue_gen = gen;
                self.failed.clear();
                self.clear_mode();
                self.queue_tracks = tracks.clone();
                self.queue.replace(tracks, index);
                self.load_current();
                self.heartbeat();
            }
            PlayerCmd::PlayIndex(index) => {
                // Jump inside the live queue (a click on a queue row).
                // Unlike PlayTracks this keeps everything about the
                // current queue — above all a radio mode and its
                // refill state — so an endless queue stays endless.
                if index < self.queue.len() {
                    self.starved = false;
                    if index != self.queue.index() {
                        let pos_ms =
                            (self.position_seconds * 1000.0) as i64;
                        self.note_departed(pos_ms);
                        let tracks = self.queue_tracks.clone();
                        self.queue.replace(tracks, index);
                    }
                    self.load_current();
                    self.maybe_refill();
                    self.heartbeat();
                }
            }
            PlayerCmd::PlayModeTracks(tracks, mode_name, source, gen) => {
                if gen < self.queue_gen {
                    return; // superseded by a newer queue before it landed
                }
                self.queue_gen = gen;
                self.failed.clear();
                self.clear_mode();
                self.mode_name = mode_name;
                self.mode_source = Some(source);
                self.queue_tracks = tracks.clone();
                self.queue.replace(tracks, 0);
                self.load_current();
                self.maybe_refill();
                self.heartbeat();
            }
            PlayerCmd::PlayQuery(query, gen) => {
                self.clear_mode();
                let settings = self.shared.settings_snapshot();
                let tx = self.shared.cmd_tx.clone();
                std::thread::spawn(move || {
                    let session = Session::new(settings);
                    match search_tracks(&session, &query) {
                        Ok(tracks) if !tracks.is_empty() => {
                            let _ = tx.send(PlayerCmd::PlayTracks(tracks, 0, gen));
                        }
                        Ok(_) => eprintln!("[svc] search {query:?}: no results"),
                        Err(err) => eprintln!("[svc] search {query:?} failed: {err}"),
                    }
                });
            }
            PlayerCmd::Next => {
                let pos_ms = (self.position_seconds * 1000.0) as i64;
                self.note_departed(pos_ms);
                if self
                    .queue
                    .advance_playable(|id| self.failed.contains(id))
                    .is_some()
                {
                    self.load_current();
                    self.maybe_refill();
                } else {
                    self.on_queue_exhausted();
                }
            }
            PlayerCmd::Prev => {
                if self.queue.rewind().is_some() {
                    self.load_current();
                }
            }
            PlayerCmd::Pause => {
                if self.state == "playing" || self.state == "loading" {
                    self.state = "paused".to_string();
                    self.playback_seq += 1;
                }
                self.heartbeat();
            }
            PlayerCmd::Resume => {
                if self.state == "paused" {
                    self.state = "playing".to_string();
                    self.playback_seq += 1;
                }
                self.heartbeat();
            }
            PlayerCmd::Toggle => {
                if self.state == "playing" || self.state == "loading" {
                    self.state = "paused".to_string();
                } else if self.state == "paused" {
                    self.state = "playing".to_string();
                }
                self.playback_seq += 1;
                self.heartbeat();
            }
            PlayerCmd::StopPlayback => {
                self.load_gen.fetch_add(1, Ordering::SeqCst);
                self.loading = false;
                self.clear_mode();
                self.state = "stopped".to_string();
                self.position_seconds = 0.0;
                self.playback_seq += 1;
                self.heartbeat();
            }
            PlayerCmd::Seek(seconds) => {
                self.position_seconds = seconds.max(0.0);
                self.playback_seq += 1;
                self.heartbeat();
            }
            PlayerCmd::SetVolume(v) => {
                self.volume = v.clamp(0.0, 1.0);
                self.heartbeat();
            }
            PlayerCmd::TrackReady(track_id, quality, preview) => {
                if self.queue.current().is_some_and(|t| t.id == track_id) {
                    self.quality = quality;
                    self.preview = preview;
                    self.loading = false;
                    if self.state == "loading" {
                        self.state = "playing".to_string();
                    }
                }
                self.heartbeat();
            }
            PlayerCmd::Finished(gen, track_id) => {
                // The speaker's clock reached the end of the track.
                // Generation + track handshake: a stale report from
                // a queue the user already left must not advance
                // the new one.
                if gen == self.queue_gen
                    && self.queue.current().is_some_and(|t| t.id == track_id)
                {
                    let finished_ms = self
                        .queue
                        .current()
                        .map(|t| t.duration_seconds * 1000)
                        .unwrap_or(0);
                    self.note_departed(finished_ms);
                    if self
                        .queue
                        .advance_playable(|id| self.failed.contains(id))
                        .is_some()
                    {
                        self.load_current();
                        self.maybe_refill();
                    } else {
                        self.on_queue_exhausted();
                    }
                    self.heartbeat();
                }
            }
            PlayerCmd::ReportPosition(gen, track_id, position) => {
                if gen == self.queue_gen
                    && self.queue.current().is_some_and(|t| t.id == track_id)
                {
                    self.position_seconds = position.max(0.0);
                }
            }
            PlayerCmd::LoadFailed(track_id) => {
                self.loading = false;
                self.failed.insert(track_id);
                if self
                    .queue
                    .advance_playable(|id| self.failed.contains(id))
                    .is_some()
                {
                    self.load_current();
                    self.maybe_refill();
                } else {
                    self.on_queue_exhausted();
                }
            }
            PlayerCmd::AppendModeTracks(batch, gen) => {
                if gen != self.mode_gen || self.mode_source.is_none() {
                    return; // stale refill from a queue the user already left
                }
                self.refill_in_flight = false;
                self.mode_source = Some(batch.source);
                let known: HashSet<&str> = self
                    .queue_tracks
                    .iter()
                    .map(|t| t.id.as_str())
                    .chain(self.played.iter().map(|p| p.media_id.as_str()))
                    .collect();
                let fresh: Vec<TrackItem> = batch
                    .tracks
                    .into_iter()
                    .filter(|t| !known.contains(t.id.as_str()))
                    .collect();
                if fresh.is_empty() {
                    // The server has nothing new for this mode: if the
                    // queue already ran dry, the radio really ends here.
                    if self.starved {
                        self.starved = false;
                        self.loading = false;
                        self.state = "stopped".to_string();
                        self.playback_seq += 1;
                    }
                    return;
                }
                self.spawn_cache_batch(&fresh);
                self.queue.append(fresh.clone());
                self.queue_tracks.extend(fresh);
                if self.starved {
                    self.starved = false;
                    if self
                        .queue
                        .advance_playable(|id| self.failed.contains(id))
                        .is_some()
                    {
                        self.load_current();
                    } else {
                        self.loading = false;
                        self.state = "stopped".to_string();
                        self.playback_seq += 1;
                    }
                }
                self.maybe_refill();
                self.heartbeat();
            }
            PlayerCmd::ModeRefillFailed(gen) => {
                if gen == self.mode_gen {
                    self.refill_in_flight = false;
                    if self.starved {
                        self.starved = false;
                        self.loading = false;
                        self.state = "stopped".to_string();
                        self.playback_seq += 1;
                    }
                }
            }
        }
    }

    /// Leaving a recommendation mode (plain queue, search, or stop):
    /// drop the refill state and invalidate any refill in flight.
    fn clear_mode(&mut self) {
        self.mode_gen += 1;
        self.mode_name.clear();
        self.mode_source = None;
        self.played.clear();
        self.refill_in_flight = false;
        self.starved = false;
    }

    /// Record the track being left (finished or skipped) so the
    /// recommendation server can continue without repeats.
    fn note_departed(&mut self, played_ms: i64) {
        if self.mode_source.is_none() {
            return;
        }
        let Some(track) = self.queue.current().cloned() else {
            return;
        };
        self.played.insert(
            0,
            MediaPlayed::played(
                track.id,
                "track".to_string(),
                track.duration_seconds,
                played_ms,
            ),
        );
        self.played.truncate(30);
    }

    fn remaining_after_current(&self) -> usize {
        self.queue.len().saturating_sub(self.queue.index() + 1)
    }

    /// Keep a radio queue topped up, mirroring the official player's
    /// autoLoadMore: once the current track has at most two tracks
    /// behind it (the fourth track of a fresh six-track batch), fetch
    /// the next batch in the background. Appended tracks are cached
    /// on arrival, so stepping into them is seamless.
    fn maybe_refill(&mut self) {
        const REFILL_REMAINING: usize = 2;
        if self.refill_in_flight || self.remaining_after_current() > REFILL_REMAINING {
            return;
        }
        let Some(source) = self.mode_source.clone() else {
            return;
        };
        if !source.has_more {
            return;
        }
        // The current track heads played_media, like the official
        // client reports it; departed tracks follow, newest first.
        let mut played = Vec::new();
        if let Some(track) = self.queue.current().cloned() {
            let played_ms = (self.position_seconds * 1000.0) as i64;
            played.push(MediaPlayed::played(
                track.id,
                "track".to_string(),
                track.duration_seconds,
                played_ms,
            ));
        }
        played.extend(self.played.iter().cloned());
        let gen = self.mode_gen;
        let settings = self.shared.settings_snapshot();
        let tx = self.shared.cmd_tx.clone();
        self.refill_in_flight = true;
        std::thread::spawn(move || {
            let session = Session::new(settings);
            match library::recommended_append(&session, &source, &played) {
                Ok(batch) => {
                    let _ = tx.send(PlayerCmd::AppendModeTracks(batch, gen));
                }
                Err(err) => {
                    eprintln!("[svc] mode refill failed: {err}");
                    let _ = tx.send(PlayerCmd::ModeRefillFailed(gen));
                }
            }
        });
    }

    /// The queue ran out. In a recommendation mode that is not the
    /// end: hold (status reads as loading) while a refill lands and
    /// resume into it. Anything else stops as before.
    fn on_queue_exhausted(&mut self) {
        if self.mode_source.as_ref().is_some_and(|s| s.has_more) {
            self.starved = true;
            self.loading = true;
            self.maybe_refill();
            if self.refill_in_flight {
                return;
            }
        }
        self.loading = false;
        self.state = "stopped".to_string();
        self.position_seconds = 0.0;
        self.playback_seq += 1;
    }

    /// Download a freshly appended batch in the background so
    /// stepping into it later is instant.
    fn spawn_cache_batch(&self, tracks: &[TrackItem]) {
        let settings = self.shared.settings_snapshot();
        let shared = self.shared.clone();
        let tracks = tracks.to_vec();
        std::thread::spawn(move || {
            let session = Session::new(settings);
            let vip = shared.vip(&session);
            for track in &tracks {
                match session.download_to_cache(track, vip) {
                    Ok(_) => eprintln!("[svc] cached refill: {} - {}", track.title, track.artist),
                    Err(err) => {
                        eprintln!("[svc] refill cache {} failed: {err}", track.id)
                    }
                }
            }
        });
    }

    /// Point the speaker at the current track: reset position,
    /// bump the directive sequence, and prepare whole-track MP3s
    /// (current first, then upcoming) in the background so the
    /// speaker's download and next-track prefetch are pure LAN
    /// transfers. Playback itself happens on the speaker.
    fn load_current(&mut self) {
        let Some(track) = self.queue.current().cloned() else {
            self.state = "stopped".to_string();
            self.position_seconds = 0.0;
            self.playback_seq += 1;
            return;
        };
        self.position_seconds = 0.0;
        self.state = "loading".to_string();
        self.loading = true;
        self.playback_seq += 1;
        let idx = self.queue.index();
        let upcoming: Vec<TrackItem> = self
            .queue_tracks
            .iter()
            .skip(idx + 1)
            .take(3)
            .cloned()
            .collect();
        let gen = self.load_gen.fetch_add(1, Ordering::SeqCst) + 1;
        let settings = self.shared.settings_snapshot();
        let shared = self.shared.clone();
        let tx = self.shared.cmd_tx.clone();
        let load_gen = self.load_gen.clone();
        std::thread::spawn(move || {
            let started = Instant::now();
            let session = Session::new(settings);
            let cached = session.cached_track(&track.id);
            let hit = cached.is_some();
            let result = match cached {
                Some(cached) => Ok(cached),
                None => {
                    let vip = shared.vip(&session);
                    session.download_to_cache(&track, vip)
                }
            };
            match result {
                Ok(cached) => {
                    // Transcode now so /track.mp3 is a plain file
                    // transfer when the speaker asks.
                    match track_mp3(&shared, &track.id) {
                        Ok((bytes, _, _)) => eprintln!(
                            "[svc] load {} cache={} mp3={}B in {}ms",
                            track.id,
                            hit,
                            bytes.len(),
                            started.elapsed().as_millis()
                        ),
                        Err(err) => eprintln!("[svc] transcode {} failed: {err}", track.id),
                    }
                    if load_gen.load(Ordering::SeqCst) == gen {
                        let _ = tx.send(PlayerCmd::TrackReady(
                            track.id.clone(),
                            cached.quality.clone(),
                            cached.preview,
                        ));
                    }
                    for next_track in &upcoming {
                        if load_gen.load(Ordering::SeqCst) != gen {
                            break;
                        }
                        if !session.is_cached(&next_track.id) {
                            let vip = shared.vip(&session);
                            if let Err(err) = session.download_to_cache(next_track, vip) {
                                eprintln!("[svc] prefetch {} failed: {err}", next_track.id);
                                continue;
                            }
                        }
                        match track_mp3(&shared, &next_track.id) {
                            Ok(_) => eprintln!(
                                "[svc] prefetched mp3: {} - {}",
                                next_track.title, next_track.artist
                            ),
                            Err(err) => {
                                eprintln!("[svc] prefetch transcode {} failed: {err}", next_track.id)
                            }
                        }
                    }
                }
                Err(err) => {
                    eprintln!("[svc] download {} failed: {err}", track.id);
                    let _ = tx.send(PlayerCmd::LoadFailed(track.id.clone()));
                }
            }
        });
    }

    fn heartbeat(&mut self) {
        let mut status = self.shared.status.lock().unwrap();
        status.logged_in = self.shared.logged_in();
        status.state = self.state.clone();
        status.track = self.queue.current().cloned();
        status.position_seconds = self.position_seconds;
        status.duration_seconds = self
            .queue
            .current()
            .map(|t| t.duration_seconds as f64)
            .unwrap_or(0.0);
        status.volume = self.volume;
        status.quality = self.quality.clone();
        status.preview = self.preview;
        status.queue_index = self.queue.index();
        status.queue_len = self.queue.len();
        status.queue = self.queue_tracks.clone();
        status.mode_name = self.mode_name.clone();
        status.queue_gen = self.queue_gen;
        status.playback_seq = self.playback_seq;
        status.error = String::new();
    }
}

// ---------------------------------------------------------------------------
// HTTP layer
// ---------------------------------------------------------------------------

#[derive(Deserialize)]
struct SeekRequest {
    position_seconds: f64,
}

#[derive(Deserialize)]
struct PlayIndexRequest {
    index: usize,
}

#[derive(Deserialize)]
struct PlayModeRequest {
    mode: Option<String>,
}

#[derive(Deserialize)]
struct PlayRequest {
    tracks: Option<Vec<TrackItem>>,
    index: Option<usize>,
    query: Option<String>,
}

#[derive(Deserialize)]
struct VolumeRequest {
    value: f32,
}

fn json_response(status: u16, value: serde_json::Value) -> tiny_http::Response<std::io::Cursor<Vec<u8>>> {
    let body = serde_json::to_vec(&value).unwrap_or_default();
    tiny_http::Response::from_data(body)
        .with_status_code(status)
        .with_header(
            tiny_http::Header::from_bytes(&b"Content-Type"[..], &b"application/json; charset=utf-8"[..])
                .unwrap(),
        )
        .with_header(
            tiny_http::Header::from_bytes(&b"Access-Control-Allow-Origin"[..], &b"*"[..]).unwrap(),
        )
}

fn read_body(req: &mut tiny_http::Request) -> String {
    let mut s = String::new();
    let _ = req.as_reader().take(1 << 20).read_to_string(&mut s);
    s
}

fn start_login(shared: &Arc<Shared>) -> Result<serde_json::Value, String> {
    let settings = shared.settings_snapshot();
    let session = Session::new(settings);
    let created = session
        .create_qr_login()
        .map_err(|err| format!("创建二维码失败: {err}"))?;
    {
        let mut login = shared.login.lock().unwrap();
        login.phase = "waiting".to_string();
        login.message = String::new();
        login.need_second_verify = false;
        login.qr_image = created.qr_image.clone();
        login.scan_url = created.scan_url.clone();
    }
    // Poll in the background at the rate-limit-safe 6 s cadence the
    // upstream login_probe established (3 s polling trips
    // error_code=7 and can drop the confirm handshake).
    let shared2 = shared.clone();
    let token = created.token.clone();
    std::thread::spawn(move || {
        let session = Session::new(shared2.settings_snapshot());
        for _ in 0..28 {
            std::thread::sleep(Duration::from_secs(6));
            match session.check_qr_login(&token) {
                Ok(progress) => {
                    let mut login = shared2.login.lock().unwrap();
                    login.message = progress.message.clone();
                    login.need_second_verify = progress.need_second_verify;
                    match progress.status {
                        LoginStatus::Waiting => login.phase = "waiting".to_string(),
                        LoginStatus::Scanned => login.phase = "scanned".to_string(),
                        LoginStatus::Expired => {
                            login.phase = "expired".to_string();
                            return;
                        }
                        LoginStatus::Failed => {
                            login.phase = "failed".to_string();
                            return;
                        }
                        LoginStatus::Success => {
                            if progress.is_finished() {
                                drop(login);
                                let mut settings = shared2.settings.lock().unwrap();
                                match settings.apply_login_cookie(&progress.cookie) {
                                    Ok(()) => {
                                        let mut login = shared2.login.lock().unwrap();
                                        login.phase = "success".to_string();
                                        eprintln!("[svc] QR login succeeded; cookie persisted");
                                    }
                                    Err(err) => {
                                        let mut login = shared2.login.lock().unwrap();
                                        login.phase = "failed".to_string();
                                        login.message = format!("保存 Cookie 失败: {err}");
                                    }
                                }
                                return;
                            }
                            login.phase = "scanned".to_string();
                        }
                    }
                }
                Err(err) => {
                    eprintln!("[svc] QR poll failed: {err}");
                    if err.to_string().contains("过期") {
                        let mut login = shared2.login.lock().unwrap();
                        login.phase = "expired".to_string();
                        return;
                    }
                }
            }
        }
        let mut login = shared2.login.lock().unwrap();
        if login.phase == "waiting" || login.phase == "scanned" {
            login.phase = "expired".to_string();
        }
    });
    Ok(serde_json::json!({
        "qr_image": created.qr_image,
        "scan_url": created.scan_url,
        "expire_time": created.expire_time,
    }))
}


/// Whole-track MP3 for the speaker's in-memory player.
///
/// The source cache is AAC/m4a (~3 MB); the speaker has no AAC
/// decoder but decodes MP3 in pure Go, so transcode once here
/// (48 kHz stereo, matching the speaker sink exactly) and cache
/// the MP3 next to the source cache. A 3-4 MB file crosses the
/// LAN in about a second; after that playback is immune to the
/// Wi-Fi stalls that made the real-time PCM stream stutter.
fn track_mp3(shared: &Arc<Shared>, track_id: &str) -> Result<(Vec<u8>, String, bool), String> {
    if track_id.trim().is_empty() {
        return Err("missing id".to_string());
    }
    let session = Session::new(shared.settings_snapshot());
    let cached = match session.cached_track(track_id) {
        Some(cached) => cached,
        None => {
            // Only queue tracks can be fetched on demand: download
            // needs the full TrackItem, which /status queue holds.
            let track = shared
                .status
                .lock()
                .unwrap()
                .queue
                .iter()
                .find(|t| t.id == track_id)
                .cloned()
                .ok_or_else(|| format!("track {track_id} not in queue and not cached"))?;
            let vip = shared.vip(&session);
            session
                .download_to_cache(&track, vip)
                .map_err(|err| format!("download {track_id} failed: {err}"))?
        }
    };
    // Serialize transcodes: current track first, prefetch after;
    // a duplicate request waits, then hits the finished MP3.
    let _guard = shared.transcode_lock.lock().unwrap();
    let mp3_dir = cached
        .path
        .parent()
        .and_then(|audio| audio.parent())
        .map(|cache| cache.join("mp3"))
        .ok_or_else(|| "bad cache path".to_string())?;
    std::fs::create_dir_all(&mp3_dir).map_err(|err| format!("mkdir mp3 cache: {err}"))?;
    let safe_id: String = track_id
        .chars()
        .map(|c| if c.is_ascii_alphanumeric() { c } else { '_' })
        .collect();
    let mp3_path = mp3_dir.join(format!("{safe_id}-128k.mp3"));
    let fresh = match (
        std::fs::metadata(&mp3_path).and_then(|m| m.modified()),
        std::fs::metadata(&cached.path).and_then(|m| m.modified()),
    ) {
        (Ok(mp3_at), Ok(src_at)) => mp3_at >= src_at,
        _ => false,
    };
    if !fresh {
        let tmp_path = mp3_dir.join(format!("{safe_id}-128k.mp3.tmp"));
        let started = Instant::now();
        let output = std::process::Command::new("ffmpeg")
            .args([
                "-v", "error", "-y", "-i",
            ])
            .arg(&cached.path)
            .args([
                "-vn", "-codec:a", "libmp3lame", "-b:a", "128k",
                "-ar", "48000", "-ac", "2", "-f", "mp3",
            ])
            .arg(&tmp_path)
            .output()
            .map_err(|err| format!("run ffmpeg (is it installed?): {err}"))?;
        if !output.status.success() {
            let _ = std::fs::remove_file(&tmp_path);
            return Err(format!(
                "ffmpeg transcode {track_id} failed: {}",
                String::from_utf8_lossy(&output.stderr).trim()
            ));
        }
        std::fs::rename(&tmp_path, &mp3_path)
            .map_err(|err| format!("store mp3 cache: {err}"))?;
        eprintln!(
            "[svc] transcoded {} to mp3 in {}ms",
            track_id,
            started.elapsed().as_millis()
        );
    }
    let bytes = std::fs::read(&mp3_path).map_err(|err| format!("read mp3 cache: {err}"))?;
    Ok((bytes, cached.quality.clone(), cached.preview))
}

fn handle_request(shared: &Arc<Shared>, mut req: tiny_http::Request) {
    let method = req.method().as_str().to_uppercase();
    let url = req.url().to_string();
    let (path, query) = match url.split_once('?') {
        Some((p, q)) => (p.to_string(), q.to_string()),
        None => (url.clone(), String::new()),
    };

    if method == "OPTIONS" {
        let resp = tiny_http::Response::empty(204).with_header(
            tiny_http::Header::from_bytes(&b"Access-Control-Allow-Origin"[..], &b"*"[..]).unwrap(),
        );
        let _ = req.respond(resp);
        return;
    }


    if method == "GET" && path == "/track.mp3" {
        let id = query
            .split('&')
            .find_map(|kv| kv.strip_prefix("id="))
            .map(|v| percent_decode(v.as_bytes()))
            .unwrap_or_default();
        match track_mp3(shared, &id) {
            Ok((bytes, quality, preview)) => {
                let len = bytes.len();
                let resp = tiny_http::Response::new(
                    tiny_http::StatusCode(200),
                    vec![
                        tiny_http::Header::from_bytes(&b"Content-Type"[..], &b"audio/mpeg"[..])
                            .unwrap(),
                        tiny_http::Header::from_bytes(
                            &b"X-Track-Id"[..],
                            id.as_bytes(),
                        )
                        .unwrap(),
                        tiny_http::Header::from_bytes(
                            &b"X-Quality"[..],
                            quality.as_bytes(),
                        )
                        .unwrap_or_else(|_| {
                            tiny_http::Header::from_bytes(&b"X-Quality"[..], &b"unknown"[..])
                                .unwrap()
                        }),
                        tiny_http::Header::from_bytes(
                            &b"X-Preview"[..],
                            if preview { &b"1"[..] } else { &b"0"[..] },
                        )
                        .unwrap(),
                        tiny_http::Header::from_bytes(
                            &b"Access-Control-Allow-Origin"[..],
                            &b"*"[..],
                        )
                        .unwrap(),
                    ],
                    std::io::Cursor::new(bytes),
                    Some(len),
                    None,
                );
                let _ = req.respond(resp);
            }
            Err(msg) => {
                let _ = req.respond(json_response(
                    502,
                    serde_json::json!({"error": msg}),
                ));
            }
        }
        return;
    }

    let resp = match (method.as_str(), path.as_str()) {
        ("GET", "/health") => json_response(
            200,
            serde_json::json!({"ok": true, "logged_in": shared.logged_in()}),
        ),
        ("POST", "/login/qr") => match start_login(shared) {
            Ok(v) => json_response(200, v),
            Err(msg) => json_response(502, serde_json::json!({"error": msg})),
        },
        ("GET", "/login/status") => {
            let login = shared.login.lock().unwrap();
            json_response(
                200,
                serde_json::json!({
                    "phase": login.phase,
                    "message": login.message,
                    "need_second_verify": login.need_second_verify,
                    "logged_in": shared.logged_in(),
                }),
            )
        }
        ("GET", "/search") => {
            let q = query
                .split('&')
                .find_map(|kv| kv.strip_prefix("q="))
                .map(|v| {
                    v.replace('+', " ")
                        .bytes()
                        .collect::<Vec<u8>>()
                })
                .map(|b| percent_decode(&b))
                .unwrap_or_default();
            if q.trim().is_empty() {
                json_response(400, serde_json::json!({"error": "missing q"}))
            } else {
                let session = Session::new(shared.settings_snapshot());
                match search_tracks(&session, &q) {
                    Ok(tracks) => {
                        // The top hit is the likeliest click; pull it
                        // into cache while the user reads the list.
                        if let Some(first) = tracks.first().cloned() {
                            let shared2 = shared.clone();
                            std::thread::spawn(move || {
                                let session =
                                    Session::new(shared2.settings_snapshot());
                                if !session.is_cached(&first.id) {
                                    let vip = shared2.vip(&session);
                                    let _ =
                                        session.download_to_cache(&first, vip);
                                }
                            });
                        }
                        json_response(200, serde_json::json!({"tracks": tracks}))
                    }
                    Err(err) => {
                        json_response(502, serde_json::json!({"error": format!("搜索失败: {err}")}))
                    }
                }
            }
        }
        ("GET", "/modes") => {
            let session = Session::new(shared.settings_snapshot());
            match library::scene_modes(&session) {
                Ok(modes) => json_response(200, serde_json::json!({"modes": modes})),
                Err(err) => {
                    json_response(502, serde_json::json!({"error": format!("读取听歌模式失败: {err}")}))
                }
            }
        }
        ("GET", "/lyrics") => {
            let id_param = query
                .split('&')
                .find_map(|kv| kv.strip_prefix("id="))
                .map(|v| percent_decode(v.as_bytes()))
                .unwrap_or_default();
            let current = shared.status.lock().unwrap().track.clone();
            let track = if !id_param.trim().is_empty() {
                TrackItem { id: id_param, ..Default::default() }
            } else if let Some(t) = current {
                t
            } else {
                TrackItem::default()
            };
            if track.id.trim().is_empty() {
                json_response(200, serde_json::json!({"track_id": "", "lines": []}))
            } else {
                let session = Session::new(shared.settings_snapshot());
                match session.lyrics(&track) {
                    Ok(lines) => {
                        let items: Vec<serde_json::Value> = lines
                            .iter()
                            .map(|l| serde_json::json!({"time": l.start_seconds(), "text": l.text()}))
                            .collect();
                        json_response(200, serde_json::json!({"track_id": track.id, "lines": items}))
                    }
                    Err(err) => {
                        json_response(502, serde_json::json!({"error": format!("获取歌词失败: {err}")}))
                    }
                }
            }
        }
        ("POST", "/play_mode") => {
            let body = read_body(&mut req);
            let mode_req: PlayModeRequest = serde_json::from_str(&body).unwrap_or(PlayModeRequest { mode: None });
            let requested = mode_req.mode.unwrap_or_default().trim().to_string();
            let session = Session::new(shared.settings_snapshot());

            let lower = requested.to_lowercase();
            let is_default_rec = requested.is_empty()
                || requested == "推荐"
                || requested == "个性推荐"
                || requested == "每日推荐"
                || requested == "推荐模式"
                || lower == "recommend"
                || lower == "radio";

            if is_default_rec {
                match library::recommended_start(&session, &[]) {
                    Ok(rec) => {
                        let count = rec.tracks.len();
                        let gen = shared.claim_queue_gen();
                        let _ = shared.cmd_tx.send(PlayerCmd::PlayModeTracks(rec.tracks, "个性推荐".to_string(), rec.source, gen));
                        json_response(200, serde_json::json!({"ok": true, "mode": "个性推荐", "count": count, "queue_gen": gen}))
                    }
                    Err(err) => json_response(502, serde_json::json!({"error": format!("加载推荐失败: {err}")})),
                }
            } else {
                match library::scene_modes(&session) {
                    Ok(modes) => {
                        let matched = modes
                            .iter()
                            .find(|m| m.text.eq_ignore_ascii_case(&requested) || m.sub_queue_type.eq_ignore_ascii_case(&requested))
                            .or_else(|| {
                                modes.iter().find(|m| {
                                    let mt = m.text.to_lowercase();
                                    let ms = m.sub_queue_type.to_lowercase();
                                    mt.contains(&lower) || lower.contains(&mt) || (!ms.is_empty() && (ms.contains(&lower) || lower.contains(&ms)))
                                })
                            })
                            .cloned();
                        match matched {
                            Some(scene) => {
                                let name = scene.text.clone();
                                match library::recommended_scene_start(&session, scene, &[]) {
                                    Ok(rec) => {
                                        let count = rec.tracks.len();
                                        let gen = shared.claim_queue_gen();
                                        let _ = shared.cmd_tx.send(PlayerCmd::PlayModeTracks(rec.tracks, name.clone(), rec.source, gen));
                                        json_response(200, serde_json::json!({"ok": true, "mode": name, "count": count, "queue_gen": gen}))
                                    }
                                    Err(err) => json_response(502, serde_json::json!({"error": format!("启动模式失败: {err}")})),
                                }
                            }
                            None => json_response(404, serde_json::json!({"error": format!("未找到匹配的听歌模式: {requested}")})),
                        }
                    }
                    Err(err) => json_response(502, serde_json::json!({"error": format!("读取听歌模式失败: {err}")})),
                }
            }
        }
        ("POST", "/play") => {
            let body = read_body(&mut req);
            match serde_json::from_str::<PlayRequest>(&body) {
                Ok(play) => {
                    if let Some(tracks) = play.tracks {
                        if tracks.is_empty() {
                            json_response(400, serde_json::json!({"error": "empty tracks"}))
                        } else {
                            let gen = shared.claim_queue_gen();
                            let _ = shared
                                .cmd_tx
                                .send(PlayerCmd::PlayTracks(tracks, play.index.unwrap_or(0), gen));
                            json_response(200, serde_json::json!({"ok": true, "queue_gen": gen}))
                        }
                    } else if let Some(query) = play.query {
                        let gen = shared.claim_queue_gen();
                        let _ = shared.cmd_tx.send(PlayerCmd::PlayQuery(query, gen));
                        json_response(200, serde_json::json!({"ok": true, "queue_gen": gen}))
                    } else {
                        json_response(400, serde_json::json!({"error": "need tracks or query"}))
                    }
                }
                Err(err) => json_response(400, serde_json::json!({"error": format!("bad json: {err}")})),
            }
        }
        ("POST", "/pause") => {
            let _ = shared.cmd_tx.send(PlayerCmd::Pause);
            json_response(200, serde_json::json!({"ok": true}))
        }
        ("POST", "/resume") => {
            let _ = shared.cmd_tx.send(PlayerCmd::Resume);
            json_response(200, serde_json::json!({"ok": true}))
        }
        ("POST", "/toggle") => {
            let _ = shared.cmd_tx.send(PlayerCmd::Toggle);
            json_response(200, serde_json::json!({"ok": true}))
        }
        ("POST", "/stop") => {
            let _ = shared.cmd_tx.send(PlayerCmd::StopPlayback);
            json_response(200, serde_json::json!({"ok": true}))
        }
        ("POST", "/next") => {
            let _ = shared.cmd_tx.send(PlayerCmd::Next);
            json_response(200, serde_json::json!({"ok": true}))
        }
        ("POST", "/prev") => {
            let _ = shared.cmd_tx.send(PlayerCmd::Prev);
            json_response(200, serde_json::json!({"ok": true}))
        }
        ("POST", "/play_index") => {
            let body = read_body(&mut req);
            match serde_json::from_str::<PlayIndexRequest>(&body) {
                Ok(p) => {
                    let _ = shared.cmd_tx.send(PlayerCmd::PlayIndex(p.index));
                    json_response(200, serde_json::json!({"ok": true}))
                }
                Err(err) => json_response(400, serde_json::json!({"error": format!("bad json: {err}")})),
            }
        }
        ("POST", "/seek") => {
            let body = read_body(&mut req);
            match serde_json::from_str::<SeekRequest>(&body) {
                Ok(s) => {
                    let _ = shared.cmd_tx.send(PlayerCmd::Seek(s.position_seconds));
                    json_response(200, serde_json::json!({"ok": true}))
                }
                Err(err) => json_response(400, serde_json::json!({"error": format!("bad json: {err}")})),
            }
        }
        ("POST", "/volume") => {
            let body = read_body(&mut req);
            match serde_json::from_str::<VolumeRequest>(&body) {
                Ok(v) => {
                    let _ = shared.cmd_tx.send(PlayerCmd::SetVolume(v.value));
                    json_response(200, serde_json::json!({"ok": true}))
                }
                Err(err) => json_response(400, serde_json::json!({"error": format!("bad json: {err}")})),
            }
        }
        ("POST", "/playback/finished") => {
            let body = read_body(&mut req);
            #[derive(Deserialize)]
            struct FinishedRequest {
                queue_gen: u64,
                track_id: String,
            }
            match serde_json::from_str::<FinishedRequest>(&body) {
                Ok(f) => {
                    let _ = shared
                        .cmd_tx
                        .send(PlayerCmd::Finished(f.queue_gen, f.track_id));
                    json_response(200, serde_json::json!({"ok": true}))
                }
                Err(err) => {
                    json_response(400, serde_json::json!({"error": format!("bad json: {err}")}))
                }
            }
        }
        ("POST", "/playback/position") => {
            let body = read_body(&mut req);
            #[derive(Deserialize)]
            struct PositionRequest {
                queue_gen: u64,
                track_id: String,
                position_seconds: f64,
            }
            match serde_json::from_str::<PositionRequest>(&body) {
                Ok(p) => {
                    let _ = shared.cmd_tx.send(PlayerCmd::ReportPosition(
                        p.queue_gen,
                        p.track_id,
                        p.position_seconds,
                    ));
                    json_response(200, serde_json::json!({"ok": true}))
                }
                Err(err) => {
                    json_response(400, serde_json::json!({"error": format!("bad json: {err}")}))
                }
            }
        }
        ("GET", "/status") => {
            let status = shared.status.lock().unwrap().clone();
            json_response(200, serde_json::to_value(status).unwrap_or_default())
        }
        _ => json_response(404, serde_json::json!({"error": "not found"})),
    };
    let _ = req.respond(resp);
}

fn percent_decode(bytes: &[u8]) -> String {
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' && i + 2 < bytes.len() {
            let hex = |c: u8| -> Option<u8> {
                match c {
                    b'0'..=b'9' => Some(c - b'0'),
                    b'a'..=b'f' => Some(c - b'a' + 10),
                    b'A'..=b'F' => Some(c - b'A' + 10),
                    _ => None,
                }
            };
            if let (Some(h), Some(l)) = (hex(bytes[i + 1]), hex(bytes[i + 2])) {
                out.push(h * 16 + l);
                i += 3;
                continue;
            }
        }
        out.push(bytes[i]);
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

fn main() {
    let settings = Settings::load().merged_with_env();
    let volume = settings.volume.clamp(0.0, 1.0);

    let (cmd_tx, cmd_rx) = std::sync::mpsc::channel();
    let shared = Arc::new(Shared {
        settings: Mutex::new(settings),
        login: Mutex::new(LoginState {
            phase: "none".to_string(),
            ..Default::default()
        }),
        status: Mutex::new(ServiceStatus::default()),
        cmd_tx,
        vip_cache: Mutex::new(None),
        transcode_lock: Mutex::new(()),
        // Seeded from the clock so generations stay monotonic across
        // service restarts: a restarted service must never reissue a
        // generation the speaker already saw end.
        next_queue_gen: AtomicU64::new(
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|d| d.as_secs())
                .unwrap_or(0),
        ),
    });

    {
        let player = Player {
            shared: shared.clone(),
            queue: Queue::new(vec![]),
            queue_tracks: Vec::new(),
            queue_gen: 0,
            mode_name: String::new(),
            mode_source: None,
            mode_gen: 0,
            played: Vec::new(),
            refill_in_flight: false,
            starved: false,
            failed: HashSet::new(),
            load_gen: Arc::new(AtomicU64::new(0)),
            loading: false,
            state: "stopped".to_string(),
            position_seconds: 0.0,
            volume,
            quality: String::new(),
            preview: false,
            playback_seq: 0,
        };
        std::thread::Builder::new()
            .name("player".to_string())
            .spawn(move || player.run(cmd_rx))
            .expect("spawn player");
    }

    let port: u16 = std::env::var("SODAM_SVC_PORT")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(8377);
    let server = tiny_http::Server::http(format!("0.0.0.0:{port}")).expect("bind http");
    eprintln!("[svc] sodam-svc listening on 0.0.0.0:{port}");
    for request in server.incoming_requests() {
        let shared = shared.clone();
        std::thread::spawn(move || handle_request(&shared, request));
    }
}
