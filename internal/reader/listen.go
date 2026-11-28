package reader

import (
	"bytes"
	"embed"
	"encoding/json"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"novelarchiver/internal/library"
	"novelarchiver/internal/narrate"
)

// Listen mode: the player in the chapter page talks to these routes.
//
//	/library/_listen/player.js|player.css   the player itself
//	/library/{slug}/listen/{n}              render status (and "start rendering")
//	/library/{slug}/listen/{n}/script       sentence positions, for highlighting
//	/library/{slug}/listen/{n}/block_NNN.wav
//	/library/{slug}/listen/{n}/position?seg=  remember where listening stopped
//	/library/{slug}/{n}?part=json           a chapter's text, for in-place chapter changes

//go:embed listen_assets/*
var listenAssets embed.FS

func (h *Handler) listenAsset(w http.ResponseWriter, r *http.Request, name string) {
	data, err := listenAssets.ReadFile("listen_assets/" + path.Base(name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch path.Ext(name) {
	case ".js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// listenPreview serves /library/_listen/preview?voice=NAME: a sample line
// in that voice, for choosing voices in Settings.
func (h *Handler) listenPreview(w http.ResponseWriter, r *http.Request) {
	wav, err := h.Listen.Preview(r.URL.Query().Get("voice"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "preview.wav", time.Time{}, bytes.NewReader(wav))
}

// listenRoute serves /library/{slug}/listen/...
func (h *Handler) listenRoute(w http.ResponseWriter, r *http.Request, b *library.Book, rest string) {
	parts := strings.SplitN(rest, "/", 2)
	n, err := strconv.Atoi(parts[0])
	if err != nil {
		http.NotFound(w, r)
		return
	}
	what := ""
	if len(parts) == 2 {
		what = parts[1]
	}
	switch {
	case what == "":
		h.Listen.Want(b.Slug, n)
		writeJSON(w, h.Listen.Status(b.Slug, n))
	case what == "script":
		s, err := h.Listen.Script(b.Slug, n)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, scriptJSON(s))
	case what == "position":
		seg, _ := strconv.Atoi(r.URL.Query().Get("seg"))
		if err := h.Store.SetListenPosition(b.Slug, n, seg); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// The audio cache keeps chapters being listened to longest and
		// lets chapters heard to the end go first.
		if r.URL.Query().Get("done") == "1" {
			h.Listen.Finished(b.Slug, n)
		} else {
			h.Listen.Touch(b.Slug, n)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		p, err := h.Listen.BlockPath(b.Slug, n, what)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, p) // handles Range, so seeking works
	}
}

// scriptJSON is the compact form the player needs: for each segment its
// id, top-level block, UTF-16 start/end inside it, kind and text length.
func scriptJSON(s *narrate.Script) map[string]any {
	segs := make([][]any, len(s.Segments))
	for i, g := range s.Segments {
		segs[i] = []any{g.ID, g.Block, g.Start, g.End, string(g.Kind), len([]rune(g.Spoken))}
	}
	return map[string]any{"title": s.Title, "segments": segs}
}

// chapterPart returns a chapter's text and navigation as JSON, so listen
// mode can move to the next chapter without reloading the page (a reload
// would stop the audio and drop the media controls).
func (h *Handler) chapterPart(w http.ResponseWriter, b *library.Book, n int) {
	idx := -1
	for i, c := range b.Chapters {
		if c.Number == n {
			idx = i
		}
	}
	if idx < 0 {
		http.Error(w, "No such chapter.", http.StatusNotFound)
		return
	}
	body, err := h.Store.ReadChapter(b.Slug, n)
	listenable := err == nil
	if b.Foreign() && err == nil {
		if en, e := h.Store.ReadTranslation(b.Slug, n); e == nil {
			body = en
		} else {
			listenable = false
		}
	}
	prev, next := 0, 0
	if idx > 0 {
		prev = b.Chapters[idx-1].Number
	}
	if idx < len(b.Chapters)-1 {
		next = b.Chapters[idx+1].Number
	}
	if err == nil {
		_ = h.Store.SetReading(b.Slug, n)
	}
	writeJSON(w, map[string]any{
		"number": n, "title": b.Chapters[idx].Title, "book": b.Title, "total": len(b.Chapters),
		"prev": prev, "next": next, "html": body, "listen": listenable && h.Listen != nil,
	})
}
