package docmost

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeAttachmentServer serves the login and attachment routes the inliner needs, and
// records how often each attachment was actually downloaded.
type fakeAttachmentServer struct {
	mu      sync.Mutex
	logins  int
	body    []byte
	ctype   string
	status  int
	once401 bool
	hits    map[string]int
}

func (f *fakeAttachmentServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.logins++
		f.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "authToken", Value: "session-token"})
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/files/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/files/")
		id, _, ok := strings.Cut(rest, "/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer session-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		if f.hits == nil {
			f.hits = map[string]int{}
		}
		f.hits[id]++
		if f.once401 {
			f.once401 = false
			f.mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "expired", Value: "1"})
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		status, body, ctype := f.status, f.body, f.ctype
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", ctype)
		_, _ = w.Write(body)
	})
	return mux
}

func pngBytes(t *testing.T, padTo int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	data := buf.Bytes()
	if padTo > len(data) {
		data = append(data, make([]byte, padTo-len(data))...)
	}
	return data
}

func newTestInliner(t *testing.T, srv *httptest.Server, maxBytes int) *assetInliner {
	t.Helper()
	cfg, err := parseConfig(testConfig(srv.URL))
	if err != nil {
		t.Fatalf("parseConfig() error = %v", err)
	}
	if !cfg.inlineImages {
		t.Fatal("inline_images must default to true")
	}
	cl := newClient(cfg)
	t.Cleanup(cl.http.CloseIdleConnections)
	return newAssetInliner(cl, maxBytes)
}

func TestInlineImagesRewritesAttachments(t *testing.T) {
	allowTestServer(t)
	fake := &fakeAttachmentServer{body: pngBytes(t, 0), ctype: "image/png"}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	inliner := newTestInliner(t, srv, maxImageBytes)
	const id = "11111111-2222-3333-4444-555555555555"
	body := "# Doc\n\n" +
		"![diagram](/api/files/" + id + "/diagram.png)\n\n" +
		"![again](/api/files/" + id + "/diagram.png)\n\n" +
		"![external](https://cdn.example.com/x.png)\n"

	got := inliner.inline(context.Background(), body)

	if n := strings.Count(got, "data:image/png;base64,"); n != 2 {
		t.Fatalf("inlined %d occurrences, want 2:\n%s", n, got)
	}
	if !strings.Contains(got, "![diagram](data:image/png;base64,") {
		t.Fatalf("alt text lost:\n%s", got)
	}
	if !strings.Contains(got, "![external](https://cdn.example.com/x.png)") {
		t.Fatalf("external image must be left untouched:\n%s", got)
	}
	if fake.hits[id] != 1 {
		t.Fatalf("attachment downloaded %d times, want 1 (deduplicated)", fake.hits[id])
	}
}

func TestInlineImagesSkipsNonImageAndForeignHost(t *testing.T) {
	allowTestServer(t)
	fake := &fakeAttachmentServer{body: []byte("<html>login</html>"), ctype: "text/html"}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	inliner := newTestInliner(t, srv, maxImageBytes)
	body := "![a](/api/files/aaaaaaaa-1111/photo.png)\n" +
		"![b](https://evil.example.com/api/files/bbbbbbbb-2222/photo.png)\n"

	got := inliner.inline(context.Background(), body)
	if got != body {
		t.Fatalf("non-image or foreign host was rewritten:\n%s", got)
	}
	if fake.hits["aaaaaaaa-1111"] != 1 || len(fake.hits) != 1 {
		t.Fatalf("unexpected download set: %v", fake.hits)
	}
}

func TestInlineImagesRespectsPageBudget(t *testing.T) {
	allowTestServer(t)
	fake := &fakeAttachmentServer{body: pngBytes(t, 0), ctype: "image/png"}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	inliner := newTestInliner(t, srv, maxImageBytes)
	var b strings.Builder
	for i := 0; i < maxPageImages+5; i++ {
		fmt.Fprintf(&b, "![p%d](/api/files/attachment-%03d/photo.png)\n", i, i)
	}

	got := inliner.inline(context.Background(), b.String())
	if n := strings.Count(got, "data:image/png;base64,"); n != maxPageImages {
		t.Fatalf("inlined %d images, want %d", n, maxPageImages)
	}
	if n := len(fake.hits); n != maxPageImages {
		t.Fatalf("downloaded %d attachments, want %d", n, maxPageImages)
	}
}

func TestInlineImagesSkipsOversize(t *testing.T) {
	allowTestServer(t)
	fake := &fakeAttachmentServer{body: pngBytes(t, 4096), ctype: "image/png"}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	inliner := newTestInliner(t, srv, 1024)
	body := "![big](/api/files/aaaaaaaa-1111/photo.png)\n"

	if got := inliner.inline(context.Background(), body); got != body {
		t.Fatalf("oversize image was inlined:\n%s", got)
	}
}

func TestInlineImagesRetriesExpiredSession(t *testing.T) {
	allowTestServer(t)
	fake := &fakeAttachmentServer{body: pngBytes(t, 0), ctype: "image/png", once401: true}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	inliner := newTestInliner(t, srv, maxImageBytes)
	body := "![a](/api/files/aaaaaaaa-1111/photo.png)\n"

	got := inliner.inline(context.Background(), body)
	if !strings.Contains(got, "data:image/png;base64,") {
		t.Fatalf("image not inlined after re-login:\n%s", got)
	}
	if fake.logins != 2 {
		t.Fatalf("logins = %d, want 2 (initial plus one re-login)", fake.logins)
	}
}

func TestInlineImagesDisabled(t *testing.T) {
	allowTestServer(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL.Path)
	}))
	defer srv.Close()

	var inliner *assetInliner
	body := "![a](/api/files/aaaaaaaa-1111/photo.png)\n"
	if got := inliner.inline(context.Background(), body); got != body {
		t.Fatalf("nil inliner changed the body:\n%s", got)
	}
}

func TestImageMime(t *testing.T) {
	png := pngBytes(t, 0)
	if mime, ok := imageMime("image/png; charset=binary", png); !ok || mime != "image/png" {
		t.Fatalf("imageMime(header) = %q, %t", mime, ok)
	}
	if mime, ok := imageMime("", png); !ok || mime != "image/png" {
		t.Fatalf("imageMime(sniff) = %q, %t", mime, ok)
	}
	if _, ok := imageMime("text/html", []byte("<html></html>")); ok {
		t.Fatal("imageMime accepted text/html")
	}
}
