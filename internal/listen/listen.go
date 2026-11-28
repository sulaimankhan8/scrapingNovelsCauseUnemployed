// Package listen renders chapters to audio for listen mode.
//
// A chapter becomes a series of block files (audio/<ch>/block_NNN.wav) plus
// blocks.json, which says where every sentence starts and ends inside each
// block, so the reader can highlight the sentence being spoken and start
// playback from any sentence. Blocks ramp up in length — the first holds just
// the opening clause, then about 8 s, 20 s and 45 s — so playback starts
// within a second or two while the rest renders ahead.
//
// Every synthesized clip is cached by (engine, model version, voice, text).
// Changing a pause, the System preset or a voice's gain only re-mixes blocks;
// re-scraping a chapter re-synthesizes only the sentences whose text changed.
package listen

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"novelarchiver/internal/audio"
	"novelarchiver/internal/library"
	"novelarchiver/internal/narrate"
	"novelarchiver/internal/narrate/lexicon"
	"novelarchiver/internal/tts"
)

// Version changes whenever the block layout or mixing changes in a way that
// makes old blocks wrong.
const Version = 1

// Roles maps the script's speakers to engine voices.
type Roles struct {
	Narrator string `json:"narrator"`
	System   string `json:"system"`
	Note     string `json:"note,omitempty"` // empty: the narrator reads notes
}

func (r Roles) voice(speaker string) string {
	switch speaker {
	case narrate.SpeakerSystem:
		if r.System != "" {
			return r.System
		}
	case narrate.SpeakerNote:
		if r.Note != "" {
			return r.Note
		}
	}
	return r.Narrator
}

// DefaultPauses is the starting pause ladder in milliseconds (see the
// research report); the listener's pause-length setting scales it.
var DefaultPauses = map[narrate.Pause]int{
	narrate.PauseClause: 220, narrate.PauseSentence: 480, narrate.PauseSpeaker: 520,
	narrate.PauseLine: 420, narrate.PauseParagraph: 900, narrate.PauseSystem: 480,
	narrate.PauseBeat: 1000, narrate.PauseTitle: 1500, narrate.PauseScene: 1800, narrate.PauseEnd: 2500,
}

// Config shapes how chapters sound.
type Config struct {
	Roles        Roles
	SystemPreset audio.Preset
	// GainDB is each voice's calibration offset (voice name -> dB), so all
	// voices sit at the same loudness.
	GainDB      map[string]float64
	PauseFactor float64 // 1 = default pauses
	JitterPct   float64 // pause variation; default 12
}

// Renderer turns chapters into blocks.
type Renderer struct {
	Store    *library.Store
	Engine   tts.Engine
	Glossary *lexicon.Glossary
	Config   Config

	mu sync.Mutex // one render at a time per renderer (the engine is serial)

	cfgMu sync.Mutex // Config may change (Settings) while a render runs

	liveMu sync.Mutex
	live   *Chapter // a copy of the chapter being rendered, for status polls
	liveID string
}

// Live returns the blocks written so far for the chapter being rendered,
// without touching blocks.json (which a poll must not hold open on Windows
// while the renderer replaces it).
func (r *Renderer) Live(slug string, ch int) *Chapter {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	if r.live == nil || r.liveID != fmt.Sprint(slug, "/", ch) {
		return nil
	}
	c := *r.live
	c.Blocks = append([]Block(nil), r.live.Blocks...)
	return &c
}

func (r *Renderer) setLive(slug string, ch int, c *Chapter) {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	if c == nil {
		r.live, r.liveID = nil, ""
		return
	}
	cp := *c
	cp.Blocks = append([]Block(nil), c.Blocks...)
	r.live, r.liveID = &cp, fmt.Sprint(slug, "/", ch)
}

// SegTime places a sentence inside a block, in milliseconds from the start
// of that block. A sentence split over two blocks appears in both.
type SegTime struct {
	ID    int `json:"id"`
	Start int `json:"start"`
	End   int `json:"end"`
}

// Block is one audio file of a chapter.
type Block struct {
	Index      int       `json:"index"`
	File       string    `json:"file"`    // name inside the chapter folder
	StartMs    int       `json:"startMs"` // offset from the chapter start
	DurationMs int       `json:"durationMs"`
	Segs       []SegTime `json:"segs"`
}

// Chapter is blocks.json.
type Chapter struct {
	Version    int     `json:"version"`
	Key        string  `json:"key"` // changes when anything that affects the audio changes
	Chapter    int     `json:"chapter"`
	Title      string  `json:"title"`
	Blocks     []Block `json:"blocks"`
	DurationMs int     `json:"durationMs"`
	Complete   bool    `json:"complete"`
	Segments   int     `json:"segments"`
}

// Progress reports one finished block and how long the chapter has taken.
type Progress struct {
	Block   Block
	Elapsed time.Duration
}

// ErrNoText means the chapter has no saved English text to narrate.
var ErrNoText = errors.New("this chapter has no saved English text to narrate")

// ChapterDir is where a chapter's blocks live.
func (r *Renderer) ChapterDir(slug string, ch int) string { return chapterDir(r.Store, slug, ch) }

func chapterDir(st *library.Store, slug string, ch int) string {
	return filepath.Join(st.AudioDir(slug), fmt.Sprintf("%04d", ch))
}

// clipPath keeps a chapter's clips inside its own folder, so deleting the
// folder frees everything the chapter used (see Cache). Clips only live
// while the chapter renders: they let a cancelled render resume cheaply.
func (r *Renderer) clipPath(slug string, ch int, key string) string {
	return filepath.Join(r.ChapterDir(slug, ch), "clips", key+".pcm")
}

// Script builds the narration script for a saved chapter.
func (r *Renderer) Script(b *library.Book, ch int) (*narrate.Script, error) {
	var body string
	var err error
	if b.Foreign() {
		body, err = r.Store.ReadTranslation(b.Slug, ch)
	} else {
		body, err = r.Store.ReadChapter(b.Slug, ch)
	}
	if err != nil {
		return nil, ErrNoText
	}
	title := ""
	for _, c := range b.Chapters {
		if c.Number == ch {
			title = c.Title
		}
	}
	s, err := narrate.Build(body, narrate.Options{Chapter: ch, Title: title})
	if err != nil {
		return nil, err
	}
	s.SourceHash = narrate.HashSource(body)
	return s, nil
}

// Load returns a chapter's blocks.json, if one has been written.
func (r *Renderer) Load(slug string, ch int) (*Chapter, error) {
	data, err := os.ReadFile(filepath.Join(r.ChapterDir(slug, ch), "blocks.json"))
	if err != nil {
		return nil, err
	}
	var c Chapter
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (r *Renderer) key(s *narrate.Script) string {
	h := sha256.New()
	cfg, _ := json.Marshal(r.config())
	fmt.Fprintf(h, "v%d|n%d|%s|%s|%s|%s|", Version, narrate.Version, s.SourceHash, r.Engine.Name(), r.Engine.Version(), cfg)
	if r.Glossary != nil {
		fmt.Fprintf(h, "g%d", r.Glossary.Len())
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (r *Renderer) config() Config {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	return r.Config
}

// SetConfig changes how chapters sound from the next render on. Chapters
// rendered with other settings are no longer fresh and render again.
func (r *Renderer) SetConfig(c Config) {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	r.Config = c
}

// Fresh reports whether a chapter's blocks are complete and were made from
// its current text with the current settings.
func (r *Renderer) Fresh(slug string, ch int) bool {
	c, err := r.Load(slug, ch)
	if err != nil || !c.Complete {
		return false
	}
	b, err := r.Store.Load(slug)
	if err != nil {
		return false
	}
	s, err := r.Script(b, ch)
	if err != nil {
		return false
	}
	return c.Key == r.key(s)
}

// blockTargetMs is how long block i should be: short first blocks so
// playback starts at once, then longer ones that are cheap to queue.
func blockTargetMs(i int) int {
	// Each block must be rendered before playback reaches it. Phonon renders
	// about 3x faster than real time, so growing gently keeps ahead from
	// the first second.
	switch i {
	case 0:
		return 0 // just the first unit
	case 1:
		return 3000
	case 2:
		return 8000
	case 3:
		return 20000
	}
	return 45000
}

// Render renders chapter ch of a book (skipping work already cached) and
// calls onBlock as each block is written, so playback can start before the
// chapter is done.
func (r *Renderer) Render(ctx context.Context, slug string, ch int, onBlock func(Progress)) (*Chapter, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	start := time.Now()
	b, err := r.Store.Load(slug)
	if err != nil {
		return nil, err
	}
	s, err := r.Script(b, ch)
	if err != nil {
		return nil, err
	}
	cfg := r.config()
	key := r.key(s)
	dir := r.ChapterDir(slug, ch)
	if old, err := r.Load(slug, ch); err == nil && old.Key == key && old.Complete {
		if onBlock != nil {
			for _, bl := range old.Blocks {
				onBlock(Progress{Block: bl, Elapsed: time.Since(start)})
			}
		}
		return old, nil
	}
	// Blocks in the folder are from an older render; clips are kept, since
	// a cancelled render of the same text can reuse them.
	clearBlocks(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	rate := r.Engine.SampleRate()
	out := &Chapter{Version: Version, Key: key, Chapter: ch, Title: s.Title, Segments: len(s.Segments)}
	r.setLive(slug, ch, out)
	defer r.setLive(slug, ch, nil)
	units := narrate.Units(s, 0, narrate.DefaultChunk)

	var pending []narrate.Unit
	var parts []audio.Part
	pendingMs := 0
	flush := func() error {
		if len(parts) == 0 {
			return nil
		}
		bl, err := r.writeBlock(dir, out, pending, parts, rate)
		if err != nil {
			return err
		}
		if err := writeJSON(filepath.Join(dir, "blocks.json"), out); err != nil {
			return err
		}
		r.setLive(slug, ch, out)
		if onBlock != nil {
			onBlock(Progress{Block: bl, Elapsed: time.Since(start)})
		}
		pending, parts, pendingMs = nil, nil, 0
		return nil
	}
	for _, u := range units {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		voice := cfg.Roles.voice(u.Speaker)
		text := u.Text
		if r.Glossary != nil {
			text = r.Glossary.Respell(text)
		}
		pcm, err := r.clip(ctx, slug, ch, voice, text)
		if err != nil {
			return out, fmt.Errorf("speaking %q: %w", clipText(text), err)
		}
		preset := audio.PresetClean
		if u.Speaker == narrate.SpeakerSystem {
			preset = cfg.SystemPreset
		}
		pause := DefaultPauses[u.Pause]
		pending = append(pending, u)
		parts = append(parts, audio.Part{PCM: pcm, GainDB: cfg.GainDB[voice], Preset: preset, PauseMs: pause})
		pendingMs += len(pcm)*1000/rate + pause
		if pendingMs >= blockTargetMs(len(out.Blocks)) {
			if err := flush(); err != nil {
				return out, err
			}
		}
	}
	if err := flush(); err != nil {
		return out, err
	}
	out.Complete = true
	if err := writeJSON(filepath.Join(dir, "blocks.json"), out); err != nil {
		return out, err
	}
	// The blocks hold everything the player needs: drop the clips, which
	// are as big again (a settings change re-synthesizes instead).
	_ = os.RemoveAll(filepath.Join(dir, "clips"))
	return out, nil
}

// clearBlocks removes a chapter's blocks and blocks.json, keeping clips.
func clearBlocks(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if n := e.Name(); n == "blocks.json" || (strings.HasPrefix(n, "block_") && strings.HasSuffix(n, ".wav")) {
			_ = os.Remove(filepath.Join(dir, n))
		}
	}
}

// clip synthesizes one unit, or loads it from the clip cache.
func (r *Renderer) clip(ctx context.Context, slug string, ch int, voice, text string) ([]float32, error) {
	h := sha256.Sum256([]byte(r.Engine.Name() + "\x00" + r.Engine.Version() + "\x00" + voice + "\x00" + text))
	key := hex.EncodeToString(h[:10])
	p := r.clipPath(slug, ch, key)
	if pcm, err := audio.ReadRaw16(p); err == nil && len(pcm) > 0 {
		return pcm, nil
	}
	a, err := r.Engine.Speak(ctx, voice, text)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
		_ = audio.WriteRaw16(p, a.PCM)
	}
	return a.PCM, nil
}

func (r *Renderer) writeBlock(dir string, out *Chapter, units []narrate.Unit, parts []audio.Part, rate int) (Block, error) {
	idx := len(out.Blocks)
	sum := sha256.Sum256([]byte(fmt.Sprint(out.Key, "/", idx)))
	seed := int64(binary.LittleEndian.Uint64(sum[:8]))
	cfg := r.config()
	m := audio.Mix(parts, audio.MixOptions{Rate: rate, Seed: seed, JitterPct: jitter(cfg),
		PauseFactor: cfg.PauseFactor})
	bl := Block{Index: idx, File: fmt.Sprintf("block_%03d.wav", idx), StartMs: out.DurationMs,
		DurationMs: len(m.PCM) * 1000 / rate}
	toMs := func(samples int) int { return samples * 1000 / rate }
	for i, u := range units {
		start, end := m.Starts[i], m.Ends[i]
		total := 0
		for _, w := range u.Weights {
			total += w
		}
		pos := start
		for j, id := range u.Segs {
			segEnd := end
			if j < len(u.Segs)-1 && total > 0 {
				segEnd = pos + (end-start)*u.Weights[j]/total
			}
			bl.Segs = append(bl.Segs, SegTime{ID: id, Start: toMs(pos), End: toMs(segEnd)})
			pos = segEnd
		}
	}
	if err := audio.WriteWAV(filepath.Join(dir, bl.File), m.PCM, rate); err != nil {
		return Block{}, err
	}
	out.Blocks = append(out.Blocks, bl)
	out.DurationMs += bl.DurationMs
	return bl, nil
}

func jitter(c Config) float64 {
	if c.JitterPct == 0 {
		return 12
	}
	return c.JitterPct
}

func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	// On Windows a rename over a file someone is reading fails for that
	// moment ("Access is denied"); readers are quick, so retry briefly.
	for i := 0; ; i++ {
		err = os.Rename(tmp, path)
		if err == nil || i == 50 {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func clipText(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}
