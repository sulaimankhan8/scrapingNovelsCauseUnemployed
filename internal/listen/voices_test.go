package listen

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestReadVoices(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "voices"), 0o755)
	lines := `{"name":"Miles","language":"en","locale":"en-us","gender":"male","description":"Resonant"}
{"name":"Maeve","language":"en","locale":"en-gb","gender":"female"}
{"name":"Master Aldric","language":"en","locale":"characters"}
{"name":"Nele","language":"de","locale":"de-de","gender":"female"}
{"name":"Ghost","language":"en","locale":"en-us","gender":"female"}
`
	_ = os.WriteFile(filepath.Join(dir, "voices.jsonl"), []byte(lines), 0o644)
	for _, n := range []string{"Miles", "Maeve", "Master Aldric", "Nele"} { // no file for Ghost
		_ = os.WriteFile(filepath.Join(dir, "voices", n+".safetensors"), []byte("x"), 0o644)
	}
	got := readVoices(dir)
	want := []VoiceInfo{{"Miles", "US male", "Resonant"}, {"Maeve", "UK female", ""}, {"Master Aldric", "Characters", ""}}
	if len(got) != len(want) {
		t.Fatalf("voices = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("voice %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestSetRolesAndPreview(t *testing.T) {
	st, r, eng := setup(t)
	s := NewService(st, r.Config)
	s.SetEngine(eng)
	defer s.Close()
	s.Want("demo", 1)
	waitFor(t, "ready", func() bool { return s.Status("demo", 1).State == "ready" })
	key := s.Status("demo", 1).Chapter.Key

	// New voices: the chapter is no longer fresh and renders again.
	s.SetRoles(Roles{Narrator: "B", System: "A"})
	s.Want("demo", 1)
	waitFor(t, "re-rendered", func() bool {
		st := s.Status("demo", 1)
		return st.State == "ready" && st.Chapter.Key != key
	})

	// Previews are WAV, cached per voice.
	calls := eng.calls
	a, err := s.Preview("A")
	if err != nil || !bytes.HasPrefix(a, []byte("RIFF")) || len(a) < 10000 {
		t.Fatalf("preview: %v, %d bytes", err, len(a))
	}
	if _, _ = s.Preview("A"); eng.calls != calls+1 {
		t.Errorf("second preview synthesized again (%d calls)", eng.calls-calls)
	}
}
