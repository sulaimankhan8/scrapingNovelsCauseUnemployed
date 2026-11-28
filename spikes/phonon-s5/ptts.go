package main

/*
#cgo CFLAGS: -I${SRCDIR}/include
#cgo LDFLAGS: -L${SRCDIR}/bin -lptts_ffi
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
	"errors"
	"runtime/cgo"
	"strings"
	"unsafe"
)

// Phonon wraps a ptts handle (one model, used from one goroutine).
type Phonon struct{ h *C.PttsHandle }

type sink struct{ pcm []float32 }

//export goFrame
func goFrame(pcm *C.float, n C.size_t, user C.uintptr_t) C.bool {
	s := cgo.Handle(user).Value().(*sink)
	s.pcm = append(s.pcm, unsafe.Slice((*float32)(unsafe.Pointer(pcm)), int(n))...)
	return C.bool(true)
}

func lastErr(h *C.PttsHandle) error {
	p := C.ptts_last_error(h)
	if p == nil {
		return errors.New("unknown ptts error")
	}
	return errors.New(C.GoString(p))
}

// OpenPhonon loads a checkpoint folder.
func OpenPhonon(dir, lang string) (*Phonon, error) {
	cd, cl := C.CString(dir), C.CString(lang)
	defer C.free(unsafe.Pointer(cd))
	defer C.free(unsafe.Pointer(cl))
	h := C.ptts_new(cd, C.PTTS_UNIT_CPU, cl)
	if h == nil {
		return nil, lastErr(nil)
	}
	return &Phonon{h}, nil
}

func (p *Phonon) Close() { C.ptts_free(p.h) }

func nulList(c *C.char) []string {
	if c == nil {
		return nil
	}
	var out []string
	for {
		s := C.GoString(c)
		if s == "" {
			return out
		}
		out = append(out, s)
		c = (*C.char)(unsafe.Add(unsafe.Pointer(c), len(s)+1))
	}
}

func (p *Phonon) Voices() []string { return nulList(C.ptts_voices(p.h)) }

func (p *Phonon) SetVoice(name string) error {
	c := C.CString(name)
	defer C.free(unsafe.Pointer(c))
	if !C.ptts_set_voice(p.h, c) {
		return lastErr(p.h)
	}
	return nil
}

func (p *Phonon) SetSeed(seed uint64) { C.ptts_set_seed(p.h, C.uint64_t(seed)) }

// Result of one utterance.
type Result struct {
	PCM     []float32
	TTFAms  float64
	TotalMs float64
}

// Speak synthesizes text to 24 kHz mono float PCM.
func (p *Phonon) Speak(text string) (Result, error) {
	s := &sink{}
	h := cgo.NewHandle(s)
	defer h.Delete()
	ct := C.CString(strings.TrimSpace(text))
	defer C.free(unsafe.Pointer(ct))
	var r C.PttsResult
	if !C.speak(p.h, ct, C.uintptr_t(h), &r) {
		return Result{}, lastErr(p.h)
	}
	return Result{PCM: s.pcm, TTFAms: float64(r.ttfa_ms), TotalMs: float64(r.total_ms)}, nil
}
