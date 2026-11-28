package web

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every page links the browser icons (SPEC 9), and the linked files are served.
func TestFavicon(t *testing.T) {
	icons := []string{"favicon.ico", "favicon-32.png", "favicon-192.png", "apple-touch-icon.png"}
	pages, err := fs.Glob(staticFS, "static/*.html")
	if err != nil || len(pages) == 0 {
		t.Fatalf("no pages: %v", err)
	}
	for _, p := range pages {
		b, err := fs.ReadFile(staticFS, p)
		if err != nil {
			t.Fatal(err)
		}
		for _, icon := range icons {
			if !strings.Contains(string(b), `href="`+icon+`"`) {
				t.Errorf("%s does not link %s", p, icon)
			}
		}
	}
	sub, _ := fs.Sub(staticFS, "static")
	h := http.FileServer(http.FS(sub))
	for _, icon := range icons {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/"+icon, nil))
		magic := []byte("\x89PNG")
		if icon == "favicon.ico" {
			magic = []byte{0, 0, 1, 0}
		}
		if w.Code != http.StatusOK || !bytes.HasPrefix(w.Body.Bytes(), magic) {
			t.Errorf("/%s: status %d, wrong or missing content", icon, w.Code)
		}
	}
}
