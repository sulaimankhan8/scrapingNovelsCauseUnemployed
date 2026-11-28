//go:build voicehost

package main

/*
#cgo CFLAGS: -I${SRCDIR}/../../build/voice
#cgo LDFLAGS: -L${SRCDIR}/../../build/voice -lptts_ffi
#include <stdlib.h>
#include "ptts.h"

extern bool goFrame(float *pcm, size_t n, uintptr_t user);

static bool frameTrampoline(const float *pcm, size_t n, void *user) {
	return goFrame((float *)pcm, n, (uintptr_t)user);
}

static bool speak(PttsHandle *h, const char *text, uintptr_t user, PttsResult *out) {
	return ptts_speak(h, text, frameTrampoline, (void *)user, out);
}
*/
import "C"

import (
	"context"
	"errors"
	"runtime/cgo"
	"strings"
	"time"
	"unsafe"

	"novelarchiver/internal/audio"
	"novelarchiver/internal/tts"
)

// phonon is a tts.Engine over ptts_ffi (Phonon's C library).
type phonon struct {
	h       *C.PttsHandle
	version string
	voices  []string
	current string
}

type sink struct{ pcm []float32 }

//export goFrame
func goFrame(pcm *C.float, n C.size_t, user C.uintptr_t) C.bool {
	s := cgo.Handle(user).Value().(*sink)
	s.pcm = append(s.pcm, unsafe.Slice((*float32)(unsafe.Pointer(pcm)), int(n))...)
	return C.bool(true)
}

func lastErr(h *C.PttsHandle) error {
	if p := C.ptts_last_error(h); p != nil {
		return errors.New(C.GoString(p))
	}
	return errors.New("unknown Phonon error")
}

func openPhonon(dir string) (*phonon, error) {
	cd, cl := C.CString(dir), C.CString("en")
	defer C.free(unsafe.Pointer(cd))
	defer C.free(unsafe.Pointer(cl))
	h := C.ptts_new(cd, C.PTTS_UNIT_CPU, cl)
	if h == nil {
		return nil, lastErr(nil)
	}
	p := &phonon{h: h, version: modelVersion(dir)}
	// The same text and voice always give the same audio, so cached clips
	// and re-renders match.
	C.ptts_set_seed(h, 1)
	c := C.ptts_voices(h)
	for c != nil {
		s := C.GoString(c)
		if s == "" {
			break
		}
		p.voices = append(p.voices, s)
		c = (*C.char)(unsafe.Add(unsafe.Pointer(c), len(s)+1))
	}
	return p, nil
}

func (p *phonon) Name() string     { return "phonon" }
func (p *phonon) Version() string  { return p.version }
func (p *phonon) Voices() []string { return p.voices }
func (p *phonon) SampleRate() int  { return 24000 }
func (p *phonon) Close() error     { C.ptts_free(p.h); return nil }

func (p *phonon) Speak(_ context.Context, voice, text string) (tts.Audio, error) {
	if voice != "" && voice != p.current {
		cv := C.CString(voice)
		ok := C.ptts_set_voice(p.h, cv)
		C.free(unsafe.Pointer(cv))
		if !ok {
			return tts.Audio{}, lastErr(p.h)
		}
		p.current = voice
	}
	// Re-seed per utterance: the take then depends only on (voice, text).
	C.ptts_set_seed(p.h, 1)
	s := &sink{}
	hd := cgo.NewHandle(s)
	defer hd.Delete()
	ct := C.CString(strings.TrimSpace(text))
	defer C.free(unsafe.Pointer(ct))
	var r C.PttsResult
	if !C.speak(p.h, ct, C.uintptr_t(hd), &r) {
		return tts.Audio{}, lastErr(p.h)
	}
	return tts.Audio{PCM: s.pcm, TTFA: time.Duration(float64(r.ttfa_ms) * float64(time.Millisecond)),
		Took: time.Duration(float64(r.total_ms) * float64(time.Millisecond))}, nil
}

func sayToFile(e *phonon, voice, text, path string) error {
	a, err := e.Speak(context.Background(), voice, text)
	if err != nil {
		return err
	}
	return audio.WriteWAV(path, a.PCM, 24000)
}
