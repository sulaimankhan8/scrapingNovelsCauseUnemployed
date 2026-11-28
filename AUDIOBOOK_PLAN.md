# InkShelfs Listen Mode: Implementation Plan

Source research: [reports/InkShelfs audiobook mode deep dive.md](reports/InkShelfs%20audiobook%20mode%20deep%20dive.md) (Nov 2026).
This plan turns that research into concrete work against the current code on `rebuild-core`.

---

## 1. Scope

### What v1 delivers
- Listen to any downloaded chapter that is in English, or that has an English translation, on Windows and Android. It works fully offline after a one-time voice download.
- **Narrator plus a distinct System voice** by default. A full character cast comes later as an opt-in.
- **Read-along:** the current sentence is highlighted and the page follows it. Tapping a sentence plays from there. Reading and listening share one position.
- **Table stakes:** speed from 0.5x to 3x, ±15/30 s skips, previous/next sentence and chapter, a sleep timer (minutes, end of chapter, after N chapters, fade-out), auto-advance, and media keys, lock screen and headset controls.

### Not in v1
- Exporting audio files
- Cloud voices
- Voice cloning
- Exact word-level highlighting
- Android Auto
- Untranslated CJK chapters (all of the voices are English-only)

---

## 2. Decisions

### 2.1 Taken from the research

| Decision | Where it lands |
|---|---|
| Go owns the "narration script": segmenting, normalization, lexicon, pauses, DSP, cache. Engines are swappable "text in, PCM file out" parts. | `internal/narrate`, `internal/audio`, `internal/listen` |
| Kokoro-82M v1.0 **fp32** via **sherpa-onnx ≥ 2.0.1** (never 1.13.x, which includes espeak/GPL). It is the Windows default and the "HQ" pack. | Windows sidecar; later the Android HQ pack |
| **Phonon 31M** (Apache-2.0, `xn-ptts` runtime) is the Android default. Never ship the 40m models (CC BY-NC). | Android engine |
| Models are never bundled. They are downloaded with resume support and a SHA-256 check. | `internal/voicepack` |
| A Go normalizer and two-form glossary (Kokoro phonemes plus a respelling for Phonon and system TTS) are **mandatory**, because Kokoro 2.x silently drops out-of-vocabulary (OOV) words and numbers. | `internal/narrate/lexicon` |
| Android playback runs in a Media3 **`MediaLibraryService`** (`mediaPlayback`), started only from a user action, because Android 17 silently mutes anything else. | `ListenService.java` |
| Go stitches 30–60 s **block files** with a JSON sidecar of sentence offsets. The players queue those blocks rather than streaming raw PCM. | `internal/listen`, both players |
| Audio is rendered at 1.0x and the player time-stretches it, so the cache survives speed changes. | Player config |
| Sentence highlighting is exact (one job = one known sentence). Word highlighting is estimated later. | Script offsets |
| Graded pause ladder with ±10–15% jitter, 5–20 ms fades at joins, room tone at −60 to −65 dBFS, −18 LUFS target, limiter at −1 dBTP | `internal/audio` |
| The System voice gets its contrast from casting (accent or gender, 5–10% slower, light band-pass and a small room), not a robot filter. Optional chime. | Voice presets |
| Narrator plus System is the default mode. Full cast is opt-in. | Cast settings |

### 2.2 Added in this plan, from reading the code

**A. On Windows, the engines run in a sidecar process, `inkshelfs-voice.exe`, which is downloaded with the voice pack.**
- The sherpa-onnx Go module links `sherpa-onnx-c-api.dll` and `onnxruntime.dll` at load time. If they were linked into `InkShelfs.exe`, the exe would fail to start without the DLLs beside it. That breaks the "single self-contained exe" promise in [ARCHITECTURE.md](ARCHITECTURE.md) and adds about 30 MB for every user, including people who never listen.
- A sidecar also keeps Kokoro's roughly 600 MB in a process we can kill when idle, and it stops a native crash from taking down the app.
- It talks over **stdin/stdout pipes**, so the app still opens zero ports.

**B. The render loop is pull-based, and the same Go code runs on both platforms.**
- The engine side asks for the next job and reports back when it has written that job's PCM to a path.
- On desktop, a goroutine drives that loop against the sidecar. On Android, a Java worker thread drives it against Phonon (or sherpa's Java API).
- Go never has to call into Java.

**C. Android reaches the listen API through the existing [`Core.Call(method, argsJSON)`](mobile/mobile.go:143) dispatcher.**
- No new gomobile types are needed. The method names match the Wails bindings, so [frontend/android-shim.js](frontend/android-shim.js) keeps working unchanged.

**D. While streaming, loudness comes from a calibrated per-voice gain, not a per-chapter measurement.**
- Blocks start playing before the chapter has finished rendering, so a per-chapter measurement isn't available in time.
- Each voice gets a fixed gain offset, measured once against a reference passage so that it lands at about −18 LUFS.
- The per-chapter BS.1770 measurement still runs after rendering. It verifies the level, and in offline pre-render mode it also corrects it.

**E. In listen mode, the desktop reader keeps the page alive.**
- Today the reader navigates with full page loads (`location.href = /library/<slug>/<n>`; see [frontend/app.js](frontend/app.js:2129)), and a full navigation destroys an `<audio>` element.
- In listen mode, a chapter change swaps the content in place (fetch the fragment, replace `<main>`, then `history.replaceState`).
- On Android the audio lives in the service, so it isn't affected, but highlighting still benefits from the same change.

**F. Highlighting uses the CSS Custom Highlight API (`CSS.highlights`).**
- No DOM mutation is needed, and it works in WebView2 and in current Android System WebView.
- Offsets are computed in Go against the same text the browser sees. goquery's `.Text()` concatenates text nodes exactly like `textContent` does.
- Old WebViews fall back to wrapping the sentence in a `<mark>`.

**G. We narrate the stored cleaned fragment, not the raw scrape.**
- That fragment is `chapters/NNNN.html`, or `NNNN.en.html` when `Book.Translating()`.
- [internal/clean/clean.go](internal/clean/clean.go:136) already marks System screens as `.sys` and tables as `.sys-box`. That is our System detector.

**H. Storage split**
- Voice models live in app data under `voices/`, outside the library.
- The audio cache lives in `<library>/<slug>/audio/`. It is **excluded from backups** ([internal/service/backup.go](internal/service/backup.go)) and shown separately from book size.

**I. The per-novel glossary is seeded from `Book.Names`.**
- The translation name fixes already map original names to English. Those English names are exactly the pronunciation candidates.

---

## 3. Architecture

```
            ┌──────────────────────── Go core (shared) ─────────────────────────┐
 chapter    │ narrate/          lexicon/            listen/                     │
 fragment ─►│ segment ─► normalize ─► G2P/respell ─► plan blocks ─► job queue ──┼──► NextJob()
 (.sys etc) │   │                                       ▲              │        │
            │   └─► script.json (offsets)               │              ▼        │
            │                                    clip cache ◄──── JobDone(path) ◄┼── engine
            │ audio/: trim · fade · pauses+room tone · EQ/reverb · gain · limiter│
            │        └─► block_NNN.wav + blocks.json ───────────────────────────┼──► player
            └────────────────────────────────────────────────────────────────────┘
 Windows: engine = inkshelfs-voice.exe (sherpa-onnx Go + ptts-ffi) via pipes; fallback SAPI
          player = <audio> in reader page + navigator.mediaSession (or native SMTC)
 Android: engine = Java worker → Phonon (xn-ptts) / sherpa-onnx AAR / platform TextToSpeech
          player = Media3 MediaLibraryService + ExoPlayer; WebView is a controller only
```

### 3.1 New Go packages

| Package | Responsibility | Key types / functions |
|---|---|---|
| `internal/narrate` | Turns a cleaned chapter fragment into a `Script` | `Segment(html string, opts Options) (*Script, error)` |
| `internal/narrate/normalize` | Ordered rule table for LitRPG notation, numbers, Roman numerals, caps, repeated characters, emoji and box-drawing characters | `Normalize(text string, ctx Ctx) (spoken string, offsetMap []int)` |
| `internal/narrate/lexicon` | Glossary (shipped, per-novel and user), OOV detection, candidate finder, compiling to a Kokoro extra-lexicon file or to respellings | `Glossary`, `Detect(*Script) []Candidate`, `CompileKokoro(w)`, `Respell(word)` |
| `internal/narrate/chunk` | Script → synthesis units: clause split for the first sentence after play or seek, merging short same-speaker sentences up to about 200 tokens, a hard 510-phoneme cap | `Units(script, fromSeg) []Unit` |
| `internal/audio` | WAV and float32 PCM I/O, silence trim, fades, pause ladder, room tone, biquad HP/LP, small reverb, BS.1770 loudness, limiter, block assembly, duration sanity check | `Assemble(clips, pauses, preset) Block`, `Loudness(pcm) LUFS` |
| `internal/tts` | `Engine` interface, voice catalogue, sidecar client, SAPI engine (`//go:build windows`) | see §3.3 |
| `internal/voicepack` | Pack manifest (embedded), download with resume and SHA-256, unpack, status, delete | `Packs()`, `Download(id, progress)` |
| `internal/listen` | Orchestration: open chapter, plan blocks, job queue, cache index, LRU eviction, position, buffering state | `Session`, `NextJob`, `JobDone`, `Blocks` |
| `cmd/voicehost` | Windows sidecar (cgo). Hosts sherpa-onnx and, later, ptts-ffi. | stdin/stdout JSON protocol |
| `cmd/narratebench` | Desktop quality harness: renders the corpus, runs duration checks, optionally round-trips through Whisper | used in CI and before releases |

Existing code that gets touched: [internal/library/library.go](internal/library/library.go) (reading position, audio paths), [internal/service/service.go](internal/service/service.go) and [internal/service/settings.go](internal/service/settings.go) (bindings, settings), [internal/reader/reader.go](internal/reader/reader.go) (player bar, listen JS, audio routes), [mobile/mobile.go](mobile/mobile.go) (`Call` cases), [app.go](app.go) (Wails bindings), [internal/service/backup.go](internal/service/backup.go) (excluding `audio/`).

### 3.2 Narration script (`audio/<chapter>/script.json`)

```json
{
  "version": 1,
  "chapter": 412,
  "source": "chapters/0412.en.html",
  "sourceHash": "sha256:…",
  "segments": [
    { "id": 0, "kind": "title",   "speaker": "narrator", "block": 0, "start": 0,  "end": 31,
      "text": "Chapter 412: The Ninth Gate", "spoken": "Chapter four hundred twelve. The Ninth Gate.", "pauseAfter": "title" },
    { "id": 1, "kind": "prose",   "speaker": "narrator", "block": 1, "start": 0,  "end": 86, "spoken": "…", "pauseAfter": "sentence" },
    { "id": 7, "kind": "system",  "speaker": "system",   "block": 9, "start": 0,  "end": 44, "spoken": "Level forty-five reached.",
      "box": { "lines": 1, "policy": "read" }, "pauseBefore": "system", "pauseAfter": "system" },
    { "id": 8, "kind": "dialogue","speaker": "narrator", "block": 10,"start": 12, "end": 58, "quote": true, "pauseAfter": "speaker" }
  ],
  "oov": ["Xiao", "Yan", "dantian"]
}
```

- `block` is the index of the top-level block element in the fragment. `start` and `end` are UTF-16 offsets into that block's `textContent`, which is what the JS `Range` API uses.
- `kind` is one of `title | prose | dialogue | system | note | scene-break | table-row`.
- Speakers start out as `narrator`, `system` or `note`. Full cast adds character IDs.

### 3.3 Engine interface

```go
type Job struct {
    ID       string  // clip cache key
    Engine   string  // "kokoro" | "phonon" | "sapi" | "android-tts"
    Voice    string  // engine voice id, e.g. "af_heart", sid as string
    Text     string  // respelled text (Phonon/system TTS) …
    Phonemes string  // … or Kokoro phoneme codepoints (mutually exclusive)
    Speed    float32 // 1.0, except System preset (≈0.92)
    OutPath  string  // where the engine writes float32 LE mono PCM
}
type Result struct { Samples, SampleRate int; Err string }

type Engine interface {
    Name() string
    Version() string            // part of the cache key
    Voices() []Voice
    Synthesize(ctx context.Context, j Job) (Result, error)
    Close() error
}
```

**Sidecar protocol** (one JSON object per line, in both directions):
```
→ {"id":"…","op":"load","engine":"kokoro","model":"C:\\…\\kokoro-multi-lang-v1_0","threads":4,"lexicons":["…extra.txt"]}
→ {"id":"…","op":"synth", …Job}
← {"id":"…","ok":true,"samples":184320,"sampleRate":24000,"ms":412}
```
- Started with `CREATE_NO_WINDOW`.
- Killed after 5 minutes idle.
- Restarted automatically if it crashes, and the job is retried once.

### 3.4 On-disk layout

```
<appdata>/InkShelfs/voices/
    kokoro-v1_0-fp32/        model.onnx, voices.bin, tokens.txt, lexicon-us-en.txt, LICENSE
    phonon-31m-en/           (Android, and later Windows)
    voicehost-win-x64/       inkshelfs-voice.exe, sherpa-onnx-c-api.dll, onnxruntime.dll
<library>/<slug>/
    pronunciation.json       per-novel glossary entries (term, aliases, phonemes, respelling, reviewed)
    cast.json                per-engine cast maps + aliases + per-line overrides   (phase 5)
    reading.json             extended: {chapter, seg, ms, at}
    audio/                   ← excluded from backup; a cache, see §3.7
        0412/blocks.json     blocks, sentence timings, render key
        0412/block_000.wav   the audio the player queues
        0412/clips/…         per-sentence clips, only while the chapter is rendering
<library>/audio-cache.json   which chapters have audio, their size, last use
```

### 3.5 Cache keys and invalidation
- **Clip key:** `sha256(spokenText | phonemes | engine | engineVersion | voiceID | speed | voicePreset)[:20]`.
- **Block key:** a hash of its clip keys, the pause ladder settings and the DSP preset.
- What each change invalidates:
  - **Re-scraping a chapter** changes only the sentences whose normalized text changed.
  - **Recasting a character** changes only that speaker's clips.
  - **Changing the System DSP** rebuilds blocks only. No re-synthesis is needed, because DSP runs at assembly time.
- Script files are rebuilt when `sourceHash`, the glossary version or the normalizer version changes.

### 3.6 Render loop and blocks
1. **`ListenOpen(slug, ch, fromSeg)`:** load or build the script, then plan the blocks starting at `fromSeg`. **The first block is small**: just the clause-split first sentence, so first audio comes quickly. Later blocks are 30–60 s.
2. **`NextJob()`** returns the next missing clip, nearest to the playhead first. The queue keeps about **2 blocks (90 s or more) of audio ahead** at the current playback speed, and then prefetches the next chapter's first block.
3. **`JobDone(id, path, rate)`:**
   - Run the duration check: expected duration comes from the phoneme or character count. A clip under 55% of the expected length is flagged as dropped words; one over 200% is flagged as a loop.
   - Write the clip to the cache.
   - Once a block is complete, assemble it: trim, fade, pauses with jitter and room tone, per-voice gain, preset DSP, limiter. Emit `listen:block-ready`.
4. If the player reaches a block that isn't ready, it enters a buffering state. The service stays up: this counts as a transient interruption under 10 minutes.

---

### 3.7 Audio cache: keep only recent chapters (LRU)

Rendered audio is a **cache, never an archive**. Measured on this laptop, a 9-minute chapter takes about 50 MB (25 MB of blocks plus 25 MB of cached clips). Kept forever, an 859-chapter novel would need about 40 GB. Re-rendering costs only a little CPU time: a chapter renders 2.5–4x faster than real time, and first audio comes back in about 1 s. So InkShelfs keeps audio only for the chapters you're likely to play again, and deletes the rest.

**Rules**

1. **One chapter is the unit.** Everything for a chapter lives in `audio/<ch>/`, so deleting that folder frees all of it.
   - The clip cache moves from the book-wide `audio/clips/` into `audio/<ch>/clips/`.
   - Once a chapter's blocks are complete, its clips are deleted. Clips only matter for re-mixing when pause or System settings change; after that, those settings re-synthesize the chapter instead, which takes minutes of CPU.
   - This halves storage to **about 25 MB per chapter**.
2. **Two limits, across all books; whichever is reached first applies.**
   - At most **N chapters** (default **10**).
   - At most **M MB** (default **500 MB**).
   - At about 25 MB a chapter, 10 chapters is roughly 250 MB, comfortably inside the default size cap.
3. **An index at `<library>/audio-cache.json`** lists each chapter with audio: slug, chapter, bytes, last used, and whether it was heard to the end.
   - It's updated when a chapter finishes rendering, when the player opens or plays it (at most once a minute), and when it plays to the end.
   - If the file is missing or damaged, it's rebuilt by scanning `*/audio/*/blocks.json`, using each file's modified time as "last used".
4. **What goes first:**
   1. Chapters you've already **listened to the end**, oldest first.
   2. Unfinished leftovers that were never played (for example, a cancelled prefetch).
   3. Everything else, **least recently used** first.
5. **Never deleted:**
   - The chapter playing, the one rendering, and the next chapter being prefetched.
   - Chapters **pinned** for offline listening (the "render ahead for a flight" feature in Phase 6). They have their own separate cap and are deleted only by the user.
6. **When it runs:**
   - After each chapter finishes rendering.
   - 30 s after the app starts, in the background.
   - Immediately when the limits are lowered in Settings.
7. **Coming back to a deleted chapter** just re-renders it. The player shows "Preparing the voice…" for about a second, then plays from the same sentence, because the position lives in `reading.json`, not in the audio.
8. **Settings → Listening:**
   - "Keep audio for the last 5 / **10** / 20 / 50 chapters".
   - "Use at most 250 MB / **500 MB** / 1 GB / 2 GB".
   - Current usage, and a "Clear listening audio" button.
   - Each book's page shows its own audio size.
9. **Android:** the same Go code, but audio lives in the app's cache folder (`getCacheDir()`), so Android can also clear it when storage runs low. Defaults are lower: 5 chapters / 250 MB.
10. **With Opus (Phase 6),** a chapter shrinks to about 1.5–2.5 MB (24 kbps), so the default can rise to about 50 chapters in the same space. Pinned offline downloads use Opus from the start.

| Per 9-minute chapter | Size | 10 chapters |
|---|---|---|
| Today: WAV blocks plus clips kept | ~50 MB | ~500 MB |
| After rule 1: WAV blocks only | ~25 MB | ~250 MB |
| Phase 6: Opus blocks | ~1.6 MB | ~16 MB |

**Where it lives:**
- `internal/listen/cache.go`: `Cache` with `Touch`, `Finished`, `Protect`, `Evict`, `Usage`, `Clear`, and the index rebuild.
- `listen.Service` calls it after renders and on status and position requests.
- The limits come from the `Listen` settings.

**Tests:**
- Eviction order: finished, then never-played leftovers, then least recently used.
- The protected set and pinned chapters are never deleted.
- Both limits, rebuilding the index from disk, and lowering the limits.
- Coming back to a deleted chapter re-renders it and resumes from the saved sentence.

## 4. Phases

Rough sizes assume one developer working part-time-to-full-time. They are estimates to plan against, not commitments.

### Phase 0: Spikes before committing (~1–2 weeks)

Each spike answers one question that could change the design. Throwaway code is fine; keep the numbers.

| # | Spike | Measure | Gate → decision |
|---|---|---|---|
| S1 | Kokoro sherpa-onnx 2.0.x Go module in a bare `cmd/voicehost` on Windows. Render 3 chapters from your own `novels/` library. | RTF at 2 and 4 threads, first audio, peak RAM. **OOV rate:** a Go script that tokenizes the whole library and counts word types missing from `lexicon-us-en.txt`. | If the OOV share of running words is above ~2% after the glossary, a Go fallback G2P (voicegarden-lexicons, MIT/BSD) moves from Phase 6 into Phase 1. |
| S2 | Phonon via `xn-ptts` on Android arm64 (`cargo-ndk`). Test activity on one flagship and one mid-range phone. **Also try static-linking `ptts` as a Rust `staticlib` into the gomobile core.** | RTF, first audio, RAM, `.so` size. Inventory the 31m voices (gender, accent). | If static linking works, Phonon runs from Go on both platforms and Java only plays audio, which is simpler. If Phonon's RTF is above 0.33 on mid-range, the Android default falls back to Kokoro pre-render plus system TTS. |
| S3 | WebView2 Media Session. A test page in the Wails app with `<audio>` + `navigator.mediaSession`. Also test **HTTP Range through the Wails AssetServer** so seeking inside a block works. | SMTC flyout, lock screen, hardware keys, seeking | If any of these fail, use Go-side playback (`oto`) plus native SMTC through `ISystemMediaTransportControlsInterop`. Only one of the two paths ever handles media keys. |
| S4 | Lexicon reload | Time to create `OfflineTts` with an extra lexicon file | Under 2 s: reload on each dictionary edit. Otherwise send per-sentence phoneme codepoints from Go. |
| S5 | `ptts-ffi.dll` on Windows x64 | Build time, DLL size, RTF on 4 threads | If RTF is under 0.2, offer Phonon on desktop as the fast voice in Phase 3. |
| S6 | Media3 block playlist | Dummy WAV blocks with room tone. Check for gaps on 2–3 Bluetooth headsets. Run with `adb shell cmd audio set-enable-hardening throw` on an API 37 emulator. | If there are audible gaps, write a custom `MediaSource` that concatenates blocks. |
| S7 | Licence trace for `lexicon-us-en.txt` | Origin and licence | If it isn't permissive, build a lexicon from CMUdict (BSD) plus our own conversion. |

**Exit:** a one-page results note committed as `reports/listen-spikes.md`, and each gate decided.

**S1 done (27 Nov 2026).** Results are in [reports/listen-spikes.md](reports/listen-spikes.md).
- **Gate tripped.** sherpa-onnx 2.0.3 silently skips every word missing from Kokoro's lexicon, about 5% of spoken words in the library. Go suffix rules halve that, and what's left is names. So Kokoro is always fed Go-built phonemes (`PhonemeCodepoints`), which also makes S4 moot.
- **Speed on a Ryzen 5 5500U with 6 GB RAM is RTF 1.09 at best,** too slow for live playback. **S5 (Phonon on Windows) is next** and decides the desktop default.
- **S2 done (29 Nov 2026) on a realme RMX3710 (Helio-class MT6769H, 2× A76 + 6× A55).** Phonon runs at RTF 0.90 sustained on 8 threads (1.1x), 0.92 on 4, 1.26 on 1. First audio takes about 190 ms, and peak memory is 470 MB on 8 threads. The 4-bit model doesn't help.
  - **Android needs a device tier and a prepare-ahead mode:** render the following chapters while one plays and while charging, start once about 30 s is ready, and fall back to the system voice on phones slower than real time.
  - Details and the Phase 3 changes are in [reports/listen-spikes.md](reports/listen-spikes.md#s2-phonon-31m-on-a-budget-android-phone-29-nov-2026).
- **S5 done (27 Nov 2026).** Phonon 31M on this laptop runs at RTF 0.34 on 4 threads (0.42 on 1), keeping up to 2.4–2.9x playback.
  - First audio arrives in 60–170 ms, peak RAM is 255–359 MB, and the DLL is 16 MB.
  - It drops no words, and the download is 74 MB including 37 English voices.
  - **Phonon becomes the Windows default voice**; Kokoro becomes the optional rendered-ahead HQ voice.
  - **Decided by the owner after listening (28 Nov 2026): Phonon.** Kokoro is not part of Phase 2; it can be revisited later as an optional pack. Narrator and System voices default to Miles and Maeve until chosen.
- **S3 done (27 Nov 2026).** WebView2's `navigator.mediaSession` reaches Windows' media controls: title, artwork, position, pause/play/seek/next/previous, and hardware keys. Range seeking through the asset handler works, so native SMTC isn't needed.
  - Fast-forward and rewind aren't forwarded, so ±30 s skips go on the player bar.
  - Autoplay needs a click.
  - A page navigation kills the audio, which makes decision E mandatory.
  - The flyout names the app "msedgewebview2.exe".
- **Word drops fixed (27 Nov 2026).** `internal/narrate/phonemize` phonemizes everything in Go, which pulls the Phase 6 "Go-side phonemizer" forward. It gives every word in the 1.6M-word library phonemes, and Kokoro skipped 0 words in the audio check.

### Phase 1: Narration script core, Go only (~2–3 weeks)

**Ships:** a hidden developer view, `/library/<slug>/<n>?spoken=1`. It shows each segment's kind, speaker, normalized spoken text and flagged OOV words. It is useful for tuning before any audio exists.

- [ ] `internal/narrate`: walk the fragment's top-level blocks.
  - Classify each block as title, prose, dialogue (quote detection that handles straight quotes, curly quotes and 「」 in translated text), `.sys` system line, `.sys-box` table (read as "label: value" rows), scene break (`<hr>`, `***`, `◇◇◇`), or author/translator note (prefix heuristics: "A/N", "TL note", "Author's note", "Patreon").
  - Drop a first body line that repeats the chapter title.
- [ ] Sentence and clause splitting, with abbreviation handling (Mr., Lv., vs., etc.) and an ellipsis-as-pause rule.
- [ ] `normalize`: implement the rule table from the research (`Lv. 45`, `STR: 15 → 17`, `+5 AGI`, `HP 120/150`, `S-Rank`, Roman numerals after skill names, ALL-CAPS runs with an acronym whitelist, collapsing repeated letters and punctuation, emoji, box drawing).
  - Use our own number-to-words code, with no dependency.
  - Keep an **offset map**, so spoken text maps back to source offsets.
- [ ] `lexicon`:
  - Glossary schema; shipped starter glossary (`//go:embed`; 200–500 cultivation and honorific terms, each with phonemes **and** a respelling).
  - Per-novel `pronunciation.json`; lookup order user → novel → shipped → built-in → fallback.
  - Candidate detector (capitalized non-lexicon words, pinyin syllable shapes, Korean and Japanese honorific suffixes); seeding from `Book.Names`.
- [ ] `chunk`: unit building as specified in §2.1 and §3.6.
- [ ] Script JSON writer and loader, versioned.
- [ ] **Tests:**
  - Table-driven normalizer tests.
  - Golden scripts for about 30 chapters in `test-fixtures/narrate/`, picked from your library for heavy names, numbers, System boxes and dialogue.
  - An offset round-trip test: `block.Text()[start:end] == segment.text`.

**Exit:** the golden corpus passes. Every OOV token in the corpus is either in the glossary or flagged. The offset round-trip passes for 100% of segments.

**Status (27 Nov 2026): built.** See `internal/narrate`, `internal/narrate/normalize` and `internal/narrate/lexicon`; the developer view is `/library/<slug>/<n>?spoken=1`; the CLI is `na narrate <slug> -from N [-stats]` and `na names <slug>`.
- **Offset round-trip:** 100% across the whole local library (1,273 chapters, 136,585 segments). Run it with `NARRATE_LIBRARY=<library> go test ./internal/narrate -run TestLibrary`.
- **Status sheets are mostly not tagged `.sys`.** Sites write them as plain `<p>Label: value</p>` runs between `******` rules. The segmenter detects these runs (3+ short `Label: value` lines) and treats the bordering rules as box frames, not scene breaks. On the two local novels it found 156 sheets, with no false positives in the sample checked.
- **"Note:" lines are in-story** (monster and item descriptions), so note detection keys only on `A/N`, `T/N`, "Author's note", "Translator's note" and Patreon/Discord-style plugs.
- **Name detection needs no dictionary.** A word that is capitalised mid-sentence and almost never appears in lower case anywhere in the book is a name.
- **Deviations from the plan:** the chunker lives in `internal/narrate` (`Units`), not a subpackage. The per-word offset map in `normalize` is deferred to Phase 6 (estimated word highlighting), because sentence highlighting only needs segment offsets.
- **OOV against the real Kokoro lexicon is still open.** It waits for S1, which needs the model download. Until then, unknown short ALL-CAPS words are spelled out ("ELO" → "E L O") unless they are in the built-in common-word list, and `normalize.Options.Known` is the hook where the Kokoro lexicon plugs in.

### Phase 2: Windows listen mode MVP (~4–6 weeks)

**Status (28 Nov 2026): rendering core built.** It uses Phonon, so the Kokoro items below no longer apply; the sidecar hosts Phonon.

- [x] **`internal/audio`:**
  - Trim, equal-power fades, room tone at −62 dBFS, gain, RBJ biquads.
  - System presets (`speaker`, `room`), a look-ahead limiter at −1 dBFS.
  - BS.1770-4 gated loudness (the reference tone reads −23.0 LUFS).
  - WAV and raw 16-bit I/O, and `Mix`, which joins clips with jittered pauses deterministically.
- [x] **`internal/tts`:** the engine interface, the pipe protocol (`Serve` plus the `Host` client: lazy start, idle exit after 5 min, one restart and retry, no console window), and a `Tone` engine for tests.
- [x] **`cmd/voicehost`** (`-tags voicehost`) and **`build_voice.ps1`:**
  - The script pins xn-ptts `45432e0` and builds `ptts_ffi.dll` for `x86-64-v3`, then `inkshelfs-voice.exe` (2.9 MB).
  - Output goes to `build\voice\`, which is git-ignored. A normal `go build ./...` never needs Rust.
- [x] **`internal/listen.Renderer`:**
  - Script → units → per-voice clips (cached by engine, version, voice and text) → ramped blocks: the first clause, then about 8 s, 20 s and 45 s.
  - `blocks.json` holds sentence timings per block. A repeat render is a cache hit; changing pauses or presets only re-mixes.
- [x] **The audio cache is excluded from backups,** with a test that fails if it isn't.
- [x] **`na listen <slug> -from N`** renders through the real voice program.
  - ELDR ch. 3: the first block (3.6 s) is ready after **1.0 s**, and every later block is ready before the previous one ends. The whole 551 s chapter renders in 142 s (3.9x real time) on 2 threads.
- [x] **Player in the reader (28 Nov 2026).**
  - **Service:** `internal/listen.Service` renders the chapter being listened to, then prefetches the next one. It cancels a prefetch when the listener jumps elsewhere and serves status from memory while rendering. The Windows rename-while-read race on `blocks.json` is fixed.
  - **Routes:** the reader serves `/library/{slug}/listen/{n}` (status), `/script`, `/block_NNN.wav` (with Range), `/position`, and `{n}?part=json`.
  - **Wiring:** `main.go` connects it, with Miles narrating and Maeve as the System. Android has no player yet (Phase 3).
  - **`player.js` / `player.css`** (embedded):
    - Two `<audio>` elements, so the next block is always preloaded.
    - Highlight with the CSS Custom Highlight API, follow-along scrolling that pauses for 6 s after a manual scroll, tap-a-sentence-to-play.
    - In-place chapter change with auto-advance.
    - Speed 0.75–3×, ±15/30 s skips, previous/next sentence and chapter.
    - Sleep timer: minutes with a fade, end of chapter, +5/15/30.
    - `navigator.mediaSession`, keys (L, Space/K, ←/→, Shift+←/→, [ ]).
    - Resumes from the saved sentence or the first sentence on screen.
  - **Verified in `wails dev`** against a test library: playback, highlight, tap-to-play, keys, in-place change to chapter 4 with live rendering, and the position saved to `reading.json`.
  - **Block ramp:** after a 1 s stall was seen, the ramp is now first clause → 3 s → 8 s → 20 s → 45 s. Measured: every block is ready at least 2.9 s before it plays at 1×. Above 1.25× the player waits for three blocks before starting.
- [ ] **Player: not yet checked after the last fixes.** The heading label ("Status Open!") and the steady "Preparing ahead…" message weren't checked in the running app, because the dev server was stopped. Windows media flyout and keys were proven in S3 but not with this player.
- [x] **Listen button, voices and notices (28 Nov 2026).**
  - **Novel page:** a "Listen" button (desktop) next to Continue opens `/library/{slug}/{n}?listen=1`. The player opens at the saved sentence.
  - **`internal/voicepack`:** an embedded manifest for Phonon 31M English plus the 37 English voices, pinned to Gradium's Hugging Face revisions (`8f7a37c` and `0ee1720`): 43 files, 74.6 MB, each with its SHA-256.
    - Downloads resume with Range, are checked against the hash, and are staged in `<pack>.partial`, then swapped in.
    - A `pack.json` version marker makes an updated manifest download again.
    - Matching local files are reused without the network.
    - Tests cover resume, a damaged download (the old pack stays), cancel, and no requests when already installed.
  - **`listen.FindVoice`** requires the installed pack version and reports `ErrNoVoicePack` or `ErrNoProgram`.
  - **Service:** `PackStatus` (installed, voice program present, download progress, voices grouped US/UK female/male plus characters), `DownloadPack`/`CancelPackDownload` with `voicepack` progress events, `SetRoles` (changed voices re-render chapters; safe while a render runs), and `Preview` (a sample line as WAV, cached per voice) at `/library/_listen/preview?voice=`.
  - **Settings:** `listenNarrator` and `listenSystem` (default Miles and Maeve). In Settings → Listening:
    - Before download: Download with a progress bar, and Cancel.
    - After download: narrator and System pickers with Preview.
    - A note when the voice program is missing.
  - **`THIRD_PARTY_NOTICES.md`** covers xn-ptts (MIT/Apache-2.0) and the Phonon 31M model and voices (Apache-2.0).
  - **Checked in `wails dev`:** Download reused the S5 files after hashing (about 2 s, progress shown, `pack.json` written). The pickers listed all 37 voices in 5 groups. A narrator change was saved. A Preview gave an 8.3 s WAV (7.1 s the first time, including starting the voice program; 11 ms when cached). The novel page shows Listen beside Continue.
- [x] **The voice program is a separate download (decided 29 Nov 2026).** `InkShelfs.exe` stays one small file. Settings → Listening → Download fetches, in one step with one progress bar:
  - The voice from Hugging Face.
  - The voice program (`inkshelfs-voice.exe`, `ptts_ffi.dll` and their licences, about 20 MB) from the GitHub release tag **`voice-1`** (see below for which repo).
  - Details:
    - The program's manifest (`internal/voicepack/voicehost-win-x64.json`) pins each file's URL, size and SHA-256.
    - The program installs to `%LOCALAPPDATA%\InkShelfsoicesoicehost-win-x64\` and is only used if its version marker matches.
    - A running voice program is stopped before its files are replaced.
    - `build.ps1` no longer copies anything beside the exe.
  - **Release steps:**
    1. Run `build_voice.ps1 -Release voice-N` to build the files and pin them in the manifest.
    2. Commit the manifest.
    3. Run `publish_voice.ps1`. It refuses to upload unless every file matches the manifest, and creates the release with `--latest=false`, so the download page's `releases/latest/download/InkShelfs.exe` links keep pointing at the app.
  - **Tested:** `TestDownloadVoiceAndProgram` downloads both packs into an empty folder from a local stand-in for Hugging Face and GitHub (47 files, one request each, every hash checked), then speaks a preview through the downloaded program. Asking again makes no requests.
- [x] **Published `voice-1` (29 Nov 2026), for now in the dev repo:** `sulaimankhan8/scrapingNovelsCauseUnemployed`, branch **`listen-mode`** (commit `d774c2c`), as a pre-release that isn't latest, with its tag pointing at `listen-mode`.
  - **Why the dev repo:** the product repo `novelarchiver` has a separate, squashed history, so pushing this branch there would have added about 46 development commits. `novelarchiver`'s latest stays InkShelfs 3.2.1.
  - **To move it later:** run `build_voice.ps1 -Release voice-N -Repo sulaimankhan8/novelarchiver`, commit the manifest, then run `publish_voice.ps1`.
  - **Real download checked:** an empty folder downloaded the voice and the program from Hugging Face and the release (94.7 MB in 66 s), verified every file, used the downloaded program and spoke a preview.
- [ ] **Not yet checked:** whether `?listen=1` starts playing without a second click after the page loads.
- [x] **Storage: the chapter cache from §3.7 (built 28 Nov 2026).**
  - **Clips:** moved into `audio/<ch>/clips/`, kept while a chapter renders (a cancelled render resumes without re-synthesizing), and deleted once it completes.
  - **`internal/listen/cache.go`:** the `<library>/audio-cache.json` index, rebuilt from disk if missing or damaged. Eviction deletes chapters heard to the end first, then partial renders, then least recently used, until both limits hold. The playing, rendering and next chapters are never deleted.
  - **Service:** tidies the cache after every render, touches chapters on play and position saves, and marks them finished when the player reaches the end (`position?done=1`). `Maintain()` runs 30 s after start and removes the old book-wide clip folders.
  - **Settings → Listening (desktop):** keep 5/**10**/20/50 chapters, use at most 250 MB/**500 MB**/1 GB/2 GB, usage shown, a Clear button. Exposed as `GetListeningAudio` and `ClearListeningAudio`; the limits apply as soon as they change.
  - **`Service.Close()`** now waits for a cancelled render to stop before the voice program exits.
  - **Tests:** eviction order, the size limit, protection, Clear, index rebuild, and the whole flow through the service (limit 2: moving from chapter 1 to 3 deletes 1–2 and keeps 3–4; going back re-renders 1). They pass under `-race`.
  - **Checked in `wails dev`:** the Listening section shows the real usage (47.8 MB, 2 chapters), a changed limit is saved as a number, and Clear empties the disk and the index.
- [ ] **At 2x speed and above,** block 1 can arrive about 1 s late. Either make block 0 a little longer at high speeds, or delay play by that much.

**2a. Audio pipeline (`internal/audio`)**
- [ ] float32 PCM and WAV I/O; silence trim (threshold plus 20 ms guard); equal-power fades of 5–20 ms.
- [ ] Pause ladder with the values from the research, a "pause length" multiplier and ±12% jitter; room tone generator (shaped noise at −62 dBFS).
- [ ] Biquad HP and LP plus a small Schroeder or FDN reverb for the System preset; true-peak limiter at −1 dBTP.
- [ ] BS.1770-4 integrated loudness (K-weighting plus gating). Unit-test it against EBU Tech 3341 reference signals.
- [ ] Per-voice gain calibration against a fixed reference passage, stored per engine version.

**2b. Engines**
- [ ] `cmd/voicehost` (cgo, Windows x64) wrapping sherpa-onnx ≥ 2.0.1: Kokoro `kokoro-multi-lang-v1_0` (sid 0–53, English voices only), `GenerateWithConfig` with `Sid`, `Speed` and phoneme codepoints.
- [ ] `internal/tts` sidecar client: spawn, pipes, idle kill, crash restart.
- [ ] SAPI engine through go-ole, rendering to a WAV stream. This is the zero-download fallback and lets the whole pipeline be built before any pack download works.

**2c. Voice packs**
- [ ] Embedded manifest (id, version, files, URL, size, SHA-256, licence).
- [ ] Downloads go through the existing `internal/fetch` client, with resume (Range) and progress events (`voicepack:progress`).
- [ ] Host mirrored copies on the InkShelfs GitHub releases, with SHA-256 pinned in the exe.
- [ ] Settings → **Voices** panel: packs, sizes, download and delete, a "Preview" button.

**2d. Listen service and bindings**
- [ ] `internal/listen.Session`, with the render goroutine on desktop.
- [ ] Service methods (§5), wired in [app.go](app.go) and in [mobile/mobile.go](mobile/mobile.go) `Call`.
- [ ] Extend `library.Reading` with `Seg` and `Ms`. The reader scrolls to `Seg` when you open a chapter, so one position serves both reading and listening.
- [ ] The chapter cache from §3.7: last 10 chapters / 500 MB, already-heard chapters deleted first, then least recently used. Excluded from backups (done).

**2e. Reader UI ([internal/reader/reader.go](internal/reader/reader.go))**
- [ ] Serve the audio routes: `/library/<slug>/audio/<ch>/block_NNN.wav` and `blocks.json` through the existing handler (`http.ServeFile` handles Range).
- [ ] Add a "Listen" button to the reader top bar. It opens a player bar with play/pause, ±15/30 s, previous/next sentence, previous/next chapter, speed (0.5–3x in 0.1 steps, `preservesPitch`), a scrubber with a "generated ahead" shade, and the sleep timer.
- [ ] Listen JS (embedded and served at `/library/_/listen.js`):
  - Queue blocks; on each `timeupdate`, map time to a segment and highlight it with `CSS.highlights`; auto-follow scrolling that pauses for 5 s after a manual scroll.
  - Tap a sentence to play from there.
  - In listen mode, swap chapters in place (decision E).
- [ ] `navigator.mediaSession` metadata (novel title, chapter, local cover) and its action handlers, or native SMTC if S3 failed.
- [ ] Main app: a "Listen" action on the novel page and the shelf card's "Continue", plus a mini-player on the shelf while audio is playing.

**2f. Sleep timer and auto-advance**
- [ ] Sleep timer:
  - Presets 5–60 min plus a custom value.
  - "End of chapter", "End of next chapter", "After N chapters".
  - +5/+15/+30 extensions; a 10 s volume fade before stopping.
  - "Off" is a state; "Cancel" is an action.
- [ ] Auto-advance skips locked, missing and untranslated chapters with a spoken notice.

**2g. Accessibility**
- [ ] Real `<button>`s with `aria-label`s; a range scrubber with `aria-valuetext` (for example "Chapter 12, 4 minutes of 18"); a polite live region for speed and timer changes; full keyboard support (Space, ←/→, Shift+←/→, [ / ]).

**2h. Release hygiene**
- [ ] CI step: `strings`/`nm` scan of the voicehost binaries and DLLs for `espeak` and `piper_phonemize`. The build fails on any match.
- [ ] `THIRD_PARTY_NOTICES.md` (Kokoro Apache-2.0, sherpa-onnx Apache-2.0, ONNX Runtime MIT, lexicon source).
- [ ] [build.ps1](build.ps1) builds `cmd/voicehost` separately and zips it into the pack. `InkShelfs.exe` stays cgo-free of sherpa.

**Exit:**
- A full chapter plays with media keys working, no audible seams, and a clearly distinct System voice.
- `narratebench` reports no dropped-word flags on the corpus.
- First audio comes in under 1.5 s after pressing Play on a warm sidecar.

### Phase 3: Android listen mode (~4–6 weeks)

**Engines**
- [ ] Phonon, using whichever route S2 picked:
  - **(a)** a Go static link, in which case the engine lives in `internal/tts`; or
  - **(b)** `libptts.so` built with `cargo-ndk` for `arm64-v8a` (plus `x86_64` for the emulator) behind a ~150-line JNI wrapper in C over `ptts.h`.
  - Prefer **(b)** over the Kotlin/JNA wrapper. It avoids adding Kotlin and JNA, and R8 reflection rules, to a Java-only project.
- [ ] `SystemTtsEngine`: the platform `TextToSpeech.synthesizeToFile`, chunked to `getMaxSpeechInputLength()`. Add the `TTS_SERVICE` entry to `<queries>`. It is used until the Phonon pack has downloaded.
- [ ] `SynthesisWorker` (one background thread): loop `core.call("ListenNextJob")` → synthesize → `core.call("ListenJobDone", …)`.

**Playback service**
- [ ] `ListenService extends MediaLibraryService`:
  - Manifest: `foregroundServiceType="mediaPlayback"`, permission `FOREGROUND_SERVICE_MEDIA_PLAYBACK`, and both the Media3 and `MediaBrowserService` intent actions.
  - Started **only** from a user tap, a notification or a media key.
- [ ] `ChapterPlayer extends SimpleBasePlayer`: wraps ExoPlayer's block playlist and presents **one chapter as one media item**, with the right duration and position. Speed uses `setPlaybackSpeed`, which preserves pitch.
- [ ] Stop rules:
  - Stay up through buffering and `AUDIOFOCUS_LOSS_TRANSIENT`.
  - Stop on `AUDIOFOCUS_LOSS`, at the end of content with no auto-advance, or on a pause from the system controls.
  - Media3 drops foreground state after 10 minutes paused.
- [ ] `onPlaybackResumption()` reads `reading.json` (chapter, segment, ms, speed) and uses the local cover as artwork.
- [ ] Headset and lock-screen controls; 30 s skips mapped to the next/previous commands.
- [ ] Battery-optimization exemption prompt, shown only after a session is killed (detected on the next launch).

**WebView bridge and build**
- [ ] [NovelBridge.java](android/app/src/main/java/com/novelarchiver/app/NovelBridge.java) gets `listenPlay`, `listenPause`, `listenSeek(seg)`, `listenSpeed` and `listenTimer`. The service pushes state back with `evaluateJavascript` into the same listen JS. The WebView is a remote control only.
- [ ] [build_apk.ps1](build_apk.ps1):
  - Set `CGO_LDFLAGS='-Wl,-z,max-page-size=16384'` around `gomobile bind`.
  - Run a `cargo-ndk` step.
  - Add `abiFilters` or per-ABI splits.
  - Check 16 KB alignment of every `.so`.
- [ ] Gradle: `androidx.media3:media3-session`, `media3-exoplayer`.
- [ ] Optional: Phonon on Windows in the sidecar, if S5 passed.

**Exit:**
- A 2-hour screen-off session on a mid-range phone with no stalls.
- `set-enable-hardening throw` shows no `AudioHardening` entries.
- 2-hour runs on a Samsung and a Xiaomi device are not interrupted.

### Phase 4: Content policy and pronunciation (~3 weeks)

- [ ] **System box modes:** read in full, first line only, changes only, or skip with a chime.
  - Default: read boxes up to N lines (default 4), chime past longer ones.
  - The full box always stays visible in read-along.
- [ ] **Changes only:** parse the box into label/value pairs and diff it against the same character's previous sheet in earlier chapters. Keep a per-novel stat index in `audio/stats.json`. Speak only the rises and new skills.
- [ ] **Author and translator notes:** read, skip, or move to the end of the chapter. Automatically skip boilerplate whose similarity to notes in earlier chapters is above a threshold (shingled Jaccard).
- [ ] Chime options (off, subtle, game) at 300 ms or less, bundled as tiny WAVs.
- [ ] **Pronunciation UI:**
  - A per-novel dictionary screen with a pre-filled "needs review" list from the detector.
  - Each entry has a respelling field, a phoneme field (advanced) and a Play preview.
  - **Long-press a word in the reader** to fix how it is spoken.
  - A "View spoken text" toggle (the developer view from Phase 1, made friendly).
- [ ] Each dictionary edit invalidates only the clips that contain that term (search the term in each clip's spoken text).

**Exit:** a human pass over the top 100 names in three novels judges at least 95% acceptable. Long stat sheets no longer appear in a default listen.

### Phase 5: Casting (~3–4 weeks)

- [ ] Modes: narrator only, narrator plus System (the default), full cast.
- [ ] Rule-based attribution for explicit quotes ("…," said X; X said, "…"; X asked), with alias resolution. Dialogue tags and action beats stay in the narrator's voice. Unattributed quotes use the narrator.
- [ ] `cast.json`: one map per engine (character → voice), aliases, a gender-matched minor-speaker pool, per-line overrides that survive re-scrapes (keyed by segment text hash).
- [ ] Cast screen:
  - Voice grades from Kokoro's VOICES.md shown next to each voice.
  - Preview each voice on real dialogue from this book.
  - Per-voice gain calibration runs when a voice is cast.
- [ ] Kokoro blended voices (for example 70% am_michael + 30% bm_george) appended to a custom `voices.bin`, **only if the layout check passes** (measurement #9).
- [ ] System DSP presets (clean, speaker, game) applied at block assembly.

**Exit:**
- A blinded A/B with 5–10 listeners prefers narrator plus System over narrator only.
- Recasting one character re-renders only that character's clips.

### Phase 6: Offline rendering and polish (~4 weeks)

- [ ] Bulk pre-render ("Render next N chapters", "Render whole novel" with a size estimate shown first):
  - Android: `mediaProcessing` FGS within the 6 h/24 h budget, with `onTimeout` → checkpoint and `stopSelf()`; WorkManager while charging.
  - Desktop: a job in the existing queue ([internal/service/jobs.go](internal/service/jobs.go)).
- [ ] Pinned chapters for offline listening ("Download the next 20 chapters for a flight"). They're kept outside the cache limits in §3.7, under their own size cap, until the user removes them.
- [ ] Opus at 24 kbps mono for cached blocks (about 1.6 MB a chapter), so the default cache can rise to about 50 chapters:
  - libopus through cgo in the sidecar on Windows.
  - Platform `MediaCodec` Opus plus a small Ogg muxer (or a libopusenc wrapper) on Android.
  - Keep a WAV rolling buffer for the current chapter.
- [ ] Estimated word highlighting: spread each sentence's duration over its words, in proportion to phoneme count.
- [ ] Breaths: a per-voice bank of 5–10 inhalations, before paragraphs only, 10–20 dB under speech. **Off by default unless the A/B wins.**
- [ ] Kokoro HQ pack on Android flagships, pre-render only, with a device tier check from a quick benchmark on first use.
- [ ] Go-side G2P that emits phoneme codepoints, so pronunciation is identical on both platforms (pulled earlier if S1 failed).
- [ ] A per-novel usage view: cache size per book, "Clear audio".

**Exit:** a 50-chapter render survives being interrupted and resumes. The cache stays within its cap.

### Phase 7: Optional intelligence (later)

- Implicit-dialogue attribution, desktop only: ModernBookNLP or a local LLM limited to the cast list. Results are written into `cast.json` overrides, which Android then uses.
- Android Auto, via the `MediaLibraryService` browse tree.
- Accelerators: QNN HTP for sherpa and Phonon.
- **Gate:** about 90% attribution accuracy on a hand-labelled set of 20–50 translated LitRPG chapters.

**Total for Phases 0–6:** roughly 5–7 months for one developer. Every phase from 2 onward ships something users can try.

---

## 5. Service API

These are added to `service.Service`, exposed as Wails bindings on `App`, and routed through `mobile.Core.Call`.

| Method | Phase | Notes |
|---|---|---|
| `VoicePacks() []VoicePack` | 2 | Installed, available, size, licence |
| `DownloadVoicePack(id)`, `DeleteVoicePack(id)` | 2 | Emits `voicepack:progress` |
| `ListenOpen(slug, ch, fromSeg) ListenInfo` | 2 | Script summary, block list, engine, voices |
| `ListenNextJob() Job` / `ListenJobDone(id, path, rate, err)` | 2–3 | Pull loop. On desktop it is internal only; Android calls it from Java. |
| `ListenBlocks(slug, ch) []Block` | 2 | Ready blocks plus segment time offsets |
| `SetListenPosition(slug, ch, seg, ms)` | 2 | Writes `reading.json` |
| `PreviewSpeech(text, engine, voice) path` | 2 | Voice preview and dictionary preview |
| `AudioCacheUsage()`, `ClearAudioCache(slug)` | 2 | |
| `GetPronunciations(slug)`, `SavePronunciation(slug, entry)`, `DetectNames(slug)` | 4 | |
| `GetCast(slug)`, `SaveCast(slug, cast)` | 5 | |
| `PrerenderNovel(slug, from, to)` | 6 | Queue job |

Events: `listen:block-ready`, `listen:buffering`, `listen:error`, `voicepack:progress`, `listen:prerender-progress`.

**Settings additions** (a `Listen` sub-struct in [settings.go](internal/service/settings.go)):
- Engine and voice per role.
- Default speed, speed step, pause multiplier.
- System box policy and line threshold; chime level; author-note policy.
- Auto-advance, skip lengths, default sleep timer.
- Audio cache: chapters to keep (default 10), size cap (default 500 MB); see §3.7. Breaths (off).

---

## 6. Testing strategy

1. **Unit:** normalizer rules, segmenter golden files, offset round-trip, chunker limits, BS.1770 against EBU reference signals, cache-key stability, LRU eviction.
2. **On every render (built in):** the duration check from §3.6, with flagged clips logged to `audio/flags.json` and shown in the developer view.
3. **Desktop harness, `cmd/narratebench`:**
   - Render the 30-chapter corpus.
   - Optionally transcribe it with whisper.cpp large-v3-turbo; report per-sentence WER and CER.
   - Check glossary terms by phonetic similarity rather than exact match.
   - Run before each release and whenever the normalizer, glossary or engine version changes.
4. **Automatic MOS (UTMOS):** only for catching regressions when voices, chunking or DSP change. Never for shipping decisions.
5. **Human:** blinded A/B with 5–10 listeners on 2-minute and 10-minute excerpts for each audible default: engine, System DSP, pause ladder, breaths.
6. **Platform:** Android hardening in `throw` mode, 2-hour screen-off runs on OEM devices, gaplessness on 2–3 Bluetooth headsets, SMTC flyout and lock screen on Windows 11.

### The research's 18 measurements, by phase
| Phase 0 | Phase 2 | Phase 3 | Phase 4–5 | Phase 6 |
|---|---|---|---|---|
| Kokoro OOV (S1), Phonon phone speed (S2), Phonon x86 (S5), lexicon reload (S4), WebView2 SMTC (S3), lexicon licence (S7), Phonon voice list (S2), Kokoro mid-range RTF | espeak symbol scan, loudness across voices | Android 17 hardening, 16 KB alignment, OEM killers, Bluetooth joins | name pronunciation ≥ 95%, `voices.bin` blending, blinded preferences | Kokoro int8 vs fp32 on ARM |

---

## 7. Risks and fallbacks

| Risk | Likelihood | Fallback |
|---|---|---|
| Kokoro drops OOV words more often than expected | Medium–high | Go fallback G2P → phoneme codepoints; route flagged sentences to Phonon or SAPI |
| Phonon's vendor speed claims don't hold on mid-range phones | Medium | Kokoro pre-render while charging, plus system TTS live |
| WebView2 doesn't forward Media Session to SMTC | Medium | Go playback (`oto`) plus native SMTC through WinRT interop |
| Wails AssetServer doesn't honour Range for `<audio>` | Low–medium | Smaller blocks (≤ 20 s) and seek by block plus offset; or blob URLs fed from Go |
| Media3 block joins are audible over Bluetooth | Medium | Continuous room tone; a custom concatenating `MediaSource` |
| OEM battery killers | High on some brands | Exemption prompt after the first kill; a short resume path |
| Cache size grows out of control | High without a cap (about 25–50 MB per chapter) | The chapter cache in §3.7: last 10 chapters / 500 MB, already-heard chapters deleted first, clips dropped after rendering; Opus in Phase 6 |
| sherpa-onnx 2.x artifact pulls in GPL code again | Low | Version pin plus the CI symbol scan |
| Voice pack hosting links break | Low | Mirror on our own releases, with SHA-256 pinned |

---

## 8. Decisions this plan assumes (change any before Phase 2)

1. **Voice packs are mirrored on InkShelfs GitHub releases** rather than linked upstream. This gives stable URLs and a place for licence files.
2. **Android ships arm64-v8a only** in release builds (`x86_64` in debug, for the emulator).
3. **The Windows sidecar** is a separately downloaded binary, not embedded in the exe.
4. **Rendered audio is a cache:** the last **10 chapters**, at most **500 MB** per device (5 / 250 MB on Android), deleting already-heard chapters first, then least recently used (§3.7). The next chapter is rendered ahead while you listen.
5. **The first Android release uses Phonon** with system TTS as a fallback. Kokoro on Android waits for Phase 6.
6. **Audio export is out of scope.** InkShelfs plays audio and does not produce audiobook files.
