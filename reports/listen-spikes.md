# Listen mode spikes: results

Phase 0 of [AUDIOBOOK_PLAN.md](../AUDIOBOOK_PLAN.md). One section per spike, newest first.

---

## S2: Phonon 31M on a budget Android phone (29 Nov 2026)

**Setup**
- **Phone:** realme RMX3710, MediaTek MT6769H (2× Cortex-A76 at 2.0 GHz plus 6× Cortex-A55 at 1.8 GHz, with dotprod and fp16), 5.6 GB RAM, Android 15 (SDK 35), on USB power. Battery Saver was off.
- **Runtime:** `libptts_ffi.so`, the same xn-ptts commit as Windows, built for `aarch64-linux-android` with the NDK 29 clang, `+dotprod,+fp16`, and **16 KB-aligned** LOAD segments (`0x4000`). It is 7.5 MB. Cargo was pointed at the NDK directly; `cargo-ndk` wasn't needed.
- **Test:** a cgo benchmark run over `adb` from `/data/local/tmp`, with no app ([spikes/phonon-s2](../spikes/phonon-s2)). It used the same 180 units as S1 and S5, with the Miles voice.

| Setup (20 units unless noted) | RTF | Keeps up to | First audio (median) | Peak RAM |
|---|---|---|---|---|
| 1 thread | 1.26 | 0.8x | 313 ms | 209 MB |
| 2 threads, pinned to the 2 A76 cores | 1.33 | 0.8x | 195 ms | 232 MB |
| 2 threads | 1.18 | 0.8x | 274 ms | 244 MB |
| 4 threads | 0.92 | 1.1x | 192 ms | 298 MB |
| 8 threads | 0.86 | 1.2x | 164 ms | 415 MB |
| **8 threads, all 180 units (sustained, about 11 min of audio)** | **0.90** | **1.1x** | 187 ms | 471 MB |
| 4-bit model (`model.q4k.gguf`, 4 / 8 threads) | 0.93 / 0.86 | — | ~195 ms | 311 / 438 MB |

- **Heat:** the battery went from 35.5 °C to 37.1 °C over the sustained run, so there was no meaningful throttling.
- **The 4-bit model doesn't help.** It needed a one-line patch to load, which was reverted afterwards. Phonon is limited by computation, not memory bandwidth, on this chip.
- **Sample:** `spikes/phonon-s2/out/phone_phonon_eldr_ch3.wav` is the first 20 lines as the phone made them.

### Verdict

On a budget phone, Phonon **only just keeps up at 1x** when using every core. That misses the plan's S2 bar (RTF under 0.33 on mid-range) by a wide margin. The vendor's 24x is a flagship (Snapdragon 8 Elite) number. **Phonon is still the Android voice:** it is the fastest permissively licensed option (Kokoro would be several times slower), it starts speaking in under 200 ms, and its quality is the same as on the desktop. But Android listening must be built around **rendering ahead**, not rendering live.

### What changes in Phase 3

| Item | Decision |
|---|---|
| Device tier | On first use, synthesize two test sentences and store the phone's RTF. **≤ 0.5:** live, like the desktop. **0.5–1.0** (this phone): "prepare ahead". **> 1.0:** the system voice (`TextToSpeech`) for live listening, with Phonon only for chapters prepared ahead. |
| Prepare-ahead mode | While a chapter plays, keep rendering the following chapters (the §3.7 cache already keeps them). Start playback once at least about 30 s is ready. Live playback is capped at about 1/RTF (1.1x here); any speed works for chapters already rendered, since speed is applied at playback. |
| Background rendering | Use all cores when charging or idle (a `mediaProcessing` foreground service or WorkManager job, as planned for Phase 6, now needed in Phase 3), and 4 threads while playing, to keep the phone responsive and cool. |
| Memory | 8 threads peaks at about 470 MB. Stay at 4 threads when the phone reports low memory (`ActivityManager.isLowRamDevice` / `MemoryInfo.lowMemory`). |
| Build | `build_apk.ps1` gets an ARM64 Cargo step using the NDK clang (the same flags as here). The library is 16 KB aligned, which Android 15 needs. Only `arm64-v8a` ships, plus `x86_64` for the emulator. |

---

## S5: Phonon 31M on Windows (27 Nov 2026)

**Setup**
- **Machine:** the same as S1 (Ryzen 5 5500U, 5.85 GB RAM, about 0.9 GB free).
- **Runtime:** `xn-ptts` at commit `45432e0` (23 Nov 2026), built from source as `ptts_ffi.dll` with Rust 1.100.0 using the **GNU** toolchain. No MSVC is installed; the MSYS2 MinGW toolchain is enough. Called from Go with cgo ([spikes/phonon-s5](../spikes/phonon-s5)).
- **Model:** `gradium/phonon-31m-en` at `8f7a37c`: `config.json`, `tokenizer.json`, `model.q8.gguf` (64.5 MB), `default-voice.safetensors`. Licence: Apache-2.0.
- **Voices:** the 37 English voices from `gradium/phonon-voices` at `0ee1720` (Apache-2.0), 9.2 MB in total.
- **Text and units:** the same chapters and units as S1, so the numbers compare directly.

### Verdict

**Phonon should be the desktop default voice.** It keeps up with fast playback on one core, starts speaking almost at once, uses less memory than Kokoro and never drops a word. Kokoro becomes the optional "HQ, rendered ahead" voice, if listeners prefer it once both have been heard side by side.

| | Kokoro, sherpa-onnx 2.0.3 (S1) | **Phonon 31M, xn-ptts** |
|---|---|---|
| RTF at 1 / 2 / 4 / 6 threads | — / 1.84 / 1.09 / 4.09 | **0.418 / 0.394 / 0.344 / 0.354** |
| Keeps up to (4 threads) | 0.9x | **2.9x** (2.4x on a single thread) |
| First audio | 2.0 s (cold, first clause) | **169 ms cold; 60 ms median, 86 ms p95** |
| Load time | 3.8–6.4 s | **0.2–0.4 s** |
| RAM after load / peak | 346 / 513 MB | **130 / 255 MB** (1 thread), 359 MB (4 threads) |
| Engine binary | 23 MB of DLLs (`sherpa-onnx-c-api`, `onnxruntime`) | **16 MB** `ptts_ffi.dll`, no other DLLs. A 45 MB static library is also built. |
| Model download | 350 MB (366 MB once trimmed to English) | **74 MB** (model 64.5 MB, plus 37 voices) |
| Dropped words | about 5% without the Go phonemizer | **none.** Plain text goes in, and its own normalizer reads "Lv. 45" and "STR 15 to 17". |
| English voices | 28, of which 4 grade B− or better | **37:** 12 US, 13 UK, 12 character voices (wizard, dragon, knight, Snow Queen…) |

- **The duration check flagged 23 of 180 units, all as *too long*.** Every one is a very short line ("Poke.", "Ow.", "Dim!"), where Phonon's leading and trailing silence dominates. None came out too short.
- **Phonon's median speech rate is 15.3 characters per second, against Kokoro's 19.6.** Its voices speak more slowly or pad more, so the speed control will matter.
- **It missed the S5 pass bar (RTF under 0.2 on 4 threads),** but the bar was set for 3x listening with headroom. At 2.4–2.9x real time it covers almost all listening speeds. For 3x and above, render one block ahead.
- **More threads barely help** (1 thread 0.418, 6 threads 0.354). Run it on **1–2 threads**: that keeps memory near 255–295 MB and leaves the PC responsive.

### Decisions

| Plan item | Decision |
|---|---|
| Windows default voice | **Phonon 31M on 1–2 threads.** Narrator and System voices come from the 37 English voices. Sample used: narrator Miles (US male), System Maeve (UK female). |
| Kokoro | Optional "HQ" pack, rendered ahead, fed by `internal/narrate/phonemize`. Keep it only if blind listening prefers it. |
| Voice host on Windows | The `inkshelfs-voice.exe` sidecar loads `ptts_ffi.dll`. The Phonon pack (74 MB) becomes the default download. |
| Build | `cargo build --release -p ptts-ffi` with the GNU toolchain, about 5 minutes. The repo's `.cargo/config.toml` builds for `target-cpu=native`. A shipped build must set `RUSTFLAGS="-C target-cpu=x86-64-v3"` (or v2 for older CPUs) and be re-measured. |
| Pronunciation | Phonon takes text only, so glossary entries need a respelling for it. Phonemes are for Kokoro only, as planned. |
| Still open | Blind listening: Phonon against Kokoro (with the Go phonemizer) on the same chapters, and the choice of narrator and System voices. The phone side is S2. |

**Listening files** (`spikes/phonon-s5/out/`):
- `phonon_*_ch3/ch4.wav`: chapter openings, Miles narrating and Maeve as the System.
- `phonon_names.wav`: the word-drop sentences from S1.
- `phonon_voice_lineup.wav`: all 37 voices reading one LitRPG line, 6.7 minutes.

---

## S3: WebView2 media session and seeking (27 Nov 2026)

**Setup:** a minimal Wails v2.17.1 app ([spikes/webview2-s3](../spikes/webview2-s3)) that hosts WebView2 exactly like InkShelfs (embedded assets plus an `AssetServer.Handler`, served with `http.ServeFile`). The page plays a 103 s Kokoro chapter WAV through `<audio>` and sets `navigator.mediaSession` metadata, artwork, action handlers and `setPositionState`. Windows' side was read and driven through the WinRT `GlobalSystemMediaTransportControlsSessionManager`, the same session data the media flyout, lock screen and media keys use. WebView2 runtime: Edge 158.

### Verdict

**Keep `<audio>` plus `navigator.mediaSession` in the page.** Native SMTC from Go is not needed.

| Check | Result |
|---|---|
| Seeking through the in-process asset handler | **Works.** WebView2 requests `Range: bytes=0-` and gets `206` with `Content-Range`. Seeks to 60 s and back to 20 s were instant. |
| Speed | `playbackRate = 1.5` with `preservesPitch = true` |
| Windows media session | **Works.** While playing, the page is the **current** session: title "Chapter 3: Status Open!", artist, cover thumbnail, position 20.0 s of 103.1 s, rate 1.5. Pause, next, previous and seek are enabled. |
| Flyout and SMTC buttons → page | Pause, play, seek-to-position, next and previous all reached the page's `mediaSession` action handlers |
| Fast-forward / rewind | **Not forwarded.** SMTC accepts the command but WebView2 never calls `seekforward`/`seekbackward`. ±30 s skips must come from next/previous or from on-screen buttons. |
| Hardware media keys | **Work, with Windows' usual routing.** The key goes to whichever app is the *current* session. The Next key reached the page. One Play/Pause press went to another app (YouTube), which had just become current again. That is normal Windows behaviour, the same as Spotify next to a browser. |
| Autoplay | **Blocked** (`NotAllowedError`) until there is user input. Wails offers no way to pass `--autoplay-policy`, and the `WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS` environment variable is ignored. Fine for a Listen button, but auto-advance must reuse the same `<audio>` element. |
| Full page navigation | **Kills playback and removes the Windows media session.** |
| App identity in the flyout | The session belongs to **`msedgewebview2.exe`**, not InkShelfs, because WebView2 plays audio in its own process. |
| Album field | Set to "InkShelfs" but shows empty (minor) |
| Lock screen | Not tested, to avoid locking the user's PC. It reads the same SMTC session the flyout does, so the risk is low. |

### Decisions

| Plan item | Decision |
|---|---|
| Decision E (keep the page alive in listen mode) | **Confirmed and required.** Chapter changes swap the content in place (fetch the fragment, replace `<main>`, `history.replaceState`). A navigation would stop audio and drop the media controls. |
| Media keys / SMTC | Use `navigator.mediaSession` with `setPositionState`. Map `nexttrack`/`previoustrack` to next and previous *chapter*, and put ±15/30 s on the player bar and keyboard shortcuts. |
| Block files (30–60 s WAV) | Fine as is. Range works, and each block is small enough to load whole. |
| First play | Starts from the Listen button (a click). Every later chapter and block plays on the same element without another gesture. |
| Follow-up (low priority) | See whether the flyout can name InkShelfs instead of "msedgewebview2.exe", for example with an AppUserModelID on the Start-menu shortcut, or once the app is packaged. |

---

## Word-drop fix: Go phonemizer (27 Nov 2026)

`internal/narrate/phonemize` builds Kokoro phonemes in Go, and listen mode passes them as `PhonemeCodepoints`. It never sends text to sherpa. Every word gets a pronunciation from, in order: glossary phonemes, Kokoro's lexicon, suffix rules on a lexicon word, glossary respelling, pinyin rules, then English letter-to-sound rules for names.

- **Whole local library** (`TestLibraryCoverage`): 1,627,693 spoken words, **0 without phonemes**, and every phoneme is in `tokens.txt`.
  - 95.0% come straight from the lexicon.
  - 2.2–2.5% come from suffix rules ("wanted", "monsters").
  - 2.4–2.8% are guessed by name rules (Soren sˈOɹən, Latifa lətˈifə, Evangeline əvˈænʤəlɪn, Ryan ɹˈIən).
  - The guessed words are about 1,000 and 600 distinct names per book. The spoken-text view (`?spoken=1`) lists them as "guessed", ready for the pronunciation screen.
- **Kokoro audio** (`kokoro-s1 fixed`): **0 "OOV word skipped" lines**, and 0 of 55 chapter clips were too short.
  - "The monsters wanted minutes.": 0.63 s → 1.59 s.
  - "Soren looked at Ethea and smiled.": 1.32 s → 1.88 s.
  - "Wanted.": 0.25 s → 0.78 s.
  - Samples: `spikes/kokoro-s1/out/fixed_*.wav`.
- **Also fixed on the way:**
  - "the" is now ðə before a consonant and ði before a vowel.
  - The article "a" is now ə, not the letter name eɪ.
  - A lone shouted word ("AGH!") is read as a cry, not spelled out.
- **Still open:** the name rules are a first draft. They will be wrong for some names, especially non-English ones like "Kitsune". Phase 4's pronunciation screen is where people fix those, and fixes take effect at once, with no engine reload.

---

## S1: Kokoro-82M v1.0 on sherpa-onnx 2.0.3, Windows (27 Nov 2026)

**Setup**
- **Machine:** AMD Ryzen 5 5500U (6 cores, 12 threads), 5.85 GB RAM, on mains power, Balanced power plan. Normal apps were open (Edge, IDE, Grammarly), leaving **0.65 GB of RAM free**.
- **Engine:** `github.com/k2-fsa/sherpa-onnx-go-windows/v2` v2.0.3, published 22 Nov 2026. The 1.x module path stops at v1.13.8, which still contains espeak-ng. 2.x lives under the `/v2` import path.
- **Model:** `kokoro-multi-lang-v1_0.tar.bz2` from k2-fsa `tts-models` releases: 349,886,476 bytes, 384 MB extracted, 54 speakers, 24 kHz.
- **Voices:** af_heart (sid 3) as narrator, bf_emma (sid 21) as the System voice.
- **Text:** real chapters from the local library, run through `internal/narrate` (segmenting, normalization) and `narrate.Units` (chunking).
- **Spike code:** [spikes/kokoro-s1](../spikes/kokoro-s1). It is its own Go module, so the engine and its DLLs never reach the app build.

### Verdict

Kokoro's voice works, but there are two problems that change the plan:

1. **sherpa-onnx 2.x silently drops every word that isn't in `lexicon-us-en.txt`,** and the lexicon is missing many ordinary inflected forms. Without a fix, about **1 spoken word in 21** disappears.
2. **On this laptop, Kokoro is not fast enough to play live.** The best run was RTF 1.09, slower than real time.

The fix for the first problem is proven: Go builds the phonemes itself and passes them as `PhonemeCodepoints`. The second problem makes spike S5 (Phonon on Windows) the deciding one for the desktop default.

### 1. Unknown words are dropped, not guessed

The sherpa log for each one reads `OOV word skipped: 'wanted'`. Durations from [out-drop.txt](../spikes/kokoro-s1/out-drop.txt):

| Text | Audio |
|---|---|
| "The monster wants a minute." | 1.33 s |
| "The monsters wanted minutes." | **0.63 s** (only "The" is spoken) |
| "He looked at her and smiled." | 1.41 s |
| "Soren looked at Ethea and smiled." | 1.32 s (both names missing) |
| "She reached level forty-five today." | 1.92 s |
| "She reached Lv. 45 today." | **1.19 s** (raw text; our normalizer already fixes this) |
| "Want." / "Wanted." | 0.68 s / **0.25 s** (silence) |

The lexicon has 178,401 entries but is patchy. It has `walked`, `cats` and `believe`, but not `wanted`, `wants`, `students`, `monsters`, `minutes`, `believed`, or common names such as Ryan, Clara, Craig, Zoe and Elaine.

**How much of the library is affected** ([out-oov.txt](../spikes/kokoro-s1/out-oov.txt), [out-oov2.txt](../spikes/kokoro-s1/out-oov2.txt)). Counts are of spoken words after `normalize`:

| Book | Words | Unknown to Kokoro | After Go suffix rules | What's left |
|---|---|---|---|---|
| Endless Leveling Done Right (859 ch.) | 1,148,963 | 4.87% | **2.42%** | 978 distinct, nearly all names |
| Investing in My Crippled Wife (414 ch.) | 478,831 | 5.01% | **2.79%** | 470 distinct, nearly all names |

The suffix rules are about 80 lines of Go in `spikes/kokoro-s1/main.go` (`morph`). They build -s/-es/'s, -ed, -ing, -er/-est, -ly and -ness forms from the base word's phonemes, with the usual spelling rules (e-drop, y→i, doubled consonants). Every common word in the "unknown" list is fixed by them. What remains is character and place names (Renard, Latifa, Soren, Ethea, Aetherion), their possessives, and interjections (urgh, hehe).

**The fix works in the engine.** Passing Go-built phonemes through `GenerationConfig.PhonemeCodepoints` restores the audio ([out-phon.txt](../spikes/kokoro-s1/out-phon.txt)):

| Text | sherpa lexicon path | Go phonemes |
|---|---|---|
| The monsters wanted minutes. | 0.63 s | **1.66 s** |
| The students believed him. | 0.81 s | **1.44 s** |
| Alex opened the door, and the goblins charged towards him. | 1.87 s | **2.96 s** |
| He looked at her and smiled. (control: all words known) | 1.41 s | 1.37 s |

### 2. Speed: slower than real time on a mid-range laptop

Results from [out-bench4.txt](../spikes/kokoro-s1/out-bench4.txt), [out-bench2.txt](../spikes/kokoro-s1/out-bench2.txt) and [out-bench6.txt](../spikes/kokoro-s1/out-bench6.txt). Each run used real chapters (ELDR ch. 3 and 300, Crippled Wife ch. 4), af_heart voice, at 1.0x.

| Threads | Units | Audio | Synthesis | RTF | Keeps up to | Peak RAM |
|---|---|---|---|---|---|---|
| 2 | 75 | 256 s | 471 s | 1.84 | 0.5x | 589 MB |
| **4** | 180 | 609 s | 662 s | **1.09** | **0.9x** | 513 MB |
| 6 | 75 | 256 s | 1,046 s | 4.09 | 0.2x | 513 MB |

- **Load time:** 3.8–6.4 s. RAM is 346 MB right after load.
- **First audio** (cold, first clause of the chapter, 1.7 s of speech): **2.0 s** at 4 threads, against the plan's 1.5 s target.
- **Why 6 threads was so slow:** with only 0.65 GB of RAM free, it was very likely paging. These are honest numbers for a 6 GB laptop with everyday apps open, not best-case numbers. A run with other apps closed would probably be faster, but users won't close their browser to listen.
- **Why this differs from the research:** the research quoted RTF 0.21 at 4 threads on a Ryzen 9 7950X3D desktop. A 15 W mobile Zen 2 chip is around 5x slower.

### 3. Licence and binaries

- **Engine DLLs:** `sherpa-onnx-c-api.dll` (4.8 MB), `onnxruntime.dll` (17.8 MB) and `sherpa-onnx-cxx-api.dll` (0.3 MB, not needed), about 23 MB in total.
- **No espeak-ng code is linked.** A scan for espeak-ng API symbols (`espeak_ng_*`, `espeak_Initialize`, `espeak_TextToPhonemes`, `espeak-ng-data`, `piper::phonemize`) found nothing in any of the three DLLs.
- **The CI scan must match symbol names, not the bare word "espeak".** A case-insensitive "espeak" matches `OfflineSpeakerDiarization` and some deprecation messages, which would be false alarms.
- **The model tarball still contains `espeak-ng-data/`** (GPL data that 2.x no longer reads) plus the Chinese dictionaries. When we mirror the pack, ship only `model.onnx`, `voices.bin`, `tokens.txt`, `lexicon-us-en.txt`, `lexicon-gb-en.txt` and `LICENSE`. That is about 366 MB.
- **S7 (licence of `lexicon-us-en.txt`) is still open.** Its phoneme set (ᵊ, ᵻ, O, I) matches misaki's dictionaries, which are Apache-2.0, but that is unverified.

### 4. Other findings

- **sherpa prints a warning for `Kokoro.Lang`:** it is deprecated and ignored in 2.x, because the lexicon files decide the language. Leave it unset.
- **The duration check is weak for single dropped words.** It flagged 6 of 180 units, including "Serenya inquired." at 0.35x and "Arcana..." at 0.45x. One missing word in a 30-word sentence is invisible to it. The reliable detector is a Go pre-pass against the same lexicon file, which is exact.
- **Build environment:** cgo with MSYS2 gcc fails silently inside Git Bash in this setup, but works from PowerShell, which `build.ps1` already uses.

### Decisions

| Plan item | Decision |
|---|---|
| S1 gate ("OOV over ~2% → Go G2P moves into Phase 1") | **Tripped.** Build a Go phonemizer in `internal/narrate/phonemize`. It does lexicon lookup, then suffix rules, then the per-novel and user dictionary, then a letter-to-sound fallback for names. It always feeds Kokoro through `PhonemeCodepoints`, never through sherpa's text path. |
| S4 (lexicon reload time) | **Moot.** Dictionary edits change our phonemes, not engine files, so the engine never needs reloading. |
| Names | The detector already finds the remaining unknown words. They need phonemes from a rule-based English letter-to-sound pass (Phase 4 adds user review). Optionally, CMUdict (BSD licence) covers common Western names such as Ryan, Clara and Elaine, but it is another download, so ask first. |
| Windows default voice | **Not Kokoro live** on mid-range laptops. Run **S5 (Phonon via `ptts-ffi` on Windows) next**: if its RTF is under 0.2 here, Phonon becomes the desktop default and Kokoro the "HQ, rendered ahead" option. Add a short benchmark on first use to pick the tier per PC. |
| Sidecar process | **Confirmed.** About 500 MB on a machine with 0.65 GB free means it must be killable when idle and kept out of the main process. |

### Files

All of these are git-ignored.
- **Listening samples:** `spikes/kokoro-s1/out/*.wav`.
  - `sample_*` are about 100 s chapter openings: af_heart narrating, bf_emma as the System, with a rough pause ladder. They use sherpa's text path, so dropped words are audible.
  - `drop_*` are the word-drop pairs above.
  - `phon_*` are the Go-phoneme versions.
- **Model:** `%LOCALAPPDATA%\InkShelfs\voices\kokoro-multi-lang-v1_0\`. The downloaded tarball is in `voices\_download\` (350 MB) and can be deleted.
