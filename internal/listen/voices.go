package listen

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"novelarchiver/internal/audio"
	"novelarchiver/internal/voicepack"
)

// Errors FindVoice returns, so the UI can say what's missing.
var (
	ErrNoVoicePack = errors.New("the Phonon voice isn't downloaded yet")
	ErrNoProgram   = errors.New("the voice program (inkshelfs-voice.exe) isn't installed")
)

// VoicesDir is where voice packs are installed.
func VoicesDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		if d, err := os.UserCacheDir(); err == nil {
			base = d
		}
	}
	return filepath.Join(base, "InkShelfs", "voices")
}

// VoiceInfo describes one voice for the Settings screen.
type VoiceInfo struct {
	Name        string `json:"name"`
	Group       string `json:"group"` // "US female", "UK male", "Characters", …
	Description string `json:"description,omitempty"`
}

// PackStatus is the Settings screen's view of listen mode's voice.
type PackStatus struct {
	Name        string      `json:"name"`
	SizeBytes   int64       `json:"sizeBytes"`
	Installed   bool        `json:"installed"`
	Program     bool        `json:"program"` // the voice program is present
	Downloading bool        `json:"downloading"`
	Done        int64       `json:"done"`
	Total       int64       `json:"total"`
	Error       string      `json:"error,omitempty"`
	Voices      []VoiceInfo `json:"voices,omitempty"`
	Narrator    string      `json:"narrator"`
	System      string      `json:"system"`
}

type packState struct {
	downloading bool
	progress    voicepack.Progress
	err         string
	cancel      context.CancelFunc
}

// findProgram locates the voice program: an INKSHELFS_VOICEHOST override,
// the downloaded copy (if it is the version this build expects), or a
// developer build in buildoice.
func findProgram() (string, error) {
	var candidates []string
	if v := os.Getenv("INKSHELFS_VOICEHOST"); v != "" {
		candidates = append(candidates, v)
	}
	if vh := voicepack.VoiceHost(); vh.Installed(vh.Dir(VoicesDir())) {
		candidates = append(candidates, filepath.Join(vh.Dir(VoicesDir()), "inkshelfs-voice.exe"))
	}
	candidates = append(candidates, filepath.Join("build", "voice", "inkshelfs-voice.exe"))
	for _, c := range candidates {
		if _, e := os.Stat(c); e == nil {
			if abs, e := filepath.Abs(c); e == nil {
				c = abs
			}
			return c, nil
		}
	}
	return "", ErrNoProgram
}

// needed lists the packs still to download: the voice, and the voice
// program unless one is already available (a developer build).
func needed() []voicepack.Pack {
	var out []voicepack.Pack
	if p := voicepack.Phonon(); !p.Installed(p.Dir(VoicesDir())) {
		out = append(out, p)
	}
	if _, err := findProgram(); err != nil {
		out = append(out, voicepack.VoiceHost())
	}
	return out
}

// PackStatus reports the voice download and the voices it offers.
func (s *Service) PackStatus() PackStatus {
	p := voicepack.Phonon()
	dir := p.Dir(VoicesDir())
	_, progErr := findProgram()
	s.mu.Lock()
	st := PackStatus{Name: "Phonon", Program: progErr == nil, Downloading: s.pack.downloading,
		Done: s.pack.progress.Done, Total: s.pack.progress.Total, Error: s.pack.err,
		Narrator: s.Config.Roles.Narrator, System: s.Config.Roles.System}
	s.mu.Unlock()
	for _, n := range needed() {
		st.SizeBytes += n.Bytes()
	}
	st.Installed = p.Installed(dir) && st.Program
	if p.Installed(dir) {
		st.Voices = readVoices(dir)
	}
	return st
}

// readVoices lists the English voices a pack folder holds.
func readVoices(dir string) []VoiceInfo {
	f, err := os.Open(filepath.Join(dir, "voices.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []VoiceInfo
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		var r struct {
			Name, Language, Locale, Gender, Description string
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.Language != "en" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "voices", r.Name+".safetensors")); err != nil {
			continue
		}
		group := "Characters"
		if r.Locale == "en-us" || r.Locale == "en-gb" {
			group = map[string]string{"en-us": "US", "en-gb": "UK"}[r.Locale] + " " + strings.ToLower(r.Gender)
		}
		out = append(out, VoiceInfo{Name: r.Name, Group: group, Description: r.Description})
	}
	order := map[string]int{"US female": 0, "US male": 1, "UK female": 2, "UK male": 3, "Characters": 4}
	sort.SliceStable(out, func(i, j int) bool { return order[out[i].Group] < order[out[j].Group] })
	return out
}

// DownloadPack downloads the voice in the background; OnPack (if set) is
// told about progress and the result.
func (s *Service) DownloadPack() {
	s.mu.Lock()
	if s.pack.downloading {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.pack = packState{downloading: true, cancel: cancel}
	s.mu.Unlock()
	s.notifyPack()
	go func() {
		packs := needed()
		var total, offset int64
		for _, p := range packs {
			total += p.Bytes()
		}
		var err error
		for _, p := range packs {
			if p.ID == voicepack.VoiceHost().ID {
				s.stopHost() // Windows can't replace a running program's files
			}
			err = voicepack.Download(ctx, p, p.Dir(VoicesDir()), func(pr voicepack.Progress) {
				s.mu.Lock()
				s.pack.progress = voicepack.Progress{Done: offset + pr.Done, Total: total, File: pr.File}
				s.mu.Unlock()
				s.notifyPack()
			})
			if err != nil {
				break
			}
			offset += p.Bytes()
		}
		s.mu.Lock()
		s.pack.downloading, s.pack.cancel = false, nil
		switch {
		case err == nil:
			s.pack.err = ""
			s.voiceOK = nil // look for the voice again
		case errors.Is(err, context.Canceled):
			s.pack.err = ""
		default:
			s.pack.err = err.Error()
		}
		s.mu.Unlock()
		s.notifyPack()
	}()
}

// stopHost stops the voice program and forgets it, so the next use finds
// (and starts) whichever program is installed then.
func (s *Service) stopHost() {
	s.mu.Lock()
	host := s.host
	s.host, s.r, s.voiceOK = nil, nil, nil
	s.mu.Unlock()
	if host != nil {
		_ = host.Close()
	}
}

// CancelPackDownload stops a download (it resumes from where it stopped).
func (s *Service) CancelPackDownload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pack.cancel != nil {
		s.pack.cancel()
	}
}

func (s *Service) notifyPack() {
	if s.OnPack != nil {
		s.OnPack(s.PackStatus())
	}
}

// SetRoles picks the narrator and System voices. Chapters already rendered
// with other voices render again when played.
func (s *Service) SetRoles(r Roles) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Config.Roles == r {
		return
	}
	s.Config.Roles = r
	if s.r != nil {
		c := s.r.config()
		c.Roles = r
		s.r.SetConfig(c)
	}
	s.fresh = map[job]bool{}
	s.previews = nil
}

// PreviewLine is read by each voice in Settings.
const PreviewLine = `"Status Open!" Alex said, and a blue window appeared before him. Level up! Strength rose from fifteen to seventeen.`

// Preview speaks PreviewLine in a voice and returns it as WAV.
func (s *Service) Preview(voice string) ([]byte, error) {
	s.mu.Lock()
	if b, ok := s.previews[voice]; ok {
		s.mu.Unlock()
		return b, nil
	}
	err := s.ready()
	r := s.r
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	a, err := r.Engine.Speak(context.Background(), voice, PreviewLine)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	pcm := audio.Trim(a.PCM, r.Engine.SampleRate(), -50, 15)
	if err := audio.EncodeWAV(&buf, pcm, r.Engine.SampleRate()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.previews == nil {
		s.previews = map[string][]byte{}
	}
	s.previews[voice] = buf.Bytes()
	s.mu.Unlock()
	return buf.Bytes(), nil
}
