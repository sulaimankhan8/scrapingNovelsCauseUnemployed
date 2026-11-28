//go:build voicehost

// Command voicehost is inkshelfs-voice.exe: the Phonon voice engine in its
// own process. InkShelfs starts it with pipes on stdin/stdout and speaks the
// protocol in internal/tts. Build it with build_voice.ps1, which compiles
// Phonon's runtime (xn-ptts, Rust) into ptts_ffi.dll first.
//
//	inkshelfs-voice.exe -model DIR [-threads 2]
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"novelarchiver/internal/tts"
)

func main() {
	model := flag.String("model", "", "Phonon checkpoint folder (config.json, tokenizer.json, model.q8.gguf, voices/)")
	threads := flag.Int("threads", 2, "CPU threads for synthesis (1-2 is enough for one voice)")
	text := flag.String("say", "", "test: speak this to -out and exit")
	out := flag.String("out", "say.wav", "test: WAV path for -say")
	voice := flag.String("voice", "", "test: voice for -say")
	flag.Parse()
	if *model == "" {
		fmt.Fprintln(os.Stderr, "usage: inkshelfs-voice -model DIR [-threads N]")
		os.Exit(2)
	}
	// The engine sizes its thread pool from this on load, and must be
	// called from one OS thread.
	os.Setenv("RAYON_NUM_THREADS", strconv.Itoa(*threads))
	runtime.LockOSThread()

	e, err := openPhonon(*model)
	if err != nil {
		fmt.Fprintln(os.Stderr, "voicehost:", err)
		os.Exit(1)
	}
	defer e.Close()
	if *text != "" {
		if err := sayToFile(e, *voice, *text, *out); err != nil {
			fmt.Fprintln(os.Stderr, "voicehost:", err)
			os.Exit(1)
		}
		return
	}
	if err := tts.Serve(os.Stdin, os.Stdout, e); err != nil {
		fmt.Fprintln(os.Stderr, "voicehost:", err)
		os.Exit(1)
	}
}

// modelVersion identifies the checkpoint for cache keys: a change of model
// or config re-renders, a change of voice files doesn't need to.
func modelVersion(dir string) string {
	h := sha256.New()
	for _, f := range []string{"config.json", "tokenizer.json"} {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err == nil {
			h.Write(b)
		}
	}
	if st, err := os.Stat(filepath.Join(dir, "model.q8.gguf")); err == nil {
		fmt.Fprint(h, st.Size())
	}
	return "phonon31m-" + hex.EncodeToString(h.Sum(nil))[:12]
}
