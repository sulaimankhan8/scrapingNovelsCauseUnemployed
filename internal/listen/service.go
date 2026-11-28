package listen

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"novelarchiver/internal/library"
	"novelarchiver/internal/narrate"
	"novelarchiver/internal/narrate/lexicon"
	"novelarchiver/internal/tts"
	"novelarchiver/internal/voicepack"
)

// Status is what the player polls while it plays.
type Status struct {
	// State is "ready" (all blocks written), "rendering", "queued",
	// "novoice" (voice pack not installed), "notext" or "error".
	State   string   `json:"state"`
	Error   string   `json:"error,omitempty"`
	Chapter *Chapter `json:"chapter,omitempty"`
}

// Service renders the chapter being listened to, then the next one, one at
// a time in the background. It is safe for concurrent use.
type Service struct {
	Store    *library.Store
	Config   Config
	Glossary *lexicon.Glossary
	// Find locates the voice program and model; FindVoice by default.
	Find func() (exe, model string, err error)
	// Cache keeps rendered audio for recent chapters only (see cache.go).
	Cache *Cache
	// OnPack is told about voice pack download progress (Settings screen).
	OnPack func(PackStatus)

	mu      sync.Mutex
	r       *Renderer
	host    *tts.Host
	voiceOK error
	want    job // what the listener is on
	running *job
	cancel  context.CancelFunc
	wake    chan struct{}
	errs    map[job]string
	fresh   map[job]bool // chapters known to be fully rendered with the current settings
	started bool
	closed  bool
	done    chan struct{} // closed when the worker has stopped

	pack     packState
	previews map[string][]byte
}

type job struct {
	slug     string
	ch       int
	prefetch bool
}

func (j job) id() job { return job{slug: j.slug, ch: j.ch} }

// NewService prepares a service; the voice program starts on first use.
func NewService(st *library.Store, cfg Config) *Service {
	cache := NewCache(st.Root, func(r ChapterRef) string { return chapterDir(st, r.Slug, r.Chapter) }, DefaultLimits)
	return &Service{Store: st, Config: cfg, Glossary: lexicon.New(lexicon.Starter()), wake: make(chan struct{}, 1),
		errs: map[job]string{}, fresh: map[job]bool{}, Cache: cache}
}

// FindVoice looks for the voice program and the Phonon voice pack: the
// program can be an INKSHELFS_VOICEHOST override, beside the app, in the
// voices folder, or a developer build in buildoice; the pack must be the
// version this build expects (see internal/voicepack).
func FindVoice() (exe, model string, err error) {
	p := voicepack.Phonon()
	model = p.Dir(VoicesDir())
	if !p.Installed(model) {
		return "", "", ErrNoVoicePack
	}
	exe, err = findProgram()
	if err != nil {
		return "", "", err
	}
	return exe, model, nil
}

// ready starts the renderer and voice host once. Callers hold s.mu.
func (s *Service) ready() error {
	if s.r != nil || s.voiceOK != nil {
		return s.voiceOK
	}
	find := s.Find
	if find == nil {
		find = FindVoice
	}
	exe, model, err := find()
	if err != nil {
		s.voiceOK = err
		return err
	}
	s.host = tts.NewHost(tts.HostOptions{Exe: exe, Args: []string{"-model", model, "-threads", "2"}})
	s.r = &Renderer{Store: s.Store, Engine: s.host, Glossary: s.Glossary, Config: s.Config}
	return nil
}

// SetEngine replaces the voice engine (tests, or a future in-process one).
func (s *Service) SetEngine(e tts.Engine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.r = &Renderer{Store: s.Store, Engine: e, Glossary: s.Glossary, Config: s.Config}
	s.voiceOK = nil
}

// Available reports whether listening can work at all.
func (s *Service) Available() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready()
}

// Want says the listener is on (slug, ch): render it now, then prefetch
// the next chapter. A prefetch of another chapter is cancelled.
func (s *Service) Want(slug string, ch int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ready() != nil {
		return
	}
	j := job{slug: slug, ch: ch}
	if s.want.id() != j {
		s.want = j
		if s.running != nil && s.running.id() != j && s.running.prefetch && s.cancel != nil {
			s.cancel()
		}
	}
	delete(s.errs, j)  // asking again retries a failed chapter
	delete(s.fresh, j) // and re-checks the text (it may have been re-downloaded)
	if !s.started {
		s.started = true
		s.done = make(chan struct{})
		go s.worker()
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) worker() {
	defer close(s.done)
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		next, ok := s.pick()
		if !ok {
			s.mu.Unlock()
			<-s.wake
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.running, s.cancel = &next, cancel
		r := s.r
		s.mu.Unlock()

		_, err := r.Render(ctx, next.slug, next.ch, nil)
		cancel()

		s.mu.Lock()
		s.running, s.cancel = nil, nil
		switch {
		case err == nil:
			s.fresh[next.id()] = true
		case errors.Is(err, context.Canceled):
		default:
			s.errs[next.id()] = err.Error()
		}
		if !errors.Is(err, ErrNoText) {
			s.Cache.Rendered(ChapterRef{next.slug, next.ch}, err == nil)
			s.evictLocked()
		}
		s.mu.Unlock()
	}
}

// pick chooses the next render: the wanted chapter, then the one after it.
// Callers hold s.mu.
func (s *Service) pick() (job, bool) {
	if s.want.slug == "" || s.r == nil { // r is nil while the voice program is replaced
		return job{}, false
	}
	if _, failed := s.errs[s.want.id()]; !failed && !s.isFresh(s.want) {
		return s.want, true
	}
	if n := s.nextChapter(s.want.slug, s.want.ch); n > 0 {
		j := job{slug: s.want.slug, ch: n, prefetch: true}
		if _, failed := s.errs[j.id()]; !failed && !s.isFresh(j) {
			return j, true
		}
	}
	return job{}, false
}

// isFresh reports whether a chapter's blocks are complete and match the
// current text and settings. Callers hold s.mu.
func (s *Service) isFresh(j job) bool {
	if s.fresh[j.id()] {
		return true
	}
	if s.r == nil {
		return false
	}
	ok := s.r.Fresh(j.slug, j.ch)
	if ok {
		s.fresh[j.id()] = true
	}
	return ok
}

func (s *Service) nextChapter(slug string, ch int) int {
	b, err := s.Store.Load(slug)
	if err != nil {
		return 0
	}
	for i, c := range b.Chapters {
		if c.Number == ch {
			for _, n := range b.Chapters[i+1:] {
				if n.State == library.StateOK && (!b.Foreign() || n.Translated) {
					return n.Number
				}
			}
		}
	}
	return 0
}

// protected is what eviction must never delete: the chapter being listened
// to, the one rendering, and the next one. Callers hold s.mu.
func (s *Service) protected() map[ChapterRef]bool {
	p := map[ChapterRef]bool{}
	if s.want.slug != "" {
		p[ChapterRef{s.want.slug, s.want.ch}] = true
		if n := s.nextChapter(s.want.slug, s.want.ch); n > 0 {
			p[ChapterRef{s.want.slug, n}] = true
		}
	}
	if s.running != nil {
		p[ChapterRef{s.running.slug, s.running.ch}] = true
	}
	return p
}

// evictLocked trims the cache. Callers hold s.mu.
func (s *Service) evictLocked() {
	for _, r := range s.Cache.Evict(s.protected()) {
		delete(s.fresh, job{slug: r.Slug, ch: r.Chapter})
	}
}

// SetLimits changes how much audio is kept, and applies it now.
func (s *Service) SetLimits(l Limits) {
	s.Cache.SetLimits(l)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictLocked()
}

// Touch records that a chapter is being listened to (it is kept longest).
func (s *Service) Touch(slug string, ch int) { s.Cache.Touch(ChapterRef{slug, ch}) }

// Finished records that a chapter was listened to the end (deleted first).
func (s *Service) Finished(slug string, ch int) { s.Cache.Finished(ChapterRef{slug, ch}) }

// Usage reports how much audio is stored.
func (s *Service) Usage() Usage { return s.Cache.Usage() }

// ClearAudio deletes all stored audio except what is playing or rendering.
func (s *Service) ClearAudio() Usage {
	s.mu.Lock()
	for _, r := range s.Cache.Clear(s.protected()) {
		delete(s.fresh, job{slug: r.Slug, ch: r.Chapter})
	}
	s.mu.Unlock()
	return s.Cache.Usage()
}

// Maintain tidies the audio cache at startup: it removes the book-wide
// clip folders of the first listen-mode builds and applies the limits.
func (s *Service) Maintain() {
	if books, err := s.Store.List(); err == nil {
		for _, b := range books {
			_ = os.RemoveAll(filepath.Join(s.Store.AudioDir(b.Slug), "clips"))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictLocked()
}

// Status reports a chapter's render state and the blocks written so far.
func (s *Service) Status(slug string, ch int) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return Status{State: "novoice", Error: err.Error()}
	}
	j := job{slug: slug, ch: ch}
	if e, ok := s.errs[j]; ok {
		if e == ErrNoText.Error() {
			return Status{State: "notext", Error: e}
		}
		return Status{State: "error", Error: e}
	}
	if s.running != nil && s.running.id() == j {
		return Status{State: "rendering", Chapter: s.r.Live(slug, ch)}
	}
	if s.isFresh(j) {
		c, _ := s.r.Load(slug, ch)
		if c != nil && j == s.want.id() {
			s.Cache.Touch(ChapterRef{slug, ch})
		}
		return Status{State: "ready", Chapter: c}
	}
	return Status{State: "queued"}
}

// Script is the narration script the player highlights from.
func (s *Service) Script(slug string, ch int) (*narrate.Script, error) {
	s.mu.Lock()
	err := s.ready()
	r := s.r
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	b, err := s.Store.Load(slug)
	if err != nil {
		return nil, err
	}
	return r.Script(b, ch)
}

var blockName = regexp.MustCompile(`^block_\d{3}\.wav$`)

// BlockPath resolves one block file of a chapter.
func (s *Service) BlockPath(slug string, ch int, file string) (string, error) {
	if !blockName.MatchString(file) {
		return "", fmt.Errorf("bad block name %q", file)
	}
	s.mu.Lock()
	err := s.ready()
	r := s.r
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	if _, err := s.Store.FilePath(slug, "audio"); err != nil {
		return "", err
	}
	return filepath.Join(r.ChapterDir(slug, ch), file), nil
}

// Close stops rendering and the voice program.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	host := s.host
	done := s.done
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	// Let a cancelled render finish its current file before the voice
	// program goes away (and before the app exits).
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	if host != nil {
		_ = host.Close()
	}
}
