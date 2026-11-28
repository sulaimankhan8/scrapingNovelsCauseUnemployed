// Command phonon-s5 is spike S5 from AUDIOBOOK_PLAN.md: Phonon 31M (Gradium,
// Apache-2.0) through its own Rust runtime's C library (ptts_ffi.dll), called
// from Go with cgo, on this Windows PC. Same chapters and units as S1, so the
// numbers compare directly with Kokoro.
//
//	phonon-s5 voices                       list the voices the model folder has
//	phonon-s5 bench -threads 4 -voice Miles speed, first audio, memory
//	phonon-s5 sample                       ~100 s chapter openings, narrator + System voice
//	phonon-s5 lineup                       one line from every English voice
//	phonon-s5 names                        how Phonon says names Kokoro dropped
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"novelarchiver/internal/library"
	"novelarchiver/internal/narrate"
	"novelarchiver/internal/narrate/lexicon"
)

const rate = 24000

var modelDir = filepath.Join(os.Getenv("LOCALAPPDATA"), "InkShelfs", "voices", "phonon-31m-en")

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: phonon-s5 voices|bench|sample|lineup|names [flags]")
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	threads := fs.Int("threads", 4, "RAYON_NUM_THREADS")
	voice := fs.String("voice", "Miles", "narrator voice")
	system := fs.String("system", "Maeve", "System voice")
	units := fs.Int("units", 60, "bench: units per chapter")
	_ = fs.Parse(os.Args[2:])
	// The CPU engine sizes its thread pool from this on the first ptts_new.
	os.Setenv("RAYON_NUM_THREADS", strconv.Itoa(*threads))
	runtime.LockOSThread() // ptts calls must come from one thread

	_, base := memMB()
	t0 := time.Now()
	p, err := OpenPhonon(modelDir, "en")
	if err != nil {
		fmt.Fprintln(os.Stderr, "load:", err)
		os.Exit(1)
	}
	defer p.Close()
	load := time.Since(t0)
	after, _ := memMB()
	p.SetSeed(1)

	switch cmd {
	case "voices":
		v := p.Voices()
		fmt.Printf("loaded in %v, RAM %.0f -> %.0f MB; %d voices: %v\n", load.Round(time.Millisecond), base, after, len(v), v)
	case "bench":
		fmt.Printf("threads=%d voice=%s  load %v  RAM before %.0f MB, after load %.0f MB\n", *threads, *voice, load.Round(time.Millisecond), base, after)
		bench(p, *voice, *units)
	case "sample":
		sample(p, *voice, *system)
	case "lineup":
		lineup(p)
	case "names":
		names(p, *voice)
	}
}

// ---- corpus (same as S1) -------------------------------------------------------

type chapterRef struct {
	slug string
	num  int
}

var corpus = []chapterRef{
	{"endless-leveling-done-right", 3},
	{"investing-in-my-crippled-wife-every-return-makes-me-stronger", 4},
	{"endless-leveling-done-right", 300},
}

var glossary = lexicon.New(lexicon.Starter())

func chapterUnits(ref chapterRef) []narrate.Unit {
	st, err := library.Open(library.DefaultRoot())
	must(err)
	b, err := st.Load(ref.slug)
	must(err)
	body, err := st.ReadChapter(ref.slug, ref.num)
	must(err)
	title := ""
	for _, c := range b.Chapters {
		if c.Number == ref.num {
			title = c.Title
		}
	}
	s, err := narrate.Build(body, narrate.Options{Chapter: ref.num, Title: title})
	must(err)
	// Phonon streams, so the first-clause split isn't needed; keep the
	// same units as S1 for a fair comparison anyway.
	return narrate.Units(s, 0, narrate.DefaultChunk)
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// ---- bench ---------------------------------------------------------------------

func bench(p *Phonon, voice string, perChapter int) {
	must(p.SetVoice(voice))
	var synth, audio float64
	var ttfas []float64
	type row struct {
		text string
		cps  float64
	}
	var rows []row
	first := true
	for _, ref := range corpus {
		us := chapterUnits(ref)
		if len(us) > perChapter {
			us = us[:perChapter]
		}
		var cs, ca float64
		for _, u := range us {
			text := glossary.Respell(u.Text)
			t0 := time.Now()
			r, err := p.Speak(text)
			wall := time.Since(t0).Seconds()
			must(err)
			sec := float64(len(r.PCM)) / rate
			if first {
				fmt.Printf("first unit (cold): first audio after %.0f ms, %.1fs of audio in %.2fs\n", r.TTFAms, sec, wall)
				first = false
			}
			ttfas = append(ttfas, r.TTFAms)
			cs += wall
			ca += sec
			rows = append(rows, row{u.Text, float64(len([]rune(u.Text))) / math.Max(sec, 0.01)})
		}
		synth += cs
		audio += ca
		fmt.Printf("  %-12s ch %-4d units %3d  audio %6.1fs  synth %6.1fs  RTF %.3f\n", short(ref.slug), ref.num, len(us), ca, cs, cs/ca)
	}
	_, peak := memMB()
	sort.Float64s(ttfas)
	rtf := synth / audio
	fmt.Printf("TOTAL units %d  audio %.1fs  synth %.1fs  RTF %.3f  (keeps up to %.1fx playback)\n", len(rows), audio, synth, rtf, 1/rtf)
	fmt.Printf("first audio per unit: median %.0f ms, p95 %.0f ms, max %.0f ms\n", ttfas[len(ttfas)/2], ttfas[len(ttfas)*95/100], ttfas[len(ttfas)-1])
	fmt.Printf("peak RAM %.0f MB\n", peak)
	rates := make([]float64, len(rows))
	for i, r := range rows {
		rates[i] = r.cps
	}
	sort.Float64s(rates)
	med := rates[len(rates)/2]
	flagged := 0
	for _, r := range rows {
		if ratio := med / r.cps; ratio < 0.55 || ratio > 2.0 {
			flagged++
			fmt.Printf("  FLAG %.2fx expected length: %q\n", ratio, clip(r.text, 100))
		}
	}
	fmt.Printf("median speech rate %.1f chars/s; flagged %d of %d units\n", med, flagged, len(rows))
}

// ---- samples -------------------------------------------------------------------

var pauseMs = map[narrate.Pause]int{narrate.PauseClause: 200, narrate.PauseSentence: 450, narrate.PauseSpeaker: 500,
	narrate.PauseLine: 400, narrate.PauseParagraph: 850, narrate.PauseSystem: 450, narrate.PauseBeat: 1000,
	narrate.PauseTitle: 1400, narrate.PauseScene: 1700, narrate.PauseEnd: 2000}

func sample(p *Phonon, narrator, system string) {
	os.MkdirAll("out", 0o755)
	for _, ref := range corpus[:2] {
		var pcm []float32
		cur := ""
		for _, u := range chapterUnits(ref) {
			v := narrator
			if u.Speaker == narrate.SpeakerSystem {
				v = system
			}
			if v != cur {
				must(p.SetVoice(v))
				cur = v
			}
			r, err := p.Speak(glossary.Respell(u.Text))
			must(err)
			pcm = append(pcm, trim(r.PCM)...)
			pcm = append(pcm, make([]float32, rate*pauseMs[u.Pause]/1000)...)
			if float64(len(pcm))/rate > 100 {
				break
			}
		}
		name := fmt.Sprintf("out/phonon_%s_ch%d.wav", short(ref.slug), ref.num)
		must(writeWAV(name, pcm))
		fmt.Printf("%s  %.0fs (narrator %s, System %s)\n", name, float64(len(pcm))/rate, narrator, system)
	}
}

func lineup(p *Phonon) {
	os.MkdirAll("out", 0o755)
	line := `"Status Open!" Alex said. A blue window appeared: Level forty-five reached. Strength rose from fifteen to seventeen.`
	var pcm []float32
	for _, v := range p.Voices() {
		if v == "default" {
			continue
		}
		must(p.SetVoice(v))
		intro, _ := p.Speak(v + ".")
		r, err := p.Speak(line)
		must(err)
		pcm = append(pcm, trim(intro.PCM)...)
		pcm = append(pcm, make([]float32, rate/3)...)
		pcm = append(pcm, trim(r.PCM)...)
		pcm = append(pcm, make([]float32, rate)...)
	}
	must(writeWAV("out/phonon_voice_lineup.wav", pcm))
	fmt.Printf("out/phonon_voice_lineup.wav  %.0fs, %d voices\n", float64(len(pcm))/rate, len(p.Voices()))
}

func names(p *Phonon, voice string) {
	must(p.SetVoice(voice))
	os.MkdirAll("out", 0o755)
	var pcm []float32
	for _, s := range []string{"Soren looked at Ethea and smiled.", "The monsters wanted minutes.",
		"Latifa, Lavinia and Evangeline arrived.", "Xiao Yan looked at Medusa.", "Shyow Yen looked at Medusa.",
		"The Aurhorn attacked the Thalorian.", "She reached Lv. 45 today.", "His STR rose from 15 to 17."} {
		r, err := p.Speak(s)
		must(err)
		fmt.Printf("  %.2fs  %q\n", float64(len(r.PCM))/rate, s)
		pcm = append(pcm, trim(r.PCM)...)
		pcm = append(pcm, make([]float32, rate*7/10)...)
	}
	must(writeWAV("out/phonon_names.wav", pcm))
}

// ---- helpers -------------------------------------------------------------------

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

func trim(s []float32) []float32 {
	const th = 0.003
	a, b := 0, len(s)
	for a < b && math.Abs(float64(s[a])) < th {
		a++
	}
	for b > a && math.Abs(float64(s[b-1])) < th {
		b--
	}
	return s[max(0, a-240):min(len(s), b+240)]
}

func writeWAV(path string, pcm []float32) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	n := uint32(len(pcm) * 2)
	hdr := []any{[4]byte{'R', 'I', 'F', 'F'}, 36 + n, [4]byte{'W', 'A', 'V', 'E'}, [4]byte{'f', 'm', 't', ' '},
		uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16),
		[4]byte{'d', 'a', 't', 'a'}, n}
	for _, h := range hdr {
		if err := binary.Write(f, binary.LittleEndian, h); err != nil {
			return err
		}
	}
	buf := make([]int16, len(pcm))
	for i, v := range pcm {
		buf[i] = int16(math.Max(-1, math.Min(1, float64(v))) * 32767)
	}
	return binary.Write(f, binary.LittleEndian, buf)
}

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

func memMB() (cur, peak float64) {
	var m memCounters
	m.cb = uint32(unsafe.Sizeof(m))
	h, _ := windows.GetCurrentProcess()
	procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.cb))
	return float64(m.WorkingSetSize) / (1 << 20), float64(m.PeakWorkingSetSize) / (1 << 20)
}
