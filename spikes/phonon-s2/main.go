// Command phonon-s2 is spike S2 from AUDIOBOOK_PLAN.md: Phonon 31M on a
// real Android phone, through the same C library the app will use
// (libptts_ffi.so), run over adb with no app install:
//
//	adb shell "cd /data/local/tmp/phonon && LD_LIBRARY_PATH=. ./phonon-s2 -threads 2 model units.txt"
//
// It reports speed (real-time factor), time to first audio and peak memory
// on the same units as S1 (Kokoro) and S5 (Phonon on Windows).
package main

/*
#cgo CFLAGS: -I${SRCDIR}/include
#cgo LDFLAGS: -L${SRCDIR}/bin -lptts_ffi
#include <stdlib.h>
#include "ptts.h"

extern bool goFrame(float *pcm, size_t n, uintptr_t user);
static bool tramp(const float *pcm, size_t n, void *user) { return goFrame((float *)pcm, n, (uintptr_t)user); }
static bool speak(PttsHandle *h, const char *t, uintptr_t u, PttsResult *r) { return ptts_speak(h, t, tramp, (void *)u, r); }
*/
import "C"

import (
	"bufio"
	"encoding/binary"
	"flag"
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/cgo"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"
)

type sink struct {
	n    int
	keep bool
	pcm  []float32
}

//export goFrame
func goFrame(pcm *C.float, n C.size_t, user C.uintptr_t) C.bool {
	s := cgo.Handle(user).Value().(*sink)
	s.n += int(n)
	if s.keep {
		s.pcm = append(s.pcm, unsafe.Slice((*float32)(unsafe.Pointer(pcm)), int(n))...)
	}
	return C.bool(true)
}

// vm reads current and peak resident memory in MB.
func vm() (rss, hwm float64) {
	data, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(data), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 {
			v, _ := strconv.ParseFloat(f[1], 64)
			switch f[0] {
			case "VmRSS:":
				rss = v / 1024
			case "VmHWM:":
				hwm = v / 1024
			}
		}
	}
	return
}

func main() {
	threads := flag.Int("threads", 2, "RAYON_NUM_THREADS")
	voice := flag.String("voice", "Miles", "voice")
	limit := flag.Int("n", 0, "units to run (0 = all)")
	wav := flag.String("wav", "", "also save the first 20 units as one WAV here")
	flag.Parse()
	model, unitsPath := flag.Arg(0), flag.Arg(1)
	os.Setenv("RAYON_NUM_THREADS", strconv.Itoa(*threads))
	runtime.LockOSThread()

	_, base := vm()
	t0 := time.Now()
	cd, cl := C.CString(model), C.CString("en")
	h := C.ptts_new(cd, C.PTTS_UNIT_CPU, cl)
	if h == nil {
		fmt.Println("load failed:", C.GoString(C.ptts_last_error(nil)))
		os.Exit(1)
	}
	defer C.ptts_free(h)
	load := time.Since(t0)
	after, _ := vm()
	cv := C.CString(*voice)
	if !C.ptts_set_voice(h, cv) {
		fmt.Println("voice:", C.GoString(C.ptts_last_error(h)))
		os.Exit(1)
	}
	C.ptts_set_seed(h, 1)
	fmt.Printf("threads=%d voice=%s load %v RAM %.0f -> %.0f MB\n", *threads, *voice, load.Round(time.Millisecond), base, after)

	f, err := os.Open(unitsPath)
	if err != nil {
		panic(err)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	type res struct{ synth, audio, ttfa float64 }
	per := map[string]*[2]float64{}
	var order []string
	var all []res
	var keep []float32
	for sc.Scan() {
		ch, text, _ := strings.Cut(sc.Text(), "\t")
		if *limit > 0 && len(all) >= *limit {
			break
		}
		s := &sink{keep: *wav != "" && len(all) < 20}
		hd := cgo.NewHandle(s)
		ct := C.CString(text)
		var r C.PttsResult
		start := time.Now()
		ok := C.speak(h, ct, C.uintptr_t(hd), &r)
		wall := time.Since(start).Seconds()
		C.free(unsafe.Pointer(ct))
		hd.Delete()
		if !ok {
			fmt.Println("speak failed:", C.GoString(C.ptts_last_error(h)))
			os.Exit(1)
		}
		sec := float64(s.n) / 24000
		all = append(all, res{wall, sec, float64(r.ttfa_ms)})
		if per[ch] == nil {
			per[ch] = &[2]float64{}
			order = append(order, ch)
		}
		per[ch][0] += wall
		per[ch][1] += sec
		if s.keep {
			keep = append(keep, s.pcm...)
			keep = append(keep, make([]float32, 24000/2)...)
		}
		if len(all) == 1 {
			fmt.Printf("first unit (cold): first audio after %.0f ms, %.1fs of audio in %.2fs\n", float64(r.ttfa_ms), sec, wall)
		}
	}
	var synth, audio float64
	ttfas := make([]float64, len(all))
	for i, r := range all {
		synth += r.synth
		audio += r.audio
		ttfas[i] = r.ttfa
	}
	for _, ch := range order {
		fmt.Printf("  ch %-4s audio %6.1fs  synth %6.1fs  RTF %.3f\n", ch, per[ch][1], per[ch][0], per[ch][0]/per[ch][1])
	}
	sort.Float64s(ttfas)
	_, peak := vm()
	fmt.Printf("TOTAL units %d  audio %.1fs  synth %.1fs  RTF %.3f  (keeps up to %.1fx playback)\n", len(all), audio, synth, synth/audio, audio/synth)
	fmt.Printf("first audio per unit: median %.0f ms, p95 %.0f ms\n", ttfas[len(ttfas)/2], ttfas[len(ttfas)*95/100])
	fmt.Printf("peak RAM %.0f MB\n", peak)
	if *wav != "" {
		writeWAV(*wav, keep)
	}
}

func writeWAV(path string, pcm []float32) {
	f, _ := os.Create(path)
	defer f.Close()
	n := uint32(len(pcm) * 2)
	for _, v := range []any{[4]byte{'R', 'I', 'F', 'F'}, 36 + n, [4]byte{'W', 'A', 'V', 'E'}, [4]byte{'f', 'm', 't', ' '}, uint32(16), uint16(1), uint16(1), uint32(24000), uint32(48000), uint16(2), uint16(16), [4]byte{'d', 'a', 't', 'a'}, n} {
		binary.Write(f, binary.LittleEndian, v)
	}
	buf := make([]int16, len(pcm))
	for i, v := range pcm {
		buf[i] = int16(math.Max(-1, math.Min(1, float64(v))) * 32767)
	}
	binary.Write(f, binary.LittleEndian, buf)
}
