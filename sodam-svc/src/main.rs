//! sodam-svc: headless Soda Music service for the xiaoya speaker.
//!
//! Wraps sodam-core (vendored, unpatched) in a small HTTP API. The
//! service owns login, search, the queue, radio refills, lyrics and
//! the audio cache; it never decodes or plays audio. The speaker
//! fetches each track's m4a file and decodes/plays it locally,
//! reporting position and end-of-track back over the same API:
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
//!   POST /play_index    {index:n, position_seconds?} jump in queue
//!   POST /next /prev    advance/rewind; body may carry
//!                       {queue_gen, track_id, position_seconds,
//!                       finished} — finished=true (natural end on
//!                       the speaker) only advances for the live
//!                       queue generation + current track
//!   POST /stop          stop; queue and queue_gen are retained
//!   GET  /status        queue snapshot + mode name + queue_gen
//!   GET  /track.m4a?id= cached m4a file for local decode
//!                       (Range supported; queued cache misses
//!                       download synchronously first)
//!
//! Pause, seek and volume are speaker-local now and have no API.
//! The speaker (xiaoya-ai) is the only intended client; the service
//! is meant to run on a trusted LAN (e.g. Docker on the home NUC).
//! Cookies and tokens are never logged.

use std::collections::HashSet;
use std::io::{Read, Seek, SeekFrom};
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
    state: String, // stopped | loading | playing (pause is speaker-local)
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
    next_queue_gen: AtomicU64,
    vip_cache: Mutex<Option<(bool, Instant)>>,
}

impl Shared {
    /// Every new queue (play / play_mode request) claims the next
    /// generation number. The player adopts it, /status reports it,
    /// and the speaker releases its local player only for the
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
// Player: owns the queue and the radio-refill state. It does not
// decode or play anything: "playing" means the current track's m4a
// is in the local cache ready for the speaker to fetch and decode
// itself. Blocking session work (search / download) runs on
// short-lived worker threads, mirroring how the upstream GUI drives
// the same core. State changes are event-driven (commands and
// download completions); there is no heartbeat and no engine clock.
// ---------------------------------------------------------------------------

/// Outcome of a queue-advance request, replied to the HTTP handler
/// after the status snapshot has been republished, so the handler
/// can answer with the post-advance track/state.
struct AdvanceOutcome {
    advanced: bool,
}

type AdvanceReply = std::sync::mpsc::Sender<AdvanceOutcome>;

enum PlayerCmd {
    PlayTracks(Vec<TrackItem>, usize, u64),
    PlayIndex {
        index: usize,
        position_seconds: Option<f64>,
        reply: AdvanceReply,
    },
    PlayModeTracks(Vec<TrackItem>, String, RecommendationSource, u64),
    AppendModeTracks(RecommendedBatch, u64),
    ModeRefillFailed(u64),
    PlayQuery(String, u64),
    /// Manual next, or the speaker reporting natural end-of-track
    /// (`finished`). A finished report only advances when it names
    /// the live queue generation and current track; anything else
    /// is a stale handshake from a queue the user already left.
    Next {
        queue_gen: Option<u64>,
        track_id: Option<String>,
        position_seconds: Option<f64>,
        finished: bool,
        reply: AdvanceReply,
    },
    Prev {
        queue_gen: Option<u64>,
        track_id: Option<String>,
        position_seconds: Option<f64>,
        finished: bool,
        reply: AdvanceReply,
    },
    StopPlayback {
        reply: AdvanceReply,
    },
    /// The current track's file landed in cache (or was already
    /// there): it is now fetchable by the speaker.
    LoadReady {
        gen: u64,
        track_id: String,
        quality: String,
        preview: bool,
    },
    LoadFailed {
        gen: u64,
        track_id: String,
        error: String,
    },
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
    /// Current track is still being downloaded into cache.
    loading: bool,
    /// No queue is live for the speaker (initial state, /stop, or
    /// the queue ran out). Queue contents and generation are kept
    /// so the speaker can handshake its release against them.
    stopped: bool,
    /// Actual stream quality / preview flag of the current track's
    /// cached file, once known.
    quality: String,
    preview: bool,
    error: String,
    /// Latest playback position the speaker reported for the
    /// current track (seconds). Feeds recommendation played-media
    /// records; reset whenever a new track becomes current.
    last_position: f64,
}

impl Player {
    fn run(mut self, rx: std::sync::mpsc::Receiver<PlayerCmd>) {
        self.publish_status();
        while let Ok(cmd) = rx.recv() {
            let reply = self.handle(cmd);
            self.publish_status();
            if let Some((reply, outcome)) = reply {
                let _ = reply.send(outcome);
            }
        }
    }

    /// A finished report is honoured only for the live queue: same
    /// generation, same current track, and not already stopped.
    /// Manual next/prev (finished=false) always apply.
    fn finished_handshake_ok(
        &self,
        queue_gen: Option<u64>,
        track_id: Option<&str>,
        finished: bool,
    ) -> bool {
        if !finished {
            return true;
        }
        !self.stopped
            && queue_gen == Some(self.queue_gen)
            && track_id.is_some()
            && track_id == self.queue.current().map(|t| t.id.as_str())
    }

    fn note_position(&mut self, position_seconds: Option<f64>) {
        if let Some(pos) = position_seconds {
            if pos.is_finite() && pos >= 0.0 {
                self.last_position = pos;
            }
        }
    }

    fn departed_ms(&self, finished: bool) -> i64 {
        if finished && self.last_position <= 0.0 {
            // Natural end with no position report: it played out.
            self.queue
                .current()
                .map(|t| t.duration_seconds * 1000)
                .unwrap_or(0)
        } else {
            (self.last_position * 1000.0) as i64
        }
    }

    fn handle(&mut self, cmd: PlayerCmd) -> Option<(AdvanceReply, AdvanceOutcome)> {
        match cmd {
            PlayerCmd::PlayTracks(tracks, index, gen) => {
                if gen < self.queue_gen {
                    return None; // superseded by a newer queue before it landed
                }
                self.queue_gen = gen;
                self.failed.clear();
                self.clear_mode();
                self.stopped = false;
                self.error.clear();
                self.queue_tracks = tracks.clone();
                self.queue.replace(tracks, index);
                self.ensure_current_cached();
            }
            PlayerCmd::PlayIndex {
                index,
                position_seconds,
                reply,
            } => {
                // Jump inside the live queue (a click on a queue row).
                // Unlike PlayTracks this keeps everything about the
                // current queue — above all a radio mode and its
                // refill state — so an endless queue stays endless.
                if index >= self.queue.len() {
                    return Some((reply, AdvanceOutcome { advanced: false }));
                }
                self.note_position(position_seconds);
                self.starved = false;
                if index != self.queue.index() {
                    let pos_ms = (self.last_position * 1000.0) as i64;
                    self.note_departed(pos_ms);
                    let tracks = self.queue_tracks.clone();
                    self.queue.replace(tracks, index);
                }
                self.stopped = false;
                self.error.clear();
                self.ensure_current_cached();
                self.maybe_refill();
                return Some((reply, AdvanceOutcome { advanced: true }));
            }
            PlayerCmd::PlayModeTracks(tracks, mode_name, source, gen) => {
                if gen < self.queue_gen {
                    return None; // superseded by a newer queue before it landed
                }
                self.queue_gen = gen;
                self.failed.clear();
                self.clear_mode();
                self.mode_name = mode_name;
                self.mode_source = Some(source);
                self.stopped = false;
                self.error.clear();
                self.queue_tracks = tracks.clone();
                self.queue.replace(tracks, 0);
                self.ensure_current_cached();
                self.maybe_refill();
            }
            PlayerCmd::PlayQuery(query, gen) => {
                if gen < self.queue_gen {
                    return None;
                }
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
            PlayerCmd::Next {
                queue_gen,
                track_id,
                position_seconds,
                finished,
                reply,
            } => {
                if !self.finished_handshake_ok(queue_gen, track_id.as_deref(), finished) {
                    return Some((reply, AdvanceOutcome { advanced: false }));
                }
                self.note_position(position_seconds);
                let pos_ms = self.departed_ms(finished);
                self.note_departed(pos_ms);
                let advanced = if self
                    .queue
                    .advance_playable(|id| self.failed.contains(id))
                    .is_some()
                {
                    self.stopped = false;
                    self.error.clear();
                    self.ensure_current_cached();
                    self.maybe_refill();
                    true
                } else {
                    self.on_queue_exhausted()
                };
                return Some((reply, AdvanceOutcome { advanced }));
            }
            PlayerCmd::Prev {
                queue_gen,
                track_id,
                position_seconds,
                finished,
                reply,
            } => {
                if !self.finished_handshake_ok(queue_gen, track_id.as_deref(), finished) {
                    return Some((reply, AdvanceOutcome { advanced: false }));
                }
                self.note_position(position_seconds);
                let advanced = if self.queue.len() > 1 {
                    let pos_ms = (self.last_position * 1000.0) as i64;
                    self.note_departed(pos_ms);
                    match self.queue.rewind() {
                        Some(_) => {
                            self.stopped = false;
                            self.error.clear();
                            self.ensure_current_cached();
                            self.maybe_refill();
                            true
                        }
                        None => false,
                    }
                } else {
                    false
                };
                return Some((reply, AdvanceOutcome { advanced }));
            }
            PlayerCmd::StopPlayback { reply } => {
                // Keep the queue and its generation: the speaker
                // releases its local player on (gen, stopped), and a
                // late finished report for this queue must not
                // resurrect it (see finished_handshake_ok).
                self.load_gen.fetch_add(1, Ordering::SeqCst);
                self.loading = false;
                self.stopped = true;
                self.clear_mode();
                self.last_position = 0.0;
                return Some((reply, AdvanceOutcome { advanced: false }));
            }
            PlayerCmd::LoadReady {
                gen,
                track_id,
                quality,
                preview,
            } => {
                if gen == self.load_gen.load(Ordering::SeqCst)
                    && !self.stopped
                    && self.queue.current().map(|t| t.id.as_str()) == Some(track_id.as_str())
                {
                    self.loading = false;
                    self.quality = quality;
                    self.preview = preview;
                    self.error.clear();
                }
            }
            PlayerCmd::LoadFailed {
                gen,
                track_id,
                error,
            } => {
                if gen != self.load_gen.load(Ordering::SeqCst)
                    || self.stopped
                    || self.queue.current().map(|t| t.id.as_str()) != Some(track_id.as_str())
                {
                    return None; // stale failure for a track already left
                }
                self.loading = false;
                self.error = error;
                self.failed.insert(track_id);
                if self
                    .queue
                    .advance_playable(|id| self.failed.contains(id))
                    .is_some()
                {
                    self.ensure_current_cached();
                    self.maybe_refill();
                } else {
                    self.on_queue_exhausted();
                }
            }
            PlayerCmd::AppendModeTracks(batch, gen) => {
                if gen != self.mode_gen || self.mode_source.is_none() {
                    return None; // stale refill from a queue the user already left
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
                        self.stopped = true;
                    }
                    return None;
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
                        self.stopped = false;
                        self.ensure_current_cached();
                    } else {
                        self.loading = false;
                        self.stopped = true;
                    }
                }
                self.maybe_refill();
            }
            PlayerCmd::ModeRefillFailed(gen) => {
                if gen == self.mode_gen {
                    self.refill_in_flight = false;
                    if self.starved {
                        self.starved = false;
                        self.loading = false;
                        self.stopped = true;
                    }
                }
            }
        }
        None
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
            // No engine clock any more: the speaker reports its
            // position when it leaves a track; use the latest report.
            let played_ms = (self.last_position * 1000.0) as i64;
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
    /// resume into it. Anything else stops. Returns true when a
    /// refill is on its way and playback will resume by itself.
    fn on_queue_exhausted(&mut self) -> bool {
        if self.mode_source.as_ref().is_some_and(|s| s.has_more) {
            self.starved = true;
            self.loading = true;
            self.stopped = false;
            self.maybe_refill();
            if self.refill_in_flight {
                return true;
            }
        }
        self.loading = false;
        self.stopped = true;
        false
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

    /// Make sure the current track's m4a is in the local cache so
    /// the speaker can fetch it via /track.m4a, and prefetch the
    /// next few tracks behind it. Completion is reported back as
    /// LoadReady / LoadFailed; a failure marks the track failed and
    /// auto-advances. Concurrent downloads of the same track (this
    /// loader, prefetch, a /track.m4a fetch) are serialised inside
    /// sodam-core: download_to_cache takes a per-cache-file lock
    /// and re-checks the cache after acquiring it, so joiners get
    /// the finished file instead of downloading twice.
    fn ensure_current_cached(&mut self) {
        let Some(track) = self.queue.current().cloned() else {
            self.loading = false;
            self.stopped = true;
            return;
        };
        self.last_position = 0.0;
        self.error.clear();
        self.quality.clear();
        self.preview = false;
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
                    eprintln!(
                        "[svc] cache {} hit={} in {}ms",
                        track.id,
                        hit,
                        started.elapsed().as_millis()
                    );
                    let _ = tx.send(PlayerCmd::LoadReady {
                        gen,
                        track_id: track.id.clone(),
                        quality: cached.quality.clone(),
                        preview: cached.preview,
                    });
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
                    let _ = tx.send(PlayerCmd::LoadFailed {
                        gen,
                        track_id: track.id.clone(),
                        error: err.to_string(),
                    });
                }
            }
        });
    }

    /// Republish the status snapshot after every state change.
    /// "playing" means the current track is cached and fetchable;
    /// the speaker owns actual playback position, pause and volume,
    /// so position reports 0 and volume 1.0 for compatibility.
    fn publish_status(&mut self) {
        let state = if self.stopped || self.queue.current().is_none() {
            "stopped"
        } else if self.loading {
            "loading"
        } else {
            "playing"
        };
        let mut status = self.shared.status.lock().unwrap();
        status.logged_in = self.shared.logged_in();
        status.state = state.to_string();
        status.track = self.queue.current().cloned();
        status.position_seconds = 0.0;
        status.duration_seconds = self
            .queue
            .current()
            .map(|t| t.duration_seconds as f64)
            .unwrap_or(0.0);
        status.volume = 1.0;
        status.quality = self.quality.clone();
        status.preview = self.preview;
        status.queue_index = self.queue.index();
        status.queue_len = self.queue.len();
        status.queue = self.queue_tracks.clone();
        status.mode_name = self.mode_name.clone();
        status.queue_gen = self.queue_gen;
        status.error = self.error.clone();
    }
}

// ---------------------------------------------------------------------------
// HTTP layer
// ---------------------------------------------------------------------------

#[derive(Deserialize, Default)]
struct AdvanceRequest {
    queue_gen: Option<u64>,
    track_id: Option<String>,
    position_seconds: Option<f64>,
    finished: Option<bool>,
}

#[derive(Deserialize)]
struct PlayIndexRequest {
    index: usize,
    position_seconds: Option<f64>,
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
                            let idx = play.index.unwrap_or(0).min(tracks.len() - 1);
                            let gen = shared.claim_queue_gen();
                            let _ = shared
                                .cmd_tx
                                .send(PlayerCmd::PlayTracks(tracks, idx, gen));
                            json_response(200, serde_json::json!({"ok": true, "queue_gen": gen}))
                        }
                    } else if let Some(query) = play.query {
                        let settings = shared.settings_snapshot();
                        let session = Session::new(settings);
                        match search_tracks(&session, &query) {
                            Ok(tracks) if !tracks.is_empty() => {
                                let gen = shared.claim_queue_gen();
                                let _ = shared
                                    .cmd_tx
                                    .send(PlayerCmd::PlayTracks(tracks, 0, gen));
                                json_response(200, serde_json::json!({"ok": true, "queue_gen": gen}))
                            }
                            Ok(_) => json_response(
                                404,
                                serde_json::json!({"error": format!("未找到匹配的歌曲: {query}")}),
                            ),
                            Err(err) => json_response(
                                502,
                                serde_json::json!({"error": format!("搜索歌曲失败: {err}")}),
                            ),
                        }
                    } else {
                        json_response(400, serde_json::json!({"error": "need tracks or query"}))
                    }
                }
                Err(err) => json_response(400, serde_json::json!({"error": format!("bad json: {err}")})),
            }
        }
        ("POST", "/stop") => {
            let (reply_tx, reply_rx) = std::sync::mpsc::channel();
            let _ = shared.cmd_tx.send(PlayerCmd::StopPlayback { reply: reply_tx });
            match reply_rx.recv_timeout(Duration::from_secs(10)) {
                Ok(_) => {
                    let status = shared.status.lock().unwrap().clone();
                    json_response(
                        200,
                        serde_json::json!({
                            "ok": true,
                            "queue_gen": status.queue_gen,
                            "state": status.state,
                        }),
                    )
                }
                Err(_) => json_response(502, serde_json::json!({"error": "player not responding"})),
            }
        }
        ("POST", "/next") | ("POST", "/prev") => {
            let body = read_body(&mut req);
            match parse_advance_request(&body) {
                Ok(adv) => {
                    let (reply_tx, reply_rx) = std::sync::mpsc::channel();
                    let cmd = if path == "/next" {
                        PlayerCmd::Next {
                            queue_gen: adv.queue_gen,
                            track_id: adv.track_id,
                            position_seconds: adv.position_seconds,
                            finished: adv.finished.unwrap_or(false),
                            reply: reply_tx,
                        }
                    } else {
                        PlayerCmd::Prev {
                            queue_gen: adv.queue_gen,
                            track_id: adv.track_id,
                            position_seconds: adv.position_seconds,
                            finished: adv.finished.unwrap_or(false),
                            reply: reply_tx,
                        }
                    };
                    let _ = shared.cmd_tx.send(cmd);
                    advance_response(&reply_rx, shared)
                }
                Err(err) => json_response(400, serde_json::json!({"error": format!("bad json: {err}")})),
            }
        }
        ("POST", "/play_index") => {
            let body = read_body(&mut req);
            match serde_json::from_str::<PlayIndexRequest>(&body) {
                Ok(p) => {
                    let (reply_tx, reply_rx) = std::sync::mpsc::channel();
                    let _ = shared.cmd_tx.send(PlayerCmd::PlayIndex {
                        index: p.index,
                        position_seconds: p.position_seconds,
                        reply: reply_tx,
                    });
                    advance_response(&reply_rx, shared)
                }
                Err(err) => json_response(400, serde_json::json!({"error": format!("bad json: {err}")})),
            }
        }
        ("GET", "/track.m4a") => {
            serve_track(shared, &query, req);
            return;
        }
        ("GET", "/status") => {
            let status = shared.status.lock().unwrap().clone();
            json_response(200, serde_json::to_value(status).unwrap_or_default())
        }
        _ => json_response(404, serde_json::json!({"error": "not found"})),
    };
    let _ = req.respond(resp);
}


fn parse_advance_request(body: &str) -> Result<AdvanceRequest, serde_json::Error> {
    if body.trim().is_empty() {
        Ok(AdvanceRequest::default())
    } else {
        serde_json::from_str(body)
    }
}

/// Answer a queue-advance request from the snapshot the player
/// published before replying: the track/state the speaker should
/// act on next.
fn advance_response(
    reply_rx: &std::sync::mpsc::Receiver<AdvanceOutcome>,
    shared: &Arc<Shared>,
) -> tiny_http::Response<std::io::Cursor<Vec<u8>>> {
    match reply_rx.recv_timeout(Duration::from_secs(10)) {
        Ok(outcome) => {
            let status = shared.status.lock().unwrap().clone();
            json_response(
                200,
                serde_json::json!({
                    "ok": true,
                    "advanced": outcome.advanced,
                    "queue_gen": status.queue_gen,
                    "state": status.state,
                    "track": status.track,
                    "queue_index": status.queue_index,
                }),
            )
        }
        Err(_) => json_response(502, serde_json::json!({"error": "player not responding"})),
    }
}

/// GET /track.m4a?id=<track_id>: serve the track's cached m4a for
/// the speaker to decode locally, with single-range support so it
/// can seek / resume. Cache misses for tracks in the live queue
/// download synchronously first (joining any in-flight download of
/// the same track inside sodam-core's per-file lock); anything else
/// is a 404 — this endpoint is not a general download oracle.
fn serve_track(shared: &Arc<Shared>, query: &str, req: tiny_http::Request) {
    let id = query
        .split('&')
        .find_map(|kv| kv.strip_prefix("id="))
        .map(|v| percent_decode(v.as_bytes()))
        .unwrap_or_default();
    if id.trim().is_empty() {
        let _ = req.respond(json_response(400, serde_json::json!({"error": "missing id"})));
        return;
    }
    let range_header = req
        .headers()
        .iter()
        .find(|h| h.field.equiv("range"))
        .map(|h| h.value.as_str().to_string());

    let session = Session::new(shared.settings_snapshot());
    let cached = match session.cached_track(&id) {
        Some(cached) => cached,
        None => {
            let queued = shared
                .status
                .lock()
                .unwrap()
                .queue
                .iter()
                .find(|t| t.id == id)
                .cloned();
            match queued {
                Some(track) => {
                    let vip = shared.vip(&session);
                    match session.download_to_cache(&track, vip) {
                        Ok(cached) => cached,
                        Err(err) => {
                            let _ = req.respond(json_response(
                                502,
                                serde_json::json!({"error": format!("下载失败: {err}")}),
                            ));
                            return;
                        }
                    }
                }
                None => {
                    let _ = req.respond(json_response(
                        404,
                        serde_json::json!({"error": "track not cached and not in queue"}),
                    ));
                    return;
                }
            }
        }
    };

    // Keep `cached` (and its cache lease) alive until the response
    // has been written, so eviction cannot unlink the file mid-send.
    let mut file = match std::fs::File::open(&cached.path) {
        Ok(file) => file,
        Err(err) => {
            let _ = req.respond(json_response(
                502,
                serde_json::json!({"error": format!("读取缓存失败: {err}")}),
            ));
            return;
        }
    };
    let total = match file.metadata() {
        Ok(meta) => meta.len(),
        Err(err) => {
            let _ = req.respond(json_response(
                502,
                serde_json::json!({"error": format!("读取缓存失败: {err}")}),
            ));
            return;
        }
    };

    let (status, start, len) = match range_header.as_deref().map(|r| parse_range(r, total)) {
        None => (200, 0, total),
        Some(Some((start, end))) => (206, start, end - start + 1),
        Some(None) => {
            let resp = tiny_http::Response::from_data(
                serde_json::to_vec(&serde_json::json!({"error": "range not satisfiable"}))
                    .unwrap_or_default(),
            )
            .with_status_code(416)
            .with_header(
                tiny_http::Header::from_bytes(
                    &b"Content-Range"[..],
                    format!("bytes */{total}").as_bytes(),
                )
                .unwrap(),
            )
            .with_header(
                tiny_http::Header::from_bytes(&b"Content-Type"[..], &b"application/json"[..])
                    .unwrap(),
            );
            let _ = req.respond(resp);
            return;
        }
    };
    if start > 0 && file.seek(SeekFrom::Start(start)).is_err() {
        let _ = req.respond(json_response(
            502,
            serde_json::json!({"error": "读取缓存失败: seek"}),
        ));
        return;
    }
    let mut headers = vec![
        tiny_http::Header::from_bytes(&b"Content-Type"[..], &b"audio/mp4"[..]).unwrap(),
        tiny_http::Header::from_bytes(&b"Accept-Ranges"[..], &b"bytes"[..]).unwrap(),
        tiny_http::Header::from_bytes(&b"Access-Control-Allow-Origin"[..], &b"*"[..]).unwrap(),
    ];
    if status == 206 {
        headers.push(
            tiny_http::Header::from_bytes(
                &b"Content-Range"[..],
                format!("bytes {}-{}/{}", start, start + len - 1, total).as_bytes(),
            )
            .unwrap(),
        );
    }
    // Length is known up front: never fall back to chunked
    // encoding (tiny_http switches at 32 KiB by default), so the
    // speaker always gets a Content-Length to plan against.
    let resp = tiny_http::Response::new(
        tiny_http::StatusCode(status),
        headers,
        file.take(len),
        Some(len as usize),
        None,
    )
    .with_chunked_threshold(usize::MAX);
    let _ = req.respond(resp);
    drop(cached);
}

/// Parse a single HTTP byte range against a file length, returning
/// inclusive (start, end). Multi-range and malformed headers are
/// rejected (the caller answers 416); the speaker only ever asks
/// for one contiguous span.
fn parse_range(header: &str, total: u64) -> Option<(u64, u64)> {
    let spec = header.trim().strip_prefix("bytes=")?.trim();
    if spec.contains(',') || total == 0 {
        return None;
    }
    let (start_s, end_s) = spec.split_once('-')?;
    let (start_s, end_s) = (start_s.trim(), end_s.trim());
    if start_s.is_empty() {
        // Suffix range: the last N bytes.
        let suffix: u64 = end_s.parse().ok()?;
        if suffix == 0 {
            return None;
        }
        let start = total.saturating_sub(suffix);
        Some((start, total - 1))
    } else {
        let start: u64 = start_s.parse().ok()?;
        if start >= total {
            return None;
        }
        let end = if end_s.is_empty() {
            total - 1
        } else {
            end_s.parse::<u64>().ok()?.min(total - 1)
        };
        if end < start {
            return None;
        }
        Some((start, end))
    }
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

    let (cmd_tx, cmd_rx) = std::sync::mpsc::channel();
    let shared = Arc::new(Shared {
        settings: Mutex::new(settings),
        login: Mutex::new(LoginState {
            phase: "none".to_string(),
            ..Default::default()
        }),
        status: Mutex::new(ServiceStatus {
            state: "stopped".to_string(),
            volume: 1.0,
            ..Default::default()
        }),
        cmd_tx,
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
            stopped: true,
            quality: String::new(),
            preview: false,
            error: String::new(),
            last_position: 0.0,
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
