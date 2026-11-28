// Command webview2-s3 is spike S3 from AUDIOBOOK_PLAN.md: does WebView2,
// hosted by Wails exactly like InkShelfs, (1) play and seek a WAV served by
// the in-process asset handler, and (2) hand the page's navigator.mediaSession
// to Windows (SMTC: media flyout, lock screen, hardware media keys)?
//
// Every request, Range header, page event and media-session action is
// written to s3.log with a timestamp.
package main

import (
	"embed"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

//go:embed all:frontend
var assets embed.FS

var (
	logMu sync.Mutex
	logF  *os.File
	start = time.Now()
)

func logf(format string, a ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	fmt.Fprintf(logF, "%7.2fs %s\n", time.Since(start).Seconds(), fmt.Sprintf(format, a...))
	logF.Sync()
}

type statusWriter struct {
	http.ResponseWriter
	code  int
	bytes int
}

func (s *statusWriter) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }
func (s *statusWriter) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = 200
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

func main() {
	dir, _ := os.Getwd()
	logF, _ = os.Create(filepath.Join(dir, "s3.log"))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/log":
			logf("PAGE %s", r.URL.Query().Get("e"))
			w.WriteHeader(204)
		case "/audio/chapter.wav", "/cover.jpg":
			sw := &statusWriter{ResponseWriter: w}
			http.ServeFile(sw, r, filepath.Join(dir, filepath.Base(r.URL.Path)))
			logf("GET %s Range=%q -> %d (%d bytes) Content-Range=%q", r.URL.Path, r.Header.Get("Range"), sw.code, sw.bytes, w.Header().Get("Content-Range"))
		default:
			logf("GET %s -> 404", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	err := wails.Run(&options.App{
		Title:       "InkShelfs S3 media test",
		Width:       900,
		Height:      560,
		AssetServer: &assetserver.Options{Assets: assets, Handler: handler},
		Windows: &windows.Options{
			WebviewUserDataPath: filepath.Join(os.Getenv("LOCALAPPDATA"), "InkShelfs-S3", "WebView2"),
		},
	})
	if err != nil {
		logf("wails error: %v", err)
	}
}
