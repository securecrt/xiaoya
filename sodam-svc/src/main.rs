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
//!   GET  /stream.pcm    live PCM tap: 48 kHz stereo L16, chunked
//!
//! The speaker (xiaoya-ai) is the only intended client; the service
//! is meant to run on a trusted LAN (e.g. Docker on the home NUC).
//! Cookies and tokens are never logged.

use std::collections::{HashSet, VecDeque};
use std::io::Read;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::time::{Duration, Instant};

use libresoda::MediaPlayed;
use serde::{Deserialize, Serialize};
use sodam_core::library::{self, RecommendationSource, RecommendedBatch, SearchScope};
use sodam_core::login::LoginStatus;
use sodam_core::{PlaybackEngine, Queue, Session, Settings, TrackItem};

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
// PCM tap: the drainer pulls the rodio mixer in real time (the pull
// rate IS the playback clock) and fans samples out to stream clients
// through a shared ring. Slow clients drop samples, never block.
// ---------------------------------------------------------------------------

const SAMPLE_RATE: u64 = 48_000;
const RING_SAMPLES: usize = 48_000 * 2 * 8; // 8 s of stereo, interleaved

struct Tap {
    ring: Mutex<(VecDeque<i16>, u64)>, // (samples, total samples ever written)
    cond: Condvar,
    shutdown: AtomicBool,
}

impl Tap {
    fn new() -> Self {
        Self {
            ring: Mutex::new((VecDeque::with_capacity(RING_SAMPLES), 0)),
            cond: Condvar::new(),
            shutdown: AtomicBool::new(false),
        }
    }

    fn push(&self, samples: &[i16]) {
        let mut guard = self.ring.lock().unwrap();
        let (ring, total) = &mut *guard;
        ring.extend(samples.iter().copied());
        *total += samples.len() as u64;
        while ring.len() > RING_SAMPLES {
            ring.pop_front();
        }
        self.cond.notify_all();
    }

    /// Oldest sample index still retained.
    fn oldest(&self, total: u64, len: usize) -> u64 {
        total - len as u64
    }
}

struct TapReader {
    tap: Arc<Tap>,
    cursor: u64, // next sample index to deliver
}

impl Read for TapReader {
    fn read(&mut self, out: &mut [u8]) -> std::io::Result<usize> {
        if out.is_empty() {
            return Ok(0);
        }
        let mut guard = self.tap.ring.lock().unwrap();
        loop {
            if self.tap.shutdown.load(Ordering::Relaxed) {
                return Ok(0);
            }
            let (ring, total) = &*guard;
            let total = *total;
            let oldest = self.tap.oldest(total, ring.len());
            if self.cursor < oldest {
                self.cursor = oldest; // fell behind: skip to live data
            }
            if self.cursor < total {
                let start = (self.cursor - oldest) as usize;
                let avail = ring.len() - start;
                let want = (out.len() / 2).min(avail);
                for i in 0..want {
                    let s = ring[start + i];
                    out[2 * i] = (s & 0xff) as u8;
                    out[2 * i + 1] = ((s >> 8) & 0xff) as u8;
                }
                self.cursor += want as u64;
                return Ok(want * 2);
            }
            let (g, _) = self
                .tap
                .cond
                .wait_timeout(guard, Duration::from_millis(500))
                .unwrap();
            guard = g;
        }
    }
}

fn drainer(mut source: rodio::mixer::MixerSource, tap: Arc<Tap>) {
    // Pull ~1024 frames per step and pace by absolute deadlines so
    // long-run drift cannot accumulate.
    const FRAMES: usize = 1024;
    let step = Duration::from_secs_f64(FRAMES as f64 / SAMPLE_RATE as f64);
    let mut deadline = Instant::now();
    let mut chunk: Vec<i16> = Vec::with_capacity(FRAMES * 2);
    loop {
        chunk.clear();
        for _ in 0..FRAMES * 2 {
            // MixerSource yields None whenever no track source is
            // active (idle / between tracks): that is silence, and
            // the tap must keep emitting it so stream clients see a
            // continuous real-time PCM flow.
            let s = source.next().unwrap_or(0.0);
            let v = (s.clamp(-1.0, 1.0) * 32767.0) as i16;
            chunk.push(v);
        }
        tap.push(&chunk);
        deadline += step;
        let now = Instant::now();
        if deadline > now {
            std::thread::sleep(deadline - now);
        } else {
            deadline = now; // fell behind (stall): resync, don't burst
        }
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
    error: String,
}

struct Shared {
    settings: Mutex<Settings>,
    login: Mutex<LoginState>,
    status: Mutex<ServiceStatus>,
    cmd_tx: std::sync::mpsc::Sender<PlayerCmd>,
    tap: Arc<Tap>,
    next_queue_gen: AtomicU64,
    vip_cache: Mutex<Option<(bool, Instant)>>,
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
// Player: owns the queue + engine; blocking session work (search /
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
}

struct Player {
    shared: Arc<Shared>,
    engine: Arc<PlaybackEngine>,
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
    last_finished_seq: u64,
    loading: bool,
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
                            (self.engine.snapshot().position_seconds * 1000.0) as i64;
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
                let pos_ms = (self.engine.snapshot().position_seconds * 1000.0) as i64;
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
            PlayerCmd::Pause => self.engine.pause(),
            PlayerCmd::Resume => self.engine.play(),
            PlayerCmd::Toggle => {
                if self.engine.snapshot().playing {
                    self.engine.pause();
                } else {
                    self.engine.play();
                }
            }
            PlayerCmd::StopPlayback => {
                self.load_gen.fetch_add(1, Ordering::SeqCst);
                self.loading = false;
                self.clear_mode();
                self.engine.stop_and_forget();
            }
            PlayerCmd::Seek(seconds) => {
                self.engine.seek(seconds.max(0.0));
                self.heartbeat();
            }
            PlayerCmd::SetVolume(v) => self.engine.set_volume(v.clamp(0.0, 1.0)),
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
                        self.engine.stop_and_forget();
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
                        self.engine.stop_and_forget();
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
                        self.engine.stop_and_forget();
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
            let played_ms = (self.engine.snapshot().position_seconds * 1000.0) as i64;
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
        self.engine.stop_and_forget();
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

    fn load_current(&mut self) {
        let Some(track) = self.queue.current().cloned() else {
            self.engine.stop_and_forget();
            return;
        };
        // Prefetch the next few tracks, not just one: clicking any
        // of the upcoming queue rows should hit the local cache.
        let idx = self.queue.index();
        let upcoming: Vec<TrackItem> = self
            .queue_tracks
            .iter()
            .skip(idx + 1)
            .take(3)
            .cloned()
            .collect();
        let gen = self.load_gen.fetch_add(1, Ordering::SeqCst) + 1;
        self.loading = true;
        let settings = self.shared.settings_snapshot();
        let shared = self.shared.clone();
        let engine = self.engine.clone();
        let tx = self.shared.cmd_tx.clone();
        let load_gen = self.load_gen.clone();
        std::thread::spawn(move || {
            let started = Instant::now();
            let session = Session::new(settings);
            // Cache hit first, with no network at all: probing VIP
            // state before this check used to delay even songs that
            // were already on local disk.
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
                    if load_gen.load(Ordering::SeqCst) == gen {
                        eprintln!(
                            "[svc] load {} cache={} in {}ms",
                            track.id,
                            hit,
                            started.elapsed().as_millis()
                        );
                        engine.load(track, cached);
                    }
                    for next_track in &upcoming {
                        if load_gen.load(Ordering::SeqCst) != gen {
                            break;
                        }
                        if session.is_cached(&next_track.id) {
                            continue;
                        }
                        let vip = shared.vip(&session);
                        match session.download_to_cache(next_track, vip) {
                            Ok(_) => eprintln!(
                                "[svc] prefetched: {} - {}",
                                next_track.title, next_track.artist
                            ),
                            Err(err) => {
                                eprintln!("[svc] prefetch {} failed: {err}", next_track.id)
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
        let snap = self.engine.snapshot();
        if snap.finished_seq != self.last_finished_seq {
            self.last_finished_seq = snap.finished_seq;
            self.loading = false;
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
        }
        // "loading" must outrank "stopped": while a fresh queue's
        // first track is still downloading, the engine has no track
        // yet, and reporting "stopped" here makes the speaker tear
        // down its stream player before playback even starts.
        let state = if snap.playing {
            "playing"
        } else if self.loading {
            "loading"
        } else if snap.track_id.is_empty() {
            "stopped"
        } else {
            "paused"
        };
        let mut status = self.shared.status.lock().unwrap();
        status.logged_in = self.shared.logged_in();
        status.state = state.to_string();
        status.track = self.queue.current().cloned();
        status.position_seconds = snap.position_seconds;
        status.duration_seconds = snap.duration_seconds;
        status.volume = snap.volume;
        status.quality = snap.quality.clone();
        status.preview = snap.preview;
        status.queue_index = self.queue.index();
        status.queue_len = self.queue.len();
        status.queue = self.queue_tracks.clone();
        status.mode_name = self.mode_name.clone();
        status.queue_gen = self.queue_gen;
        status.error = snap.error.clone();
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
        ("GET", "/status") => {
            let status = shared.status.lock().unwrap().clone();
            json_response(200, serde_json::to_value(status).unwrap_or_default())
        }
        ("GET", "/stream.pcm") => {
            let (total, len) = {
                let guard = shared.tap.ring.lock().unwrap();
                (guard.1, guard.0.len())
            };
            // Start slightly behind the live edge so the client has
            // an immediate buffer to chew on. 100 ms is enough for
            // the speaker's aplay buffer; the old 500 ms was pure
            // added silence in front of every fresh stream.
            let start = total.saturating_sub(len.min(9_600) as u64);
            let reader = TapReader {
                tap: shared.tap.clone(),
                cursor: start,
            };
            let resp = tiny_http::Response::new(
                tiny_http::StatusCode(200),
                vec![
                    tiny_http::Header::from_bytes(
                        &b"Content-Type"[..],
                        &b"audio/L16; rate=48000; channels=2"[..],
                    )
                    .unwrap(),
                    tiny_http::Header::from_bytes(&b"Cache-Control"[..], &b"no-cache"[..]).unwrap(),
                    tiny_http::Header::from_bytes(&b"Access-Control-Allow-Origin"[..], &b"*"[..])
                        .unwrap(),
                ],
                reader,
                None,
                None,
            );
            let _ = req.respond(resp);
            return;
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

    let (mixer, source) = rodio::mixer::mixer(
        std::num::NonZero::new(2).unwrap(),
        std::num::NonZero::new(SAMPLE_RATE as u32).unwrap(),
    );
    let tap = Arc::new(Tap::new());
    {
        let tap = tap.clone();
        std::thread::Builder::new()
            .name("pcm-drainer".to_string())
            .spawn(move || drainer(source, tap))
            .expect("spawn drainer");
    }
    let engine = Arc::new(PlaybackEngine::with_shared_mixer(volume, mixer));

    let (cmd_tx, cmd_rx) = std::sync::mpsc::channel();
    let shared = Arc::new(Shared {
        settings: Mutex::new(settings),
        login: Mutex::new(LoginState {
            phase: "none".to_string(),
            ..Default::default()
        }),
        status: Mutex::new(ServiceStatus::default()),
        cmd_tx,
        tap,
        vip_cache: Mutex::new(None),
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
            engine: engine.clone(),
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
            last_finished_seq: 0,
            loading: false,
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
