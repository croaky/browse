package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/croaky/is"
)

func TestParseActions(t *testing.T) {
	is := is.New(t)

	got, err := parseActions([]string{"click=.tab", "wait=#drawer", "type=input[name=q]:acme", "sleep=250ms", "hover=a"})
	is.NoErr(err)
	is.Eq(len(got), 5)
	is.Eq(got[0], action{Name: "click", Arg: ".tab"})
	is.Eq(got[2], action{Name: "type", Arg: "input[name=q]:acme"})

	_, err = parseActions([]string{"tap=.x"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), "unknown name \"tap\""))

	_, err = parseActions([]string{"click"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), "want name=arg"))

	_, err = parseActions([]string{"type=input"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), "type=selector:text"))

	// A selector with a colon in it: \: is one literal colon, and the
	// first colon the backslash does not escape divides.
	_, err = parseActions([]string{`type=li\:nth-child(2):hello`})
	is.NoErr(err)

	_, err = parseActions([]string{"sleep=soon"})
	is.HasErr(err)

	// select divides as type does.
	got, err = parseActions([]string{"select=#rating:8"})
	is.NoErr(err)
	is.Eq(got[0], action{Name: "select", Arg: "#rating:8"})
	_, err = parseActions([]string{"select=#rating"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), "select=selector:value"))
}

func TestSplitType(t *testing.T) {
	is := is.New(t)

	sel, text, ok := splitType("#q:hello")
	is.True(ok)
	is.Eq(sel, "#q")
	is.Eq(text, "hello")

	// A colon in the text needs no escape: only the first one divides.
	sel, text, ok = splitType("#q:12:30")
	is.True(ok)
	is.Eq(sel, "#q")
	is.Eq(text, "12:30")

	// A colon in the selector takes a backslash.
	sel, text, ok = splitType(`li\:nth-child(2):hello`)
	is.True(ok)
	is.Eq(sel, "li:nth-child(2)")
	is.Eq(text, "hello")

	sel, text, ok = splitType(`input\:checked + label\:first-child:yes:no`)
	is.True(ok)
	is.Eq(sel, "input:checked + label:first-child")
	is.Eq(text, "yes:no")

	// No divider, and an empty selector, are both a refusal.
	_, _, ok = splitType("#q")
	is.True(!ok)
	_, _, ok = splitType(`li\:nth-child(2)`)
	is.True(!ok)
	_, _, ok = splitType(":hello")
	is.True(!ok)
}

func TestParseCookies(t *testing.T) {
	is := is.New(t)

	got, err := parseCookies("session=abc; theme = dark ;")
	is.NoErr(err)
	is.Eq(got, []cookie{{Name: "session", Value: "abc"}, {Name: "theme", Value: "dark"}})

	got, err = parseCookies("")
	is.NoErr(err)
	is.Eq(len(got), 0)

	_, err = parseCookies("nocookie")
	is.HasErr(err)
}

// TestCookieHost runs everywhere. With no list, only a loopback host
// receives the cookie. A list replaces that default and matches exactly.
func TestCookieHost(t *testing.T) {
	is := is.New(t)

	for _, c := range []struct{ host, list string }{
		{"localhost", ""},
		{"LocalHost.", ""},
		{"127.0.0.1", ""},
		{"127.9.9.9", " , "},
		{"::1", ""},
		{"::ffff:127.0.0.1", ""},
		{"App.Example.com.", "other.test, app.example.com"},
		{"::1", "[0:0:0:0:0:0:0:1]"},
	} {
		is.NoErr(checkCookieHost(c.host, c.list))
	}
	for _, c := range []struct{ host, list string }{
		{"example.com", ""},
		{"localhost.example.com", ""},
		{"127.0.0.1.example.com", ""},
		{"127.1", ""},
		{"0.0.0.0", ""},
		{"localhost", "app.example.com"},
		{"evilapp.example.com", "app.example.com"},
		{"app.example.com.evil.test", "app.example.com"},
		{"example.com", "app.example.com"},
		{"ban\u212a.test", "bank.test"},
	} {
		is.HasErr(checkCookieHost(c.host, c.list))
	}
	err := checkCookieHost("app.test", "app.test:3000")
	is.HasErr(err)
	is.Eq(err.Error(), `BROWSE_COOKIE_HOSTS: "app.test:3000": want a host name with no scheme, port, or path`)
}

// TestCookieHostRefused runs everywhere: run refuses the host before it
// starts the browser, so the server gets no request, and the error
// holds no cookie value.
func TestCookieHostRefused(t *testing.T) {
	is := is.New(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()
	t.Setenv("BROWSE_COOKIE", "session=s3cret")
	t.Setenv("BROWSE_COOKIE_HOSTS", "app.test")

	err := run([]string{srv.URL + "/"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), `BROWSE_COOKIE is not for host "127.0.0.1"`))
	is.True(!strings.Contains(err.Error(), "s3cret"))
	is.Eq(hits.Load(), int32(0))
}

// fakeChrome is a Chrome that answers each call with its id and the
// result that reply gives. It keeps each call in got.
type fakeChrome struct {
	w     *io.PipeWriter
	reply func(method string) string
	mu    sync.Mutex
	got   []message
}

func (f *fakeChrome) Write(b []byte) (int, error) {
	var m message
	if err := json.Unmarshal(bytes.TrimSuffix(b, []byte{0}), &m, lenient); err != nil {
		return 0, err
	}
	f.mu.Lock()
	f.got = append(f.got, m)
	f.mu.Unlock()
	go fmt.Fprintf(f.w, "{\"id\":%d,%s}\x00", m.ID, f.reply(m.Method))
	return len(b), nil
}

func (f *fakeChrome) Close() error { return f.w.Close() }

func newFakeChrome(t *testing.T, reply func(method string) string) (*chrome, *fakeChrome) {
	r, w := io.Pipe()
	f := &fakeChrome{w: w, reply: reply}
	exited := make(chan struct{})
	close(exited)
	c := &chrome{
		w:       f,
		r:       bufio.NewReader(r),
		stderr:  &stderrTail{},
		exited:  exited,
		pending: map[int]chan incoming{},
		closed:  make(chan struct{}),
	}
	go c.read()
	t.Cleanup(func() { w.Close() })
	return c, f
}

// TestSetCookies runs everywhere. Each cookie is HttpOnly and
// SameSite=Strict, Secure for https only, and scoped by the URL that Go
// parsed. A refusal by Chrome is an error.
func TestSetCookies(t *testing.T) {
	is := is.New(t)

	for _, tc := range []struct {
		raw, url string
		secure   bool
	}{
		{"http://localhost:3000/a/b?q=1", "http://localhost:3000/a/b", false},
		{"HTTPS://user@app.test/", "https://app.test/", true},
	} {
		c, f := newFakeChrome(t, func(string) string { return `"result":{"success":true}` })
		u, err := checkURL(tc.raw)
		is.NoErr(err)
		p := &page{c: c}
		is.NoErr(p.setCookies(t.Context(), u, []cookie{{Name: "session", Value: "abc"}}))
		params := f.got[0].Params.(map[string]any)
		is.Eq(params["url"], any(tc.url))
		is.Eq(params["secure"], any(tc.secure))
		is.Eq(params["httpOnly"], any(true))
		is.Eq(params["sameSite"], any("Strict"))
	}

	c, _ := newFakeChrome(t, func(string) string { return `"result":{"success":false}` })
	u, err := checkURL("http://localhost/")
	is.NoErr(err)
	err = (&page{c: c}).setCookies(t.Context(), u, []cookie{{Name: "session"}})
	is.HasErr(err)
	is.Eq(err.Error(), "chrome refused cookie session for http://localhost/")
}

// TestDenyDownloads runs everywhere. open denies downloads for the
// whole browser before the first navigation, and fails if Chrome
// refuses.
func TestDenyDownloads(t *testing.T) {
	is := is.New(t)

	c, f := newFakeChrome(t, func(method string) string {
		switch method {
		case "Target.attachToTarget":
			return `"result":{"sessionId":"S"}`
		case "Page.navigate":
			// The reply, then the load event as a second message.
			return `"result":{}}` + "\x00" + `{"method":"Page.loadEventFired","sessionId":"S"`
		}
		return `"result":{}`
	})
	p, err := open(t.Context(), c, viewport{Width: 1, Height: 1, Scale: 1})
	is.NoErr(err)
	is.NoErr(p.navigate(t.Context(), "http://localhost/"))
	deny := f.got[0]
	is.Eq(deny.Method, "Browser.setDownloadBehavior")
	is.Eq(deny.SessionID, "")
	is.Eq(deny.Params.(map[string]any)["behavior"], any("deny"))
	is.Eq(f.got[len(f.got)-1].Method, "Page.navigate")

	c, f = newFakeChrome(t, func(string) string { return `"error":{"message":"no"}` })
	_, err = open(t.Context(), c, viewport{})
	is.HasErr(err)
	is.Eq(err.Error(), "Browser.setDownloadBehavior: no")
	is.Eq(len(f.got), 1)
}

// TestCookieScope drives the real browser with two host names that are
// not loopback names to Chrome. A wrapper script maps *.test to this
// machine and accepts the certificate of the local TLS server.
func TestCookieScope(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping the browser run")
	}
	is := is.New(t)

	shell, err := chromePath(t.Context(), "")
	is.NoErr(err)
	wrapper := filepath.Join(t.TempDir(), "chrome")
	script := "#!/bin/sh\nexec '" + shell + "' --host-resolver-rules='MAP *.test 127.0.0.1' --ignore-certificate-errors \"$@\"\n"
	is.NoErr(os.WriteFile(wrapper, []byte(script), 0o755))

	var mu sync.Mutex
	seen := map[string]bool{} // "METHOD host/path" to "had the cookie"
	var port, tlsPort string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		_, cerr := r.Cookie("session")
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		mu.Lock()
		seen[r.Method+" "+scheme+"://"+host+r.URL.Path] = cerr == nil
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/downgrade":
			http.Redirect(w, r, "http://app.test:"+port+"/done", http.StatusFound)
		case "/leave":
			fmt.Fprintf(w, `<script>location = "http://other.test:%s/form"</script>`, port)
		case "/form":
			fmt.Fprintf(w, `<form method="post" action="http://app.test:%s/done"></form><script>document.forms[0].submit()</script>`, port)
		default:
			fmt.Fprint(w, `<div id="done">done</div>`)
		}
	})
	plain := httptest.NewServer(handler)
	defer plain.Close()
	secure := httptest.NewTLSServer(handler)
	defer secure.Close()
	_, port, err = net.SplitHostPort(plain.Listener.Addr().String())
	is.NoErr(err)
	_, tlsPort, err = net.SplitHostPort(secure.Listener.Addr().String())
	is.NoErr(err)

	t.Setenv("BROWSE_COOKIE", "session=abc123")
	t.Setenv("BROWSE_COOKIE_HOSTS", "app.test")
	out := filepath.Join(t.TempDir(), "x.png")
	for _, entry := range []string{
		"https://app.test:" + tlsPort + "/downgrade",
		"http://app.test:" + port + "/leave",
	} {
		err = run([]string{"-chrome", wrapper, "-out", out, entry, "sleep=1s", "wait=#done"})
		is.NoErr(err)
	}

	mu.Lock()
	defer mu.Unlock()
	for request, want := range map[string]bool{
		"GET https://app.test/downgrade": true,
		"GET http://app.test/done":       false,
		"GET http://app.test/leave":      true,
		"GET http://other.test/form":     false,
		"POST http://app.test/done":      false,
	} {
		got, ok := seen[request]
		t.Log(request, ok, got)
		is.True(ok)
		is.Eq(got, want)
	}
}

// TestHeaderGone runs everywhere: run refuses BROWSE_HEADER before it
// starts the browser. Chrome sent that header to every host the page
// contacted, so a user who still sets it learns why the login stops.
func TestHeaderGone(t *testing.T) {
	is := is.New(t)

	t.Setenv("BROWSE_HEADER", "Authorization: Bearer abc123")
	err := run([]string{"-video", "run.mp4", "http://localhost/"})
	is.HasErr(err)
	is.Eq(err.Error(), "BROWSE_HEADER is gone: Chrome sent it to every host the page contacted; use BROWSE_COOKIE, which goes to the URL's host only")
}

// TestCheckURL runs everywhere. Only http and https pass. A file URL
// with a host would load a local file into the PNG, and a chrome URL
// can crash or hang the browser.
func TestCheckURL(t *testing.T) {
	is := is.New(t)

	for _, ok := range []string{"http://localhost/", "HTTPS://example.com/", "http://127.0.0.1:3000/a?b=c"} {
		_, err := checkURL(ok)
		is.NoErr(err)
	}
	for _, bad := range []string{
		"file://localhost/etc/passwd",
		"chrome://version",
		"javascript://x/alert(1)",
		"view-source:http://localhost/",
		"/relative",
		"http:///nohost",
	} {
		_, err := checkURL(bad)
		is.HasErr(err)
		is.Eq(err.Error(), "url "+strconv.Quote(bad)+": want an absolute http or https URL")
	}
}

// TestPageText runs everywhere. A string from the page goes into an
// error with its control characters escaped and its length bounded,
// so it cannot move the cursor or start a new line on stderr.
func TestPageText(t *testing.T) {
	is := is.New(t)

	is.Eq(pageText("input"), "input")
	is.Eq(pageText("Café menu"), "Café menu")
	is.Eq(pageText("\x1b[31mred\nbrowse: forged\u009b"), `\x1b[31mred\nbrowse: forged\u009b`)

	long := pageText(strings.Repeat("é", 300))
	is.True(strings.HasSuffix(long, "..."))
	is.True(len(long) <= 203)
	is.True(utf8.ValidString(long))
}

// rawControl reports whether s holds a byte or rune that a terminal
// acts on: C0, DEL, C1, or a bidi override.
func rawControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == '\u202e'
	})
}

// TestDiagnostic runs everywhere. main prints each error through
// diagnostic, so whatever text an error holds, the line on stderr has
// no raw control and stays under the bound.
func TestDiagnostic(t *testing.T) {
	is := is.New(t)

	is.Eq(diagnostic(errors.New(`click=#x: no element matches "#x"`)), `click=#x: no element matches "#x"`)
	is.Eq(diagnostic(errors.New("Café")), "Café")
	// pageText output keeps its backslashes, so it is not escaped twice.
	is.Eq(diagnostic(errors.New(pageText("\x1b[2J"))), `\x1b[2J`)
	is.Eq(diagnostic(errors.New("a\x1b[2J\r\n\tb\x7f\u009b\u202e\xff")), `a\x1b[2J\r\n\tb\x7f\u009b\u202e\xff`)

	for _, long := range []string{
		strings.Repeat("\x1b[31mred\rbrowse: forged ", 1<<14),
		strings.Repeat("é", 1<<20),
	} {
		got := diagnostic(fmt.Errorf("select=#s:x: %w", errors.New(long)))
		is.True(!rawControl(got))
		is.True(utf8.ValidString(got))
		is.True(len(got) <= maxDiagnostic+len("... (99999999 more bytes)"))
		is.True(strings.Contains(got, "more bytes)"))
	}
}

// TestDownloadDiagnostic runs everywhere. A network peer on the path
// of the shell download chooses the text of the error: here, a status
// line with controls and 100 KB of text. The error goes through
// download, the wrap in ensureShell, and diagnostic, as on a first run.
func TestDownloadDiagnostic(t *testing.T) {
	is := is.New(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	is.NoErr(err)
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = bufio.NewReader(c).ReadString('\n')
		status := "HTTP/1.1 503 \x1b[2J\x1b[Hbrowse: forged \u202e" + strings.Repeat("A", 100_000)
		_, _ = c.Write([]byte(status + "\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
	}()

	url := "http://" + ln.Addr().String() + "/shell.zip"
	err = download(t.Context(), url, filepath.Join(t.TempDir(), "shell.zip"))
	is.HasErr(err)
	t.Logf("raw error holds a control: %v, %d bytes", rawControl(err.Error()), len(err.Error()))
	got := diagnostic(fmt.Errorf("download %s: %w", url, err))
	is.True(!rawControl(got))
	is.True(len(got) <= maxDiagnostic+len("... (99999999 more bytes)"))
}

// TestOptionList runs everywhere. The error of a select= action that
// matches no option names at most maxOptionHints options, escapes
// each one, and counts the rest.
func TestOptionList(t *testing.T) {
	is := is.New(t)

	is.Eq(optionList([]optionHint{{"", "None"}, {"a", "Alpha"}}, 2), `"" (None), "a" (Alpha)`)
	is.Eq(optionList([]optionHint{{"a", "Alpha"}}, 40), `"a" (Alpha), and 39 more`)
	is.Eq(optionList([]optionHint{{"\x1b\"", "\x1b[31mred\nforged"}}, 1), `"\x1b\"" (\x1b[31mred\nforged)`)

	// A script that sends more than it should still meets the cut.
	hostile := make([]optionHint, 4096)
	for i := range hostile {
		hostile[i] = optionHint{strings.Repeat("\x1b", 1<<16), strings.Repeat("v", 1<<16)}
	}
	got := optionList(hostile, len(hostile))
	is.True(!rawControl(got))
	is.True(strings.HasSuffix(got, "and 4088 more"))
	// Each hint is at most 200 escaped bytes of value (4 bytes each),
	// 200 bytes of label, two "..." marks, and its punctuation.
	is.True(len(got) <= maxOptionHints*(4*200+200+6+8)+len("and 4088 more"))
}

// TestScreencastKeep runs everywhere. A page that paints without end
// cannot raise the frames or the bytes a recording holds, and the
// frames it keeps still span the run in order.
func TestScreencastKeep(t *testing.T) {
	is := is.New(t)

	s := &screencast{stride: 1}
	for i := range 10_000 {
		s.keep(frame{PNG: make([]byte, 1000), At: float64(i)})
		is.True(len(s.frames) <= maxFrames)
	}
	is.Eq(s.frames[0].At, 0.0)
	is.True(s.frames[len(s.frames)-1].At > 9000)
	for i := 1; i < len(s.frames); i++ {
		is.True(s.frames[i].At > s.frames[i-1].At)
	}

	s = &screencast{stride: 1}
	for i := range 500 {
		s.keep(frame{PNG: make([]byte, 1<<20), At: float64(i)})
		is.True(s.bytes <= maxFrameBytes)
	}

	// One frame over the byte limit stays: there is nothing to drop.
	s = &screencast{stride: 1}
	s.keep(frame{PNG: make([]byte, maxFrameBytes+1)})
	is.Eq(len(s.frames), 1)
}

// TestWriteGIFDeadline runs everywhere. The encode stops when the run's
// context ends, so -timeout holds after Chrome sent the frames.
func TestWriteGIFDeadline(t *testing.T) {
	is := is.New(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	frames := []frame{{PNG: pagePNG(t, 64, 48), At: 1}}
	err := writeGIF(ctx, io.Discard, frames, 2)
	is.True(errors.Is(err, context.Canceled))
	is.Eq(err.Error(), "encode stopped at frame 1 of 1: context canceled")
}

func TestWriteGIF(t *testing.T) {
	is := is.New(t)

	sized := func(w, h int, c color.Color) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(img, img.Bounds(), &image.Uniform{c}, image.Point{}, draw.Src)
		var buf bytes.Buffer
		is.NoErr(png.Encode(&buf, img))
		return buf.Bytes()
	}
	// Each frame shows until the next one, and the last until end. A
	// gap below 20ms writes the shortest delay a browser honors.
	frames := []frame{
		{PNG: sized(4, 3, color.White), At: 100},
		{PNG: sized(4, 3, color.Black), At: 100.5},
		{PNG: sized(4, 3, color.White), At: 100.505},
	}
	var buf bytes.Buffer
	is.NoErr(writeGIF(t.Context(), &buf, frames, 101.505))
	g, err := gif.DecodeAll(&buf)
	is.NoErr(err)
	is.Eq(g.Delay, []int{50, 2, 100})
	is.Eq(g.Image[0].Bounds().Dx(), 4)
	is.Eq(g.Image[0].Bounds().Dy(), 3)

	// A frame that is not a PNG is an error.
	is.HasErr(writeGIF(t.Context(), &buf, []frame{{PNG: []byte("no"), At: 1}}, 2))

	// A page color that no fixed palette holds keeps its exact value.
	navy := color.RGBA{0x0b, 0x1f, 0x6b, 0xff}
	buf.Reset()
	is.NoErr(writeGIF(t.Context(), &buf, []frame{{PNG: sized(4, 3, navy), At: 1}}, 2))
	g, err = gif.DecodeAll(&buf)
	is.NoErr(err)
	is.Eq(color.RGBAModel.Convert(g.Image[0].At(0, 0)), color.Color(navy))

	// A rare color keeps a slot. 300 greys of 10 pixels each fill more
	// than 256 slots, and 5 red pixels, as in a small avatar, follow.
	img := image.NewRGBA(image.Rect(0, 0, 3005, 1))
	for i := range 3000 {
		v := uint8(i / 10 / 2)
		img.Set(i, 0, color.RGBA{v, v, v + uint8(i/10%2), 0xff})
	}
	red := color.RGBA{0xd0, 0x20, 0x20, 0xff}
	for i := 3000; i < 3005; i++ {
		img.Set(i, 0, red)
	}
	var enc bytes.Buffer
	is.NoErr(png.Encode(&enc, img))
	buf.Reset()
	is.NoErr(writeGIF(t.Context(), &buf, []frame{{PNG: enc.Bytes(), At: 1}}, 2))
	g, err = gif.DecodeAll(&buf)
	is.NoErr(err)
	is.Eq(color.RGBAModel.Convert(g.Image[0].At(3004, 0)), color.Color(red))

	// Frames of other sizes fit the last frame's canvas. A headful
	// Chrome sends 1280 by 813 frames for a 1280 by 900 viewport, and
	// a frame at half the width is one at a lower device scale.
	buf.Reset()
	is.NoErr(writeGIF(t.Context(), &buf, []frame{
		{PNG: sized(8, 5, color.Black), At: 1},
		{PNG: sized(4, 3, color.Black), At: 2},
		{PNG: sized(8, 6, color.Black), At: 3},
	}, 4))
	g, err = gif.DecodeAll(&buf)
	is.NoErr(err)
	is.Eq(g.Config.Width, 8)
	is.Eq(g.Config.Height, 6)
	for _, img := range g.Image {
		is.Eq(img.Bounds(), image.Rect(0, 0, 8, 6))
	}
	// The short frame keeps its aspect and pads the bottom row white.
	r, _, _, _ := g.Image[0].At(4, 5).RGBA()
	is.True(r > 0xf000)
	// The half-width frame scales up to fill the canvas width.
	r, _, _, _ = g.Image[1].At(7, 5).RGBA()
	is.True(r < 0x1000)
}

// TestPixel runs everywhere. The direct read of *image.RGBA and
// *image.NRGBA gives the same color as src.At, alpha included, so a
// GIF frame does not change with the image type that image/png picks.
func TestPixel(t *testing.T) {
	is := is.New(t)

	r := image.Rect(2, 1, 6, 4)
	srcs := []image.Image{image.NewRGBA(r), image.NewNRGBA(r)}
	for _, src := range srcs {
		m := src.(draw.Image)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				m.Set(x, y, color.NRGBA{uint8(x * 40), uint8(y * 60), 0xc8, uint8(0x30 + x*y*20)})
			}
		}
		at := pixel(src)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				cr, cg, cb, _ := src.At(x, y).RGBA()
				is.Eq(at(x, y), color.RGBA{uint8(cr >> 8), uint8(cg >> 8), uint8(cb >> 8), 0xff})
			}
		}
	}
}

// TestVideoPath runs everywhere: run refuses the path before it
// starts the browser.
func TestVideoPath(t *testing.T) {
	is := is.New(t)

	err := run([]string{"-video", "run.mp4", "http://localhost/"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), `-video "run.mp4": want a path that ends in .gif`))
}

// TestChromeExits runs everywhere: a fake Chrome writes the line the
// real shell writes on Ubuntu with no sandbox, then exits. The error
// carries that line, not only EOF.
func TestChromeExits(t *testing.T) {
	is := is.New(t)

	fake := filepath.Join(t.TempDir(), "chrome")
	script := "#!/bin/sh\necho 'starting' >&2\necho '[1:FATAL:zygote_host_impl_linux.cc:129] No usable sandbox!' >&2\necho 'stack trace' >&2\nexit 1\n"
	is.NoErr(os.WriteFile(fake, []byte(script), 0o755))

	err := run([]string{"-chrome", fake, "-out", filepath.Join(t.TempDir(), "x.png"), "http://localhost/"})
	is.HasErr(err)
	t.Log(err)
	is.True(strings.Contains(err.Error(), "chrome said: [1:FATAL:zygote_host_impl_linux.cc:129] No usable sandbox!"))
}

// TestStderrReason runs everywhere. The headless shell writes a page's
// console text to its stderr as an INFO:CONSOLE line, with the page's
// bytes raw. Only a FATAL log header picks a line, and the line comes
// back escaped and cut, so the page cannot shape the error.
func TestStderrReason(t *testing.T) {
	is := is.New(t)

	var tail stderrTail
	_, _ = tail.Write([]byte("[1:FATAL:zygote_host_impl_linux.cc:129] No usable sandbox!\n" +
		"[1109/204100.454268:INFO:CONSOLE:1] \"FATAL \x1b[31mred\rbrowse: forged\", source: http://x/ (1)\n"))
	is.Eq(tail.reason(), "[1:FATAL:zygote_host_impl_linux.cc:129] No usable sandbox!")

	// With no FATAL header, the last line is the reason, escaped.
	var page stderrTail
	_, _ = page.Write([]byte("[1109/204100.454268:INFO:CONSOLE:1] \"FATAL \x1b[31mred\rbrowse: forged" + strings.Repeat("x", 300) + "\"\n"))
	got := page.reason()
	is.True(!strings.ContainsAny(got, "\x1b\r\n"))
	is.True(strings.Contains(got, `\x1b[31mred\rbrowse: forged`))
	// pageText cuts the line to 200 bytes before it escapes them.
	is.True(strings.HasSuffix(got, "..."))
	is.True(len(got) < 300)
}

// TestCallAfterDeadline runs everywhere. When the run's deadline kills
// Chrome during Go work, such as a long GIF encode, the next call
// reports the timeout, not Chrome's stderr.
func TestCallAfterDeadline(t *testing.T) {
	is := is.New(t)

	c := &chrome{
		pending: map[int]chan incoming{},
		readErr: errors.New("chrome closed the connection: EOF; chrome said: page text"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	err := c.call(ctx, "", "Page.captureScreenshot", nil, nil)
	is.True(errors.Is(err, context.DeadlineExceeded))
	is.True(!strings.Contains(err.Error(), "chrome said"))
}

// replyPipe is the fd 3 end of a fake Chrome. It keeps each message
// that call writes and answers with reply on the fd 4 end.
type replyPipe struct {
	w     *io.PipeWriter
	reply string
	got   chan string
}

func (p *replyPipe) Write(b []byte) (int, error) {
	p.got <- string(b)
	go p.w.Write([]byte(p.reply + "\x00"))
	return len(b), nil
}

func (p *replyPipe) Close() error { return p.w.Close() }

// TestCallInvalidUTF8 runs everywhere. A page string can hold a lone
// UTF-16 surrogate, and a selector from the command line can hold
// invalid UTF-8. call sends and receives both with U+FFFD in place,
// as encoding/json v1 did, and does not wait for a reply it dropped.
func TestCallInvalidUTF8(t *testing.T) {
	is := is.New(t)

	r, w := io.Pipe()
	pipe := &replyPipe{w: w, reply: `{"id":1,"result":{"value":"a\ud800b"}}`, got: make(chan string, 1)}
	exited := make(chan struct{})
	close(exited)
	c := &chrome{
		w:       pipe,
		r:       bufio.NewReader(r),
		stderr:  &stderrTail{},
		exited:  exited,
		pending: map[int]chan incoming{},
		closed:  make(chan struct{}),
	}
	go c.read()
	defer w.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var res struct {
		Value string `json:"value"`
	}
	is.NoErr(c.call(ctx, "", "Runtime.evaluate", map[string]any{"expression": "a\xffb"}, &res))
	is.Eq(res.Value, "a\uFFFDb")
	is.Eq(<-pipe.got, `{"id":1,"method":"Runtime.evaluate","params":{"expression":"a`+"\uFFFD"+`b"}}`+"\x00")
}

// countingReader counts the bytes read from r.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestReadMessageLimit runs everywhere. A DevTools message past the
// limit ends the run with a fixed error that names the limit and holds
// no page text, and readMessage stops without buffering the rest.
func TestReadMessageLimit(t *testing.T) {
	is := is.New(t)

	// A message at the exact limit succeeds.
	exact := strings.Repeat("a", 1024) + "\x00"
	got, err := readMessage(bufio.NewReaderSize(strings.NewReader(exact), 64), 1024)
	is.NoErr(err)
	is.Eq(len(got), 1024)

	// A message past the limit fails without reading the rest.
	big := strings.Repeat("a", 1<<20) + "\x00"
	cr := &countingReader{r: strings.NewReader(big)}
	_, err = readMessage(bufio.NewReaderSize(cr, 64), 1024)
	is.True(errors.Is(err, errMessageTooLarge))
	is.True(cr.n <= 1024+64)

	// Through chrome.read and chrome.call, the error names the limit
	// and holds neither page text nor Chrome's stderr.
	pr, pw := io.Pipe()
	cr = &countingReader{r: pr}
	pipe := &replyPipe{
		w:     pw,
		reply: `{"id":1,"result":{"value":"` + strings.Repeat("a", 1<<20) + `"}}`,
		got:   make(chan string, 1),
	}
	tail := &stderrTail{}
	_, _ = tail.Write([]byte("page console text\n"))
	exited := make(chan struct{})
	close(exited)
	c := &chrome{
		w:          pipe,
		r:          bufio.NewReaderSize(cr, 64),
		maxMessage: 1024,
		stderr:     tail,
		exited:     exited,
		pending:    map[int]chan incoming{},
		closed:     make(chan struct{}),
	}
	go c.read()
	defer pr.Close()
	defer pw.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = c.call(ctx, "", "Runtime.evaluate", nil, nil)
	<-c.closed
	is.HasErr(err)
	is.Eq(err.Error(), "Runtime.evaluate: chrome message exceeds 1024 bytes")
	is.True(!strings.Contains(err.Error(), "chrome said"))
	is.True(!strings.Contains(err.Error(), "aaaa"))
	is.True(cr.n <= 1024+64)
}

// TestEvalLimit runs everywhere. A Runtime.evaluate reply larger than
// maxEvalBytes stops before any typed decode with a fixed error that
// holds no page text.
func TestEvalLimit(t *testing.T) {
	is := is.New(t)

	big := jsontext.Value(`{"result":{"value":"` + strings.Repeat("a", maxEvalBytes) + `"}}`)
	var out string
	err := decodeEval(big, &out)
	is.HasErr(err)
	is.Eq(err.Error(), fmt.Sprintf("javascript result exceeds %d bytes", maxEvalBytes))
	is.True(!strings.Contains(err.Error(), "aaaa"))

	// Through chrome.call and page.eval, the large reply stops before
	// decoding into the caller's struct.
	pr, pw := io.Pipe()
	pipe := &replyPipe{
		w:     pw,
		reply: `{"id":1,"result":{"result":{"value":{"options":[` + strings.Repeat("{},", maxEvalBytes/3) + `{}]}}}}`,
		got:   make(chan string, 1),
	}
	exited := make(chan struct{})
	close(exited)
	c := &chrome{
		w:       pipe,
		r:       bufio.NewReader(pr),
		stderr:  &stderrTail{},
		exited:  exited,
		pending: map[int]chan incoming{},
		closed:  make(chan struct{}),
	}
	go c.read()
	defer pr.Close()
	defer pw.Close()

	p := &page{c: c}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var res struct {
		Options optionHints `json:"options"`
	}
	err = p.eval(ctx, "1", &res)
	is.HasErr(err)
	is.Eq(err.Error(), fmt.Sprintf("javascript result exceeds %d bytes", maxEvalBytes))
	is.Eq(len(res.Options), 0)
}

// TestReadEvalManyMembers runs everywhere. A hostile Runtime.evaluate
// reply with hundreds of thousands of distinct JSON object member names
// must not amplify heap allocation in chrome.read before decodeEval
// enforces maxEvalBytes.
func TestReadEvalManyMembers(t *testing.T) {
	const members = 400_000
	buildFlat := func() []byte {
		var b bytes.Buffer
		b.Grow(members*10 + 64)
		b.WriteString(`{"id":1,"result":{"result":{"value":{`)
		for i := range members {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"k`)
			b.WriteString(strconv.Itoa(i))
			b.WriteString(`":0`)
		}
		b.WriteString("}}}}\x00")
		return b.Bytes()
	}
	buildNested := func() []byte {
		const groups = 400
		const perGroup = members / groups
		var b bytes.Buffer
		b.Grow(members*10 + groups*16 + 64)
		b.WriteString(`{"id":1,"result":{"result":{"value":{`)
		for g := range groups {
			if g > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"g`)
			b.WriteString(strconv.Itoa(g))
			b.WriteString(`":{`)
			for i := range perGroup {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`"k`)
				b.WriteString(strconv.Itoa(i))
				b.WriteString(`":0`)
			}
			b.WriteByte('}')
		}
		b.WriteString("}}}}\x00")
		return b.Bytes()
	}

	for _, tc := range []struct {
		name  string
		build func() []byte
	}{
		{"flat", buildFlat},
		{"nested", buildNested},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			payload := tc.build()

			pr, pw := io.Pipe()
			exited := make(chan struct{})
			close(exited)
			c := &chrome{
				w:       &bytesReplyPipe{w: pw, reply: payload},
				r:       bufio.NewReaderSize(pr, 1<<20),
				stderr:  &stderrTail{},
				exited:  exited,
				pending: map[int]chan incoming{},
				closed:  make(chan struct{}),
			}
			go c.read()
			defer pr.Close()
			defer pw.Close()

			p := &page{c: c}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			var out any
			err := p.eval(ctx, "1", &out)
			runtime.ReadMemStats(&after)

			is.HasErr(err)
			is.Eq(err.Error(), fmt.Sprintf("javascript result exceeds %d bytes", maxEvalBytes))

			alloc := after.TotalAlloc - before.TotalAlloc
			t.Logf("%s: payload=%d bytes, TotalAlloc=%d bytes (%.2fx)", tc.name, len(payload), alloc, float64(alloc)/float64(len(payload)))
			// readMessage slice growth and jsontext.Value copy stay
			// within ~4x of payload; duplicate-name tracking was 16x-21x.
			is.True(alloc < uint64(len(payload))*5)
		})
	}
}

type bytesReplyPipe struct {
	w     *io.PipeWriter
	reply []byte
}

func (p *bytesReplyPipe) Write(b []byte) (int, error) {
	go func() {
		_, _ = p.w.Write(p.reply)
	}()
	return len(b), nil
}

func (p *bytesReplyPipe) Close() error { return p.w.Close() }

// TestOptionHintsLimit runs everywhere. Decoding an options array keeps
// at most maxOptionHints elements and skips the rest, so an array of
// one million empty objects allocates constant heap instead of growing
// a slice for every element.
func TestOptionHintsLimit(t *testing.T) {
	is := is.New(t)

	var got optionHints
	is.NoErr(json.Unmarshal([]byte(`null`), &got, lenient))
	is.Eq(len(got), 0)

	is.NoErr(json.Unmarshal([]byte(`[{"value":"a","label":"Alpha"},{"value":"b","label":"Beta"}]`), &got, lenient))
	is.Eq(got, optionHints{{Value: "a", Label: "Alpha"}, {Value: "b", Label: "Beta"}})

	is.HasErr(json.Unmarshal([]byte(`{}`), &got, lenient))

	// Build a JSON array of 1,000,000 empty objects (~3 MB). Unbounded
	// []optionHint decoding would allocate over 32 MB of slice storage.
	const count = 1_000_000
	var buf bytes.Buffer
	buf.Grow(count*3 + 2)
	buf.WriteByte('[')
	for i := range count {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString("{}")
	}
	buf.WriteByte(']')
	input := buf.Bytes()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var hints optionHints
	is.NoErr(json.Unmarshal(input, &hints, lenient))
	runtime.ReadMemStats(&after)
	is.Eq(len(hints), maxOptionHints)
	// Skipping the extra elements allocates far less than the input
	// size, instead of amplifying it by ~11x.
	is.True(after.TotalAlloc-before.TotalAlloc < uint64(len(input)))
}

func TestSlug(t *testing.T) {
	is := is.New(t)

	for in, want := range map[string]string{
		"http://x/":                        "index",
		"http://x":                         "index",
		"http://x/help":                    "help",
		"http://x/companies/1234?tab=docs": "companies-1234",
		"http://x/Admin/Users/":            "admin-users",
		"http://x/a__b//c":                 "a-b-c",
	} {
		u, err := url.Parse(in)
		is.NoErr(err)
		is.Eq(slug(u), want)
	}
}

// TestBrowse drives the real browser against a local server. It skips
// under -short, which is how CI runs it: a runner would download the
// shell on every cold cache and may lack its shared libraries. The
// server records the cookie it received, the page has a button that
// reveals a box, and the test asserts on the record and on the PNG
// dimensions.
func TestBrowse(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping the browser run")
	}
	is := is.New(t)

	var mu sync.Mutex
	var gotCookie, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if c, err := r.Cookie("session"); err == nil {
			gotCookie = c.Value
		}
		gotUA = r.UserAgent()
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/many":
			// 4096 options with long labels, and one value of 1 MB.
			fmt.Fprint(w, `<!doctype html><select id="pick">`)
			fmt.Fprintf(w, `<option value="%s">big</option>`, strings.Repeat("v", 1<<20))
			for i := range 4096 {
				fmt.Fprintf(w, `<option value="value%d">&#27;[2J%s</option>`, i, strings.Repeat("é", 200))
			}
			fmt.Fprint(w, `</select>`)
			return
		case "/noise":
			// A canvas that repaints the whole viewport with noise on
			// each animation frame, so each frame compresses badly.
			_, _ = w.Write([]byte(`<!doctype html>
<body style="margin:0"><canvas id="c"></canvas><script>
const c = document.getElementById("c"), g = c.getContext("2d");
c.width = innerWidth; c.height = innerHeight;
const img = g.createImageData(c.width, c.height);
(function paint() {
  for (let i = 0; i < img.data.length; i++) img.data[i] = Math.random() * 256;
  g.putImageData(img, 0, 0);
  requestAnimationFrame(paint);
})();
</script>`))
			return
		case "/bigtag":
			// A page that replaces document.querySelector and returns a
			// multi-megabyte tagName.
			_, _ = w.Write([]byte(`<!doctype html><script>document.querySelector = () => ({ tagName: "A".repeat(4 << 20) });</script>`))
			return
		case "/attachment":
			w.Header().Set("Content-Disposition", `attachment; filename="page-chosen.txt"`)
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "harmless")
			return
		case "/bigoptions":
			// A page that intercepts the options array via
			// Array.prototype and fills it with 50,000 empty objects.
			_, _ = w.Write([]byte(`<!doctype html><select id="pick"><option value="a">A</option></select><script>
Object.defineProperty(Array.prototype, 0, {
  set(v) {
    Object.defineProperty(this, 0, {value: v, writable: true, enumerable: true, configurable: true});
    for (let i = 1; i < 50000; i++) this[i] = {};
  },
  configurable: true
});
</script>`))
			return
		case "/tall":
			// A tall, incompressible canvas past maxFullHeight CSS pixels.
			_, _ = w.Write([]byte(`<!doctype html>
<body style="margin:0"><canvas id="c" width="320" height="20000"></canvas><script>
const c = document.getElementById("c"), g = c.getContext("2d");
const img = g.createImageData(c.width, c.height), d = img.data;
let x = 1;
for (let i = 0; i < d.length; i += 4) {
  x = (Math.imul(x, 1664525) + 1013904223) >>> 0;
  d[i] = x & 255; d[i+1] = (x >>> 8) & 255; d[i+2] = (x >>> 16) & 255; d[i+3] = 255;
}
g.putImageData(img, 0, 0);
</script>`))
			return
		}
		if r.URL.Path == "/hostile" {
			// A page that writes terminal control sequences and a forged
			// browse: line into the two errors it can shape.
			_, _ = w.Write([]byte(`<!doctype html>
<select id="evil"><option value="x" label="&#27;[31mred&#10;browse: forged">x</option></select>
<button id="b">b</button>
<script>Element.prototype.scrollIntoView = () => { throw new Error("\x1b[2J\nbrowse: forged") }</script>`))
			return
		}
		_, _ = w.Write([]byte(`<!doctype html>
<title>browse test</title>
<style>#box { display: none; width: 100px; height: 100px; background: #0079ff }</style>
<button id="reveal" onclick="document.getElementById('box').style.display='block'">Reveal</button>
<div id="box"></div>
<input id="q">
<select id="pick" onchange="document.getElementById('picked').style.display = this.value === 'b' ? 'block' : 'none'">
<option value="">None</option><option value="a">Alpha</option><option value="b">Beta</option>
</select>
<div id="picked" style="display:none;width:10px;height:10px"></div>
<div id="touch" style="display:none;width:10px;height:10px"></div>
<div id="httponly" style="display:none;width:10px;height:10px"></div>
<script>
if (navigator.maxTouchPoints > 0) document.getElementById('touch').style.display='block';
if (document.cookie === '') document.getElementById('httponly').style.display='block';
</script>`))
	}))
	defer srv.Close()

	// -video ends on the result of the last action, with no sleep after
	// it. The click turns the page red. A GIF that stops before Chrome
	// paints the click shows white, or has no frame at all.
	paint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html>
<body style="margin:0;background:#fff">
<button id="paint" onclick="document.body.style.background='#f00'">Paint</button>`))
	}))
	defer paint.Close()
	for i := range 4 {
		video := filepath.Join(t.TempDir(), "paint.gif")
		err := run([]string{"-width", "320", "-height", "240", "-out", filepath.Join(t.TempDir(), "x.png"), "-video", video, paint.URL + "/", "click=#paint"})
		is.NoErr(err)
		f, err := os.Open(video)
		is.NoErr(err)
		g, err := gif.DecodeAll(f)
		f.Close()
		is.NoErr(err)
		last := g.Image[len(g.Image)-1]
		r, gr, b, _ := last.At(300, 220).RGBA()
		t.Logf("run %d: %d frames, last frame corner %x %x %x", i, len(g.Image), r>>8, gr>>8, b>>8)
		is.True(r > 0xc000 && gr < 0x4000 && b < 0x4000)
	}

	dir := t.TempDir()
	out := filepath.Join(dir, "shot.png")
	video := filepath.Join(dir, "run.gif")
	t.Setenv("BROWSE_COOKIE", "session=abc123")

	err := run([]string{
		"-width", "640", "-height", "480", "-out", out, "-steps", "-video", video,
		srv.URL + "/page",
		"click=#reveal", "wait=#box", "type=#q:hello", "sleep=50ms",
	})
	is.NoErr(err)

	// -steps: one PNG after each action, named for its place and name.
	for _, name := range []string{"shot-1-click.png", "shot-2-wait.png", "shot-3-type.png", "shot-4-sleep.png"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		is.NoErr(err)
		_, err = png.Decode(bytes.NewReader(data))
		is.NoErr(err)
	}

	// -video: a GIF at the viewport size with at least one frame.
	f, err := os.Open(video)
	is.NoErr(err)
	g, err := gif.DecodeAll(f)
	f.Close()
	is.NoErr(err)
	is.True(len(g.Image) > 0)
	is.Eq(g.Config.Width, 640)
	is.Eq(g.Config.Height, 480)

	mu.Lock()
	is.Eq(gotCookie, "abc123")
	mu.Unlock()

	data, err := os.ReadFile(out)
	is.NoErr(err)
	img, err := png.Decode(bytes.NewReader(data))
	is.NoErr(err)
	is.Eq(img.Bounds().Dx(), 640)
	is.Eq(img.Bounds().Dy(), 480)
	mu.Lock()
	is.True(!strings.Contains(gotUA, "iPhone"))
	mu.Unlock()

	// The server receives BROWSE_COOKIE, and page scripts cannot read it
	// through document.cookie: #httponly shows only when document.cookie
	// is empty.
	err = run([]string{"-out", out, "-wait", "200ms", srv.URL + "/page", "wait=#httponly"})
	is.NoErr(err)

	// -phone: two device pixels per CSS pixel, a phone user agent on the
	// request, and a touch screen the page can see. wait=#touch is the
	// assertion on touch: the box shows only when maxTouchPoints > 0.
	err = run([]string{"-phone", "-out", out, srv.URL + "/page", "wait=#touch"})
	is.NoErr(err)
	mu.Lock()
	is.True(strings.Contains(gotUA, "iPhone"))
	mu.Unlock()
	data, err = os.ReadFile(out)
	is.NoErr(err)
	img, err = png.Decode(bytes.NewReader(data))
	is.NoErr(err)
	is.Eq(img.Bounds().Dx(), 780)
	is.Eq(img.Bounds().Dy(), 1688)

	// The action that fails names itself and the selector.
	err = run([]string{"-out", out, srv.URL + "/page", "click=#missing"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), `click=#missing: no element matches "#missing"`))

	// select picks an option by its value or its label, and fires
	// change: #picked shows only when the page's handler sees "b".
	err = run([]string{"-out", out, "-wait", "200ms", srv.URL + "/page", "select=#pick:b", "wait=#picked"})
	is.NoErr(err)
	err = run([]string{"-out", out, "-wait", "200ms", srv.URL + "/page", "select=#pick:Beta", "wait=#picked"})
	is.NoErr(err)

	// An option that is not there names the options that are.
	err = run([]string{"-out", out, srv.URL + "/page", "select=#pick:c"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), `select=#pick:c: no option "c" in "#pick"; want a value or label of: "" (None), "a" (Alpha), "b" (Beta)`))

	// A URL that is a download is an error in browse's own words.
	err = run([]string{"-out", out, srv.URL + "/attachment"})
	is.HasErr(err)
	is.Eq(err.Error(), "navigate "+srv.URL+"/attachment: the URL is a download, and browse saves no download")

	// A match that is not a select says so.
	err = run([]string{"-out", out, srv.URL + "/page", "select=#q:a"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), `select=#q:a: "#q" is <input>, not <select>`))

	// A hostile page's text reaches the error escaped: no raw ESC and
	// no raw newline, so it stays on the one line browse writes.
	for _, a := range []string{"select=#evil:y", "click=#b"} {
		err = run([]string{"-out", out, srv.URL + "/hostile", a})
		is.HasErr(err)
		t.Log(err)
		is.True(!strings.ContainsAny(err.Error(), "\x1b\n"))
		is.True(strings.Contains(err.Error(), `\x1b[`))
	}

	// A select with thousands of long options gives a short error that
	// counts the rest, and an option past the hints is still picked.
	err = run([]string{"-out", out, srv.URL + "/many", "select=#pick:missing"})
	is.HasErr(err)
	is.True(len(err.Error()) < 16<<10)
	is.True(strings.Contains(err.Error(), "and 4089 more"))
	is.True(!rawControl(err.Error()))
	is.True(len(diagnostic(err)) <= maxDiagnostic+len("... (99999999 more bytes)"))
	err = run([]string{"-out", out, srv.URL + "/many", "select=#pick:value4095"})
	is.NoErr(err)

	// A page that replaces document.querySelector and returns a
	// multi-megabyte tagName still produces a short error within bounds.
	err = run([]string{"-out", out, srv.URL + "/bigtag", "select=#x:y"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), "not <select>"))
	is.True(len(err.Error()) < 1024)

	// A page that enlarges the select options array via Array.prototype
	// hits maxEvalBytes before decoding and returns a short fixed error.
	err = run([]string{"-out", out, srv.URL + "/bigoptions", "select=#pick:missing"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), fmt.Sprintf("javascript result exceeds %d bytes", maxEvalBytes)))

	// -full clips a very tall, incompressible page to maxFullHeight CSS
	// pixels so the PNG and memory stay under the bound.
	tallOut := filepath.Join(dir, "tall.png")
	err = run([]string{"-width", "320", "-height", "240", "-full", "-out", tallOut, srv.URL + "/tall"})
	is.NoErr(err)
	tallData, err := os.ReadFile(tallOut)
	is.NoErr(err)
	is.True(len(tallData) < maxMessageBytes)
	tallImg, err := png.Decode(bytes.NewReader(tallData))
	is.NoErr(err)
	is.Eq(tallImg.Bounds().Dx(), 320)
	is.Eq(tallImg.Bounds().Dy(), maxFullHeight)

	// A page that repaints without end cannot hold the run past
	// -timeout: the frame limit bounds the recording, and the encode
	// stops at the deadline. The run either writes a GIF within the
	// frame limit or reports the timeout. The encode checks the deadline
	// between frames, and one frame can take seconds on a busy machine.
	// So the limit here only catches a run that does not stop.
	// TestWriteGIFDeadline proves the check itself.
	start := time.Now()
	noise := filepath.Join(dir, "noise.gif")
	err = run([]string{"-timeout", "4s", "-out", out, "-video", noise, srv.URL + "/noise", "sleep=3s"})
	elapsed := time.Since(start)
	t.Logf("noise -video: %v after %s", err, elapsed)
	is.True(elapsed < 30*time.Second)
	if err != nil {
		is.True(errors.Is(err, context.DeadlineExceeded))
	} else {
		f, err := os.Open(noise)
		is.NoErr(err)
		g, err := gif.DecodeAll(f)
		f.Close()
		is.NoErr(err)
		is.True(len(g.Image) <= maxFrames+1)
	}

	// A wait spends its own budget, not the run's, and says how long
	// it waited. #box is in the page but hidden until the click.
	err = run([]string{"-out", out, "-wait", "200ms", srv.URL + "/page", "wait=#box"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), `wait=#box: no element matches "#box" and is visible after 200ms`))

	// A server that is not there is an error before any action, and
	// the message carries Chrome's reason.
	srv.Close()
	err = run([]string{"-out", out, srv.URL + "/page"})
	is.HasErr(err)
	is.True(strings.Contains(err.Error(), "ERR_CONNECTION_REFUSED"))
}

// pagePNG encodes a w by h frame that looks like a screenshot of an
// app page: a white body, a dark header, grey rows of text with
// anti-aliased edges, a border, and a 64 by 64 photo. Each benchmark
// of the -video path gets the same frame, so a result compares to the
// last one.
func pagePNG(tb testing.TB, w, h int) []byte {
	tb.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(0, 0, w, 56), &image.Uniform{color.RGBA{0x0b, 0x1f, 0x6b, 0xff}}, image.Point{}, draw.Src)
	for y := 96; y+12 < h; y += 24 {
		for x := 32; x < w-32; x++ {
			// A glyph is 7 pixels wide with a gap, and its edge pixels
			// take one of four greys, as a text renderer leaves them.
			if x%9 == 8 {
				continue
			}
			for dy := range 12 {
				v := uint8(0x22 + (x*7+dy*13)%4*0x30)
				img.SetRGBA(x, y+dy, color.RGBA{v, v, v, 0xff})
			}
		}
		img.SetRGBA(16, y, color.RGBA{0xdd, 0xdd, 0xdd, 0xff})
	}
	for y := range 64 {
		for x := range 64 {
			img.SetRGBA(w-96+x, 72+y, color.RGBA{uint8(x * 4), uint8(y * 4), uint8(0x80 + x + y), 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}

// BenchmarkWriteGIF encodes five 1280 by 900 frames, about a second of
// a -video run on a desktop viewport.
func BenchmarkWriteGIF(b *testing.B) {
	data := pagePNG(b, 1280, 900)
	frames := make([]frame, 5)
	for i := range frames {
		frames[i] = frame{PNG: data, At: float64(i) / 5}
	}
	b.SetBytes(int64(len(data) * len(frames)))
	b.ReportAllocs()
	for b.Loop() {
		if err := writeGIF(b.Context(), io.Discard, frames, 2); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPaletted maps one decoded 1280 by 900 frame to its palette,
// without the PNG decode and the GIF encode.
func BenchmarkPaletted(b *testing.B) {
	src, err := png.Decode(bytes.NewReader(pagePNG(b, 1280, 900)))
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(1280 * 900 * 4)
	b.ReportAllocs()
	for b.Loop() {
		paletted(src, 1280, 900)
	}
}

// BenchmarkReadScreencast feeds the reader goroutine the messages of a
// -video run: screencast frames that a stream queues, and events that
// no caller asked for.
func BenchmarkReadScreencast(b *testing.B) {
	data := base64.StdEncoding.EncodeToString(pagePNG(b, 1280, 900))
	var in bytes.Buffer
	for i := range 5 {
		fmt.Fprintf(&in, `{"method":"Page.screencastFrame","params":{"data":%q,"metadata":{"timestamp":%d.5,"deviceWidth":1280,"deviceHeight":900},"sessionId":%d},"sessionId":"S1"}`+"\x00", data, i, i+1)
		fmt.Fprintf(&in, `{"method":"Network.dataReceived","params":{"requestId":"%d","timestamp":%d.25,"dataLength":512,"encodedDataLength":0},"sessionId":"S1"}`+"\x00", i, i)
	}
	exited := make(chan struct{})
	close(exited)
	b.SetBytes(int64(in.Len()))
	b.ReportAllocs()
	for b.Loop() {
		s := &subscription{method: "Page.screencastFrame", sessionID: "S1", ready: make(chan struct{}, 1)}
		c := &chrome{
			r:      bufio.NewReader(bytes.NewReader(in.Bytes())),
			stderr: &stderrTail{},
			exited: exited,
			subs:   []*subscription{s},
			closed: make(chan struct{}),
		}
		c.read()
		if len(s.queue) != 5 {
			b.Fatalf("queued %d frames, want 5", len(s.queue))
		}
	}
}

// BenchmarkStderrReason reads a full 4 KB tail of console lines with a
// FATAL line at the start, the most work reason does.
func BenchmarkStderrReason(b *testing.B) {
	var tail stderrTail
	_, _ = tail.Write([]byte("[1:FATAL:zygote_host_impl_linux.cc:129] No usable sandbox!\n"))
	for i := 0; len(tail.b) < 4096; i++ {
		_, _ = fmt.Fprintf(&tail, "[1109/204100.%06d:INFO:CONSOLE:1] \"render row %d\", source: http://localhost:3000/app.js (1)\n", i, i)
	}
	b.ReportAllocs()
	for b.Loop() {
		tail.reason()
	}
}

func BenchmarkPageText(b *testing.B) {
	for _, bc := range []struct{ name, s string }{
		{"label", "Select a rating"},
		{"exception", "TypeError: Cannot read properties of null (reading 'click')\n    at <anonymous>:1:38\n    at async run (app.js:12:3)"},
		{"hostile", strings.Repeat("\x1b[31mred\rbrowse: forged ", 40)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				pageText(bc.s)
			}
		})
	}
}

// BenchmarkParseArgs parses a long command line: the URL, the actions,
// and BROWSE_COOKIE, then names the output file.
func BenchmarkParseArgs(b *testing.B) {
	args := []string{"click=.tab", "wait=#drawer", `type=li\:nth-child(2) input[name=q]:acme corp`, "select=#rating:8", "hover=nav a", "sleep=250ms"}
	cookies := "session=4f1c2a9e8b7d6c5e4f3a2b1c0d9e8f7a; theme=dark; csrf=ab12cd34ef56"
	b.ReportAllocs()
	for b.Loop() {
		u, err := checkURL("http://localhost:3000/companies/1234/Settings?tab=docs")
		if err != nil {
			b.Fatal(err)
		}
		if _, err := parseActions(args); err != nil {
			b.Fatal(err)
		}
		if _, err := parseCookies(cookies); err != nil {
			b.Fatal(err)
		}
		slug(u)
	}
}
