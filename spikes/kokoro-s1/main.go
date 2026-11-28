// Command kokoro-s1 is spike S1 from AUDIOBOOK_PLAN.md: Kokoro-82M v1.0 on
// sherpa-onnx 2.x through the official Go module, on this Windows PC.
//
//	kokoro-s1 meta                        model info and speaker count
//	kokoro-s1 bench -threads 4 [-sid 3]   speed, first audio, memory on real chapters
//	kokoro-s1 oov                         how much of the library Kokoro doesn't know
//	kokoro-s1 drop                        does an unknown word vanish from the audio?
//	kokoro-s1 sample -sid 3               render listenable chapter excerpts to out/
//
// It is a throwaway measurement tool kept in its own module, so the engine
// and its DLLs never reach the InkShelfs build.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unsafe"

	sherpa "github.com/k2-fsa/sherpa-onnx-go-windows/v2"
	"golang.org/x/sys/windows"

	"novelarchiver/internal/library"
	"novelarchiver/internal/narrate"
	"novelarchiver/internal/narrate/lexicon"
	"novelarchiver/internal/narrate/normalize"
	"novelarchiver/internal/narrate/phonemize"
)

var modelDir = filepath.Join(os.Getenv("LOCALAPPDATA"), "InkShelfs", "voices", "kokoro-multi-lang-v1_0")

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: kokoro-s1 meta|bench|oov|drop|sample [flags]")
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	threads := fs.Int("threads", 4, "ONNX threads")
	sid := fs.Int("sid", 3, "speaker id (3 = af_heart)")
	units := fs.Int("units", 60, "bench: synthesis units per chapter")
	_ = fs.Parse(os.Args[2:])

	switch cmd {
	case "meta":
		tts, load := open(*threads, 1)
		defer sherpa.DeleteOfflineTts(tts)
		fmt.Printf("loaded in %v; %d speakers; %d Hz\n", load.Round(time.Millisecond), tts.NumSpeakers(), tts.SampleRate())
	case "bench":
		bench(*threads, *sid, *units)
	case "oov":
		oov()
	case "drop":
		drop(*threads, *sid)
	case "sample":
		sample(*threads, *sid)
	case "oov2":
		oov2()
	case "phon":
		phon(*threads, *sid)
	case "fixed":
		fixed(*threads, *sid)
	}
}

// ---- morphology fallback -------------------------------------------------------

// loadPhonemes maps each lexicon word to its phoneme string.
func loadPhonemes() map[string]string {
	f, err := os.Open(filepath.Join(modelDir, "lexicon-us-en.txt"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	m := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 1 {
			if _, dup := m[strings.ToLower(fields[0])]; !dup {
				m[strings.ToLower(fields[0])] = strings.Join(fields[1:], "")
			}
		}
	}
	return m
}

func lastPhone(p string) rune {
	r := []rune(strings.TrimRight(p, "ˈˌː"))
	if len(r) == 0 {
		return 0
	}
	return r[len(r)-1]
}

func sibilant(r rune) bool  { return strings.ContainsRune("szʃʒʧʤ", r) }
func voiceless(r rune) bool { return strings.ContainsRune("ptkfθsʃʧ", r) }

// morph phonemizes an inflected word from its base in the lexicon:
// monsters <- monster+z, wanted <- want+ᵻd, believed <- believe+d.
func morph(w string, lex map[string]string) (string, bool) {
	if p, ok := lex[w]; ok {
		return p, true
	}
	try := func(base, suffix string) (string, bool) {
		p, ok := lex[base]
		if !ok || base == "" {
			return "", false
		}
		l := lastPhone(p)
		switch suffix {
		case "s":
			switch {
			case sibilant(l):
				return p + "ᵻz", true
			case voiceless(l):
				return p + "s", true
			}
			return p + "z", true
		case "ed":
			switch {
			case l == 't' || l == 'd':
				return p + "ᵻd", true
			case voiceless(l):
				return p + "t", true
			}
			return p + "d", true
		case "ing":
			return p + "ɪŋ", true
		case "er":
			return p + "əɹ", true
		case "est":
			return p + "ᵻst", true
		case "ly":
			return p + "li", true
		case "ness":
			return p + "nəs", true
		}
		return "", false
	}
	type rule struct{ cut, add, suffix string }
	rules := []rule{
		{"'s", "", "s"}, {"s'", "", "s"}, {"ies", "y", "s"}, {"es", "", "s"}, {"s", "", "s"},
		{"ied", "y", "ed"}, {"ed", "", "ed"}, {"ed", "e", "ed"}, {"d", "", "ed"},
		{"ying", "y", "ing"}, {"ing", "", "ing"}, {"ing", "e", "ing"},
		{"ier", "y", "er"}, {"er", "", "er"}, {"r", "", "er"}, {"iest", "y", "est"}, {"est", "", "est"},
		{"ily", "y", "ly"}, {"ly", "", "ly"}, {"iness", "y", "ness"}, {"ness", "", "ness"},
	}
	for _, r := range rules {
		if !strings.HasSuffix(w, r.cut) || len(w) <= len(r.cut)+1 {
			continue
		}
		base := w[:len(w)-len(r.cut)] + r.add
		if p, ok := try(base, r.suffix); ok {
			return p, true
		}
		// stopped -> stop, running -> run (doubled final consonant)
		if r.add == "" && len(base) > 2 && base[len(base)-1] == base[len(base)-2] {
			if p, ok := try(base[:len(base)-1], r.suffix); ok {
				return p, true
			}
		}
		// A possessive of an inflected word: "student's" handled above;
		// "monsters'" -> monster.
	}
	return "", false
}

func oov2() {
	lex := loadPhonemes()
	st := store()
	books, _ := st.List()
	for _, b := range books {
		tokens, rawMiss, after := 0, 0, 0
		counts := map[string]int{}
		for _, c := range b.Chapters {
			if c.State != library.StateOK {
				continue
			}
			body, err := st.ReadChapter(b.Slug, c.Number)
			if err != nil {
				continue
			}
			s, _ := narrate.Build(body, narrate.Options{Chapter: c.Number, Title: c.Title})
			for _, g := range s.Segments {
				for _, w := range wordRe.FindAllString(g.Spoken, -1) {
					tokens++
					lw := strings.ToLower(w)
					if _, ok := lex[lw]; ok {
						continue
					}
					rawMiss++
					if _, ok := morph(lw, lex); !ok {
						after++
						counts[lw]++
					}
				}
			}
		}
		type kv struct {
			w string
			n int
		}
		var list []kv
		for w, n := range counts {
			list = append(list, kv{w, n})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].n > list[j].n })
		fmt.Printf("\n== %s\nunknown before suffix rules %.2f%%, after %.2f%% (%d distinct left)\n  still unknown:", b.Title,
			100*float64(rawMiss)/float64(tokens), 100*float64(after)/float64(tokens), len(counts))
		for i, e := range list {
			if i == 50 {
				break
			}
			fmt.Printf(" %s×%d", e.w, e.n)
		}
		fmt.Println()
	}
}

// phonemesFor phonemizes a normalized sentence word by word, keeping
// punctuation tokens Kokoro knows, and reports words it could not do.
func phonemesFor(text string, lex map[string]string) (string, []string) {
	var b strings.Builder
	var missing []string
	tok := regexp.MustCompile(`[A-Za-z]+(?:'[A-Za-z]+)?|[,.!?;:—…"()]`)
	for i, t := range tok.FindAllString(text, -1) {
		if strings.ContainsAny(t[:1], ",.!?;:—…\"()") {
			b.WriteString(t)
			continue
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		if p, ok := morph(strings.ToLower(t), lex); ok {
			b.WriteString(p)
		} else {
			missing = append(missing, t)
		}
	}
	return b.String(), missing
}

func phon(threads, sid int) {
	lex := loadPhonemes()
	tts, _ := open(threads, 0)
	defer sherpa.DeleteOfflineTts(tts)
	os.MkdirAll("out", 0o755)
	for i, text := range []string{"The monsters wanted minutes.", "The students believed him.", "He looked at her and smiled.",
		"Alex opened the door, and the goblins charged towards him."} {
		viaLex := tts.GenerateWithConfig(text, &sherpa.GenerationConfig{Sid: sid, Speed: 1}, nil)
		ph, missing := phonemesFor(text, lex)
		cps := []int32{}
		for _, r := range ph {
			cps = append(cps, int32(r))
		}
		viaGo := tts.GenerateWithConfig("", &sherpa.GenerationConfig{Sid: sid, Speed: 1, PhonemeCodepoints: [][]int32{cps}}, nil)
		viaGo.Save(fmt.Sprintf("out/phon_%d.wav", i+1))
		fmt.Printf("%q\n   sherpa lexicon: %.2fs   Go phonemes: %.2fs   %s   missing=%v\n", text,
			float64(len(viaLex.Samples))/24000, float64(len(viaGo.Samples))/24000, ph, missing)
	}
}

func open(threads, debug int) (*sherpa.OfflineTts, time.Duration) {
	var c sherpa.OfflineTtsConfig
	c.Model.Kokoro.Model = filepath.Join(modelDir, "model.onnx")
	c.Model.Kokoro.Voices = filepath.Join(modelDir, "voices.bin")
	c.Model.Kokoro.Tokens = filepath.Join(modelDir, "tokens.txt")
	c.Model.Kokoro.Lexicon = filepath.Join(modelDir, "lexicon-us-en.txt")
	c.Model.Kokoro.Lang = "en-us"
	c.Model.Kokoro.LengthScale = 1.0
	c.Model.NumThreads = threads
	c.Model.Debug = debug
	c.Model.Provider = "cpu"
	c.MaxNumSentences = 1
	t0 := time.Now()
	tts := sherpa.NewOfflineTts(&c)
	if tts == nil {
		fmt.Fprintln(os.Stderr, "could not load Kokoro from", modelDir)
		os.Exit(1)
	}
	return tts, time.Since(t0)
}

// ---- memory ------------------------------------------------------------------

type memCounters struct {
	cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

var procGetProcessMemoryInfo = windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")

// memMB returns the current and peak working set in MB.
func memMB() (cur, peak float64) {
	var m memCounters
	m.cb = uint32(unsafe.Sizeof(m))
	h, _ := windows.GetCurrentProcess()
	procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.cb))
	return float64(m.WorkingSetSize) / (1 << 20), float64(m.PeakWorkingSetSize) / (1 << 20)
}

// ---- corpus ------------------------------------------------------------------

type chapterRef struct {
	slug string
	num  int
}

// corpus: chapters with dialogue, status sheets and names, from both books.
var corpus = []chapterRef{
	{"endless-leveling-done-right", 3},
	{"investing-in-my-crippled-wife-every-return-makes-me-stronger", 4},
	{"endless-leveling-done-right", 300},
}

func loadScript(st *library.Store, ref chapterRef) (*narrate.Script, *library.Book) {
	b, err := st.Load(ref.slug)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	body, err := st.ReadChapter(ref.slug, ref.num)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	title := ""
	for _, c := range b.Chapters {
		if c.Number == ref.num {
			title = c.Title
		}
	}
	s, _ := narrate.Build(body, narrate.Options{Chapter: ref.num, Title: title})
	return s, b
}

func store() *library.Store {
	st, err := library.Open(library.DefaultRoot())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return st
}

// ---- bench -------------------------------------------------------------------

type result struct {
	text      string
	synth     time.Duration
	audio     float64 // seconds
	charsPerS float64
}

func bench(threads, sid, perChapter int) {
	runtime.LockOSThread()
	_, base := memMB()
	tts, load := open(threads, 0)
	defer sherpa.DeleteOfflineTts(tts)
	afterLoad, _ := memMB()
	fmt.Printf("threads=%d sid=%d  load %v  RAM before %.0f MB, after load %.0f MB\n", threads, sid, load.Round(time.Millisecond), base, afterLoad)

	st := store()
	var all []result
	var firstCold time.Duration
	var firstAudio float64
	for ci, ref := range corpus {
		s, _ := loadScript(st, ref)
		us := narrate.Units(s, 0, narrate.DefaultChunk)
		if len(us) > perChapter {
			us = us[:perChapter]
		}
		var synth time.Duration
		var audio float64
		for i, u := range us {
			t0 := time.Now()
			a := tts.GenerateWithConfig(u.Text, &sherpa.GenerationConfig{Sid: sid, Speed: 1.0}, nil)
			d := time.Since(t0)
			sec := float64(len(a.Samples)) / float64(a.SampleRate)
			if ci == 0 && i == 0 {
				firstCold, firstAudio = d, sec
			}
			synth += d
			audio += sec
			all = append(all, result{u.Text, d, sec, float64(len([]rune(u.Text))) / math.Max(sec, 0.01)})
		}
		fmt.Printf("  %-12s ch %-4d units %3d  audio %6.1fs  synth %6.1fs  RTF %.3f\n", short(ref.slug), ref.num, len(us), audio, synth.Seconds(), synth.Seconds()/audio)
	}
	var synth time.Duration
	var audio float64
	for _, r := range all {
		synth += r.synth
		audio += r.audio
	}
	_, peak := memMB()
	rtf := synth.Seconds() / audio
	fmt.Printf("TOTAL units %d  audio %.1fs  synth %.1fs  RTF %.3f  (keeps up to %.1fx playback)\n", len(all), audio, synth.Seconds(), rtf, 1/rtf)
	fmt.Printf("first unit (cold, clause-split): %v for %.1fs of audio\n", firstCold.Round(time.Millisecond), firstAudio)
	fmt.Printf("peak RAM %.0f MB\n", peak)

	// Duration check: speech rate per unit vs the median rate. Fast outliers
	// (too little audio for the text) are the dropped-word signature.
	rates := make([]float64, len(all))
	for i, r := range all {
		rates[i] = r.charsPerS
	}
	sort.Float64s(rates)
	med := rates[len(rates)/2]
	fmt.Printf("median speech rate %.1f chars/s\n", med)
	flagged := 0
	for _, r := range all {
		ratio := med / r.charsPerS // < 1 means audio shorter than expected
		if ratio < 0.55 || ratio > 2.0 {
			flagged++
			fmt.Printf("  FLAG %.2fx expected length: %q\n", ratio, clip(r.text, 110))
		}
	}
	fmt.Printf("flagged %d of %d units\n", flagged, len(all))
}

func short(slug string) string {
	if len(slug) > 12 {
		return slug[:12]
	}
	return slug
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ---- oov ---------------------------------------------------------------------

var wordRe = regexp.MustCompile(`[A-Za-z]+(?:'[A-Za-z]+)?`)

func loadLexicon() map[string]bool {
	f, err := os.Open(filepath.Join(modelDir, "lexicon-us-en.txt"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	words := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if w, _, ok := strings.Cut(sc.Text(), " "); ok {
			words[strings.ToLower(w)] = true
		}
	}
	return words
}

func oov() {
	lex := loadLexicon()
	fmt.Printf("lexicon-us-en.txt: %d words\n", len(lex))
	st := store()
	books, _ := st.List()
	for _, b := range books {
		tokens, missing := 0, 0
		counts := map[string]int{}
		var sentences []string
		chapters := 0
		for _, c := range b.Chapters {
			if c.State != library.StateOK {
				continue
			}
			body, err := st.ReadChapter(b.Slug, c.Number)
			if err != nil {
				continue
			}
			chapters++
			s, _ := narrate.Build(body, narrate.Options{Chapter: c.Number, Title: c.Title})
			for _, g := range s.Segments {
				sentences = append(sentences, g.Text)
				for _, w := range wordRe.FindAllString(g.Spoken, -1) {
					tokens++
					lw := strings.ToLower(w)
					if !lex[lw] && !lex[strings.TrimSuffix(lw, "'s")] {
						missing++
						counts[lw]++
					}
				}
			}
		}
		// Which unknown words are names the detector already finds?
		names := map[string]bool{}
		for _, c := range lexicon.Detect(sentences, lexicon.New(lexicon.Starter()), lexicon.DetectOptions{}) {
			names[strings.ToLower(c.Term)] = true
		}
		nameTok := 0
		for w, n := range counts {
			if names[w] {
				nameTok += n
			}
		}
		type kv struct {
			w string
			n int
		}
		var list []kv
		for w, n := range counts {
			list = append(list, kv{w, n})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].n > list[j].n })
		fmt.Printf("\n== %s (%d chapters)\n", b.Title, chapters)
		fmt.Printf("spoken words %d, unknown to Kokoro %d (%.2f%%), distinct unknown %d\n", tokens, missing, 100*float64(missing)/float64(tokens), len(counts))
		fmt.Printf("  of the unknown words: %d (%.0f%%) are names the detector already lists; the rest is %.2f%% of all words\n",
			nameTok, 100*float64(nameTok)/math.Max(1, float64(missing)), 100*float64(missing-nameTok)/float64(tokens))
		fmt.Print("  top unknown:")
		for i, e := range list {
			if i == 40 {
				break
			}
			tag := ""
			if names[e.w] {
				tag = "*"
			}
			fmt.Printf(" %s%s×%d", e.w, tag, e.n)
		}
		fmt.Println()
		fmt.Print("  top unknown that are NOT detected names:")
		k := 0
		for _, e := range list {
			if names[e.w] {
				continue
			}
			fmt.Printf(" %s×%d", e.w, e.n)
			if k++; k == 40 {
				break
			}
		}
		fmt.Println()
	}
}

// ---- drop --------------------------------------------------------------------

func drop(threads, sid int) {
	tts, _ := open(threads, 0)
	defer sherpa.DeleteOfflineTts(tts)
	pairs := [][2]string{
		{"He looked at her and smiled.", "Soren looked at Ethea and smiled."},
		{"He looked at her and smiled.", "Xiao Yan looked at Medusa and smiled."},
		{"She reached level forty-five today.", "She reached Lv. 45 today."},
		{"His strength rose from fifteen to seventeen.", "His STR rose from 15 to 17."},
		{"The goblin attacked the guard.", "The Aurhorn attacked the Thalorian."},
		// Inflected forms missing from lexicon-us-en.txt (bases present).
		{"The monster wants a minute.", "The monsters wanted minutes."},
		{"The student believes him.", "The students believed him."},
		{"Clara smiled.", "Mary smiled."},
		// One word alone: does an unknown word make any sound at all?
		{"Monster.", "Monsters."},
		{"Want.", "Wanted."},
	}
	os.MkdirAll("out", 0o755)
	for i, p := range pairs {
		var secs [2]float64
		for j, text := range p {
			a := tts.GenerateWithConfig(text, &sherpa.GenerationConfig{Sid: sid, Speed: 1.0}, nil)
			secs[j] = float64(len(a.Samples)) / float64(a.SampleRate)
			a.Save(fmt.Sprintf("out/drop_%d_%c.wav", i+1, 'a'+j))
		}
		fmt.Printf("%d. %.2fs  %q\n   %.2fs  %q\n", i+1, secs[0], p[0], secs[1], p[1])
	}
}

// ---- sample ------------------------------------------------------------------

// pauseMs is a first-cut pause ladder, for listening only.
var pauseMs = map[narrate.Pause]int{narrate.PauseClause: 200, narrate.PauseSentence: 450, narrate.PauseSpeaker: 500,
	narrate.PauseLine: 400, narrate.PauseParagraph: 850, narrate.PauseSystem: 450, narrate.PauseBeat: 1000,
	narrate.PauseTitle: 1400, narrate.PauseScene: 1700, narrate.PauseEnd: 2000}

func sample(threads, sid int) {
	tts, _ := open(threads, 0)
	defer sherpa.DeleteOfflineTts(tts)
	st := store()
	os.MkdirAll("out", 0o755)
	for _, ref := range corpus[:2] {
		s, _ := loadScript(st, ref)
		us := narrate.Units(s, 0, narrate.DefaultChunk)
		// Narrator voice for everything except the System, which gets a
		// contrasting British voice slightly slower (bf_emma = 21).
		var pcm []float32
		rate := 24000
		limit := 100.0 // seconds of audio per sample
		for _, u := range us {
			voice, speed := sid, float32(1.0)
			if u.Speaker == narrate.SpeakerSystem {
				voice, speed = 21, 0.93
			}
			a := tts.GenerateWithConfig(u.Text, &sherpa.GenerationConfig{Sid: voice, Speed: speed}, nil)
			rate = a.SampleRate
			pcm = append(pcm, trim(a.Samples)...)
			pcm = append(pcm, make([]float32, rate*pauseMs[u.Pause]/1000)...)
			if float64(len(pcm))/float64(rate) > limit {
				break
			}
		}
		name := fmt.Sprintf("out/sample_%s_ch%d.wav", short(ref.slug), ref.num)
		out := &sherpa.GeneratedAudio{Samples: pcm, SampleRate: rate}
		out.Save(name)
		fmt.Printf("%s  %.0fs\n", name, float64(len(pcm))/float64(rate))
	}
}

// trim removes the model's own leading and trailing near-silence so our
// pause ladder decides the gaps.
func trim(s []float32) []float32 {
	const th = 0.003
	a, b := 0, len(s)
	for a < b && math.Abs(float64(s[a])) < th {
		a++
	}
	for b > a && math.Abs(float64(s[b-1])) < th {
		b--
	}
	guard := 240 // 10 ms at 24 kHz
	a = max(0, a-guard)
	b = min(len(s), b+guard)
	return s[a:b]
}

// fixed renders the sample chapters through internal/narrate/phonemize and
// PhonemeCodepoints, the path InkShelfs will use, and checks every clip.
func fixed(threads, sid int) {
	lex, err := phonemize.LoadKokoro(modelDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ph := &phonemize.Phonemizer{Lex: lex, Glossary: lexicon.New(lexicon.Starter())}
	tts, _ := open(threads, 0)
	defer sherpa.DeleteOfflineTts(tts)
	st := store()
	os.MkdirAll("out", 0o755)
	gen := func(text string, voice int, speed float32) *sherpa.GeneratedAudio {
		r := ph.Sentence(text)
		return tts.GenerateWithConfig("", &sherpa.GenerationConfig{Sid: voice, Speed: speed,
			PhonemeCodepoints: [][]int32{r.Codepoints()}}, nil)
	}
	fmt.Println("word-drop pairs, now through the Go phonemizer:")
	for _, text := range []string{"Soren looked at Ethea and smiled.", "The monsters wanted minutes.",
		"The students believed him.", "Xiao Yan looked at Medusa and smiled.", "The Aurhorn attacked the Thalorian.", "Clara smiled.", "Wanted."} {
		a := gen(normalize.Text(text, normalize.Options{Known: lex.Known}), sid, 1)
		fmt.Printf("  %.2fs  %q\n", float64(len(a.Samples))/float64(a.SampleRate), text)
	}
	for _, ref := range corpus[:2] {
		b, _ := st.Load(ref.slug)
		body, _ := st.ReadChapter(ref.slug, ref.num)
		title := ""
		for _, c := range b.Chapters {
			if c.Number == ref.num {
				title = c.Title
			}
		}
		s, _ := narrate.Build(body, narrate.Options{Chapter: ref.num, Title: title, Normalize: normalize.Options{Known: lex.Known}})
		us := narrate.Units(s, 0, narrate.DefaultChunk)
		var pcm []float32
		rate := 24000
		type clipInfo struct {
			text string
			cps  float64
		}
		var clips []clipInfo
		for _, u := range us {
			voice, speed := sid, float32(1.0)
			if u.Speaker == narrate.SpeakerSystem {
				voice, speed = 21, 0.93
			}
			a := gen(u.Text, voice, speed)
			rate = a.SampleRate
			sec := float64(len(a.Samples)) / float64(rate)
			clips = append(clips, clipInfo{u.Text, float64(len([]rune(u.Text))) / math.Max(sec, 0.01)})
			pcm = append(pcm, trim(a.Samples)...)
			pcm = append(pcm, make([]float32, rate*pauseMs[u.Pause]/1000)...)
			if float64(len(pcm))/float64(rate) > 100 {
				break
			}
		}
		rates := make([]float64, len(clips))
		for i, c := range clips {
			rates[i] = c.cps
		}
		sort.Float64s(rates)
		med := rates[len(rates)/2]
		flagged := 0
		for _, c := range clips {
			if med/c.cps < 0.55 {
				flagged++
				fmt.Printf("  SHORT %.2fx: %q\n", med/c.cps, clip(c.text, 100))
			}
		}
		name := fmt.Sprintf("out/fixed_%s_ch%d.wav", short(ref.slug), ref.num)
		(&sherpa.GeneratedAudio{Samples: pcm, SampleRate: rate}).Save(name)
		fmt.Printf("%s  %.0fs, %d clips, %d too short\n", name, float64(len(pcm))/float64(rate), len(clips), flagged)
	}
}
