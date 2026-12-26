package main

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// page is one tab, attached as a flat session so every call carries
// its sessionId.
type page struct {
	c         *chrome
	sessionID string
}

// cookie is one cookie the run sets before the first navigation. The
// URL host scopes it, so Chrome sends it to that host and no other.
// The port is not part of the scope. HttpOnly hides it from scripts.
// SameSite=Strict keeps it off a request that another site starts. For
// an https URL it is also Secure, so Chrome does not send it over http
// to a host such as app.example.com. run refuses a host that may not
// receive BROWSE_COOKIE before Chrome starts.
type cookie struct {
	Name  string
	Value string
}

// viewport is the screen the page renders into.
type viewport struct {
	Width  int
	Height int
	// Scale is device pixels per CSS pixel. 1 for a desktop; 2 for a
	// phone, so text in the PNG is as crisp as on the device.
	Scale int
	// Mobile turns on the mobile viewport, a touch screen, and a phone
	// user agent, so a page that branches on any of them takes the
	// phone branch.
	Mobile bool
}

// phoneUserAgent is what a page sees from -phone. An iPhone rather than
// an Android because that is what a mobile-first page here is checked
// against first, and one string is enough to take a UA-sniffed branch.
const phoneUserAgent = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) " +
	"AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1"

// open creates a tab and attaches to it. It denies downloads and sets
// the viewport and nothing else: cookies are the caller's next call.
//
// The headless shell denies downloads by itself, but a full Chrome
// saves them to the Downloads directory of the user. The call is for
// the whole browser, so it also covers a popup that browse does not
// attach to. eventsEnabled lets navigate see that a URL is a download.
func open(ctx context.Context, c *chrome, v viewport) (*page, error) {
	deny := map[string]any{"behavior": "deny", "eventsEnabled": true}
	if err := c.call(ctx, "", "Browser.setDownloadBehavior", deny, nil); err != nil {
		return nil, err
	}
	var t struct {
		TargetID string `json:"targetId"`
	}
	if err := c.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &t); err != nil {
		return nil, err
	}
	var a struct {
		SessionID string `json:"sessionId"`
	}
	params := map[string]any{"targetId": t.TargetID, "flatten": true}
	if err := c.call(ctx, "", "Target.attachToTarget", params, &a); err != nil {
		return nil, err
	}
	p := &page{c: c, sessionID: a.SessionID}
	if err := p.call(ctx, "Page.enable", nil, nil); err != nil {
		return nil, err
	}
	metrics := map[string]any{
		"width":             v.Width,
		"height":            v.Height,
		"deviceScaleFactor": v.Scale,
		"mobile":            v.Mobile,
	}
	if err := p.call(ctx, "Emulation.setDeviceMetricsOverride", metrics, nil); err != nil {
		return nil, err
	}
	if v.Mobile {
		touch := map[string]any{"enabled": true, "maxTouchPoints": 5}
		if err := p.call(ctx, "Emulation.setTouchEmulationEnabled", touch, nil); err != nil {
			return nil, err
		}
		ua := map[string]any{"userAgent": phoneUserAgent, "platform": "iPhone"}
		if err := p.call(ctx, "Emulation.setUserAgentOverride", ua, nil); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *page) call(ctx context.Context, method string, params any, out any) error {
	return p.c.call(ctx, p.sessionID, method, params, out)
}

// setCookies sets each cookie for the host of u. Chrome answers
// success false rather than an error for a cookie it will not store,
// such as one with a control character, so that answer becomes the
// error.
//
// The URL Chrome gets holds only the scheme, host, and path that Go
// parsed. So the cookie goes to the host that run checked, even if
// Chrome reads the argument in another way.
func (p *page) setCookies(ctx context.Context, u *url.URL, cookies []cookie) error {
	scope := &url.URL{Scheme: strings.ToLower(u.Scheme), Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	target := scope.String()
	for _, ck := range cookies {
		var res struct {
			Success bool `json:"success"`
		}
		params := map[string]any{
			"name":     ck.Name,
			"value":    ck.Value,
			"url":      target,
			"httpOnly": true,
			"secure":   scope.Scheme == "https",
			"sameSite": "Strict",
		}
		if err := p.call(ctx, "Network.setCookie", params, &res); err != nil {
			return err
		}
		if !res.Success {
			return fmt.Errorf("chrome refused cookie %s for %s", ck.Name, target)
		}
	}
	return nil
}

// navigate loads url and returns after the load event. A navigation
// Chrome could not start, such as a refused connection, comes back as
// errorText on the reply rather than as an error, so it is checked.
func (p *page) navigate(ctx context.Context, url string) error {
	loaded := p.c.subscribe("Page.loadEventFired", p.sessionID)
	download := p.c.subscribe("Browser.downloadWillBegin", "")
	var res struct {
		ErrorText string `json:"errorText"`
	}
	if err := p.call(ctx, "Page.navigate", map[string]any{"url": url}, &res); err != nil {
		return err
	}
	if res.ErrorText != "" {
		// Chrome aborts a navigation that turns into a download, and
		// its event can come after the reply. The message holds no
		// file name or other text that the page chooses.
		if res.ErrorText == "net::ERR_ABORTED" {
			select {
			case _, ok := <-download:
				if ok {
					return fmt.Errorf("navigate %s: the URL is a download, and browse saves no download", url)
				}
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
		}
		return fmt.Errorf("navigate %s: %s", url, res.ErrorText)
	}
	select {
	case <-loaded:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("navigate %s: no load event: %w", url, ctx.Err())
	}
}

// maxEvalBytes is the largest Runtime.evaluate reply that eval accepts.
// Action scripts return a bool, a point, or a select result with at
// most maxOptionHints options cut to maxHintChars characters, all well
// under 64 KB. Checking this limit before decoding stops a hostile
// page from amplifying a 64 MB DevTools message into a large Go heap
// allocation, while screenshots and screencasts keep maxMessageBytes.
const maxEvalBytes = 64 << 10

// eval runs a JavaScript expression in the page and decodes its value
// into out. A thrown exception is the error.
func (p *page) eval(ctx context.Context, expr string, out any) error {
	params := map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true}
	var raw jsontext.Value
	if err := p.call(ctx, "Runtime.evaluate", params, &raw); err != nil {
		return err
	}
	return decodeEval(raw, out)
}

func decodeEval(raw jsontext.Value, out any) error {
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > maxEvalBytes {
		return fmt.Errorf("javascript result exceeds %d bytes", maxEvalBytes)
	}
	var res struct {
		Result struct {
			Value jsontext.Value `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &res, lenient); err != nil {
		return fmt.Errorf("Runtime.evaluate: decode result: %w", err)
	}
	if ex := res.ExceptionDetails; ex != nil {
		msg := ex.Text
		if ex.Exception != nil && ex.Exception.Description != "" {
			msg = ex.Exception.Description
		}
		return fmt.Errorf("javascript: %s", pageText(msg))
	}
	if out != nil && len(res.Result.Value) > 0 {
		return json.Unmarshal(res.Result.Value, out, lenient)
	}
	return nil
}

// pageText makes a string from the page safe to put in an error. The
// page chooses an exception message, a tag name, and an option label,
// and an error goes to a terminal or to an agent that reads stderr.
// So pageText escapes each control character as Go does, \x1b or \n,
// and cuts the string to 200 bytes. A tag name or a label with no
// control character comes back as it was.
func pageText(s string) string {
	const limit = 200
	cut := ""
	if len(s) > limit {
		i := limit
		for i > 0 && !utf8.RuneStart(s[i]) {
			i--
		}
		s, cut = s[:i], "..."
	}
	q := strconv.Quote(s)
	return q[1:len(q)-1] + cut
}

// point is the center of an element in viewport coordinates.
type point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// center scrolls the first match of selector to the center of the
// viewport and returns its center. No match is an error that names the
// selector. The scroll is the only way a run scrolls, and the README
// says so: scrollIntoView also scrolls a scroll box inside the page,
// so a hover on a row deep in a table shows that table scrolled.
func (p *page) center(ctx context.Context, selector string) (point, error) {
	sel, _ := json.Marshal(selector, lenient)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return null;
		el.scrollIntoView({block: "center", inline: "nearest"});
		const r = el.getBoundingClientRect();
		return {x: r.left + r.width / 2, y: r.top + r.height / 2};
	})()`, sel)
	var pt *point
	if err := p.eval(ctx, expr, &pt); err != nil {
		return point{}, err
	}
	if pt == nil {
		return point{}, fmt.Errorf("no element matches %q", selector)
	}
	return *pt, nil
}

func (p *page) mouse(ctx context.Context, kind string, pt point, button string) error {
	params := map[string]any{"type": kind, "x": pt.X, "y": pt.Y}
	if button != "" {
		params["button"] = button
		params["clickCount"] = 1
	}
	return p.call(ctx, "Input.dispatchMouseEvent", params, nil)
}

// click moves the pointer to the element and presses the left button.
// A real pointer event rather than element.click(), so a handler that
// reads the event's coordinates or listens for mousedown sees what a
// user's click would give it.
func (p *page) click(ctx context.Context, selector string) error {
	pt, err := p.center(ctx, selector)
	if err != nil {
		return err
	}
	if err := p.mouse(ctx, "mouseMoved", pt, ""); err != nil {
		return err
	}
	if err := p.mouse(ctx, "mousePressed", pt, "left"); err != nil {
		return err
	}
	return p.mouse(ctx, "mouseReleased", pt, "left")
}

// hover moves the pointer over the element and leaves it there, so a
// :hover rule or a mouseenter handler is in effect for the screenshot.
func (p *page) hover(ctx context.Context, selector string) error {
	pt, err := p.center(ctx, selector)
	if err != nil {
		return err
	}
	return p.mouse(ctx, "mouseMoved", pt, "")
}

// typeText focuses the element and inserts text as typed input, so
// input and change handlers fire as they do for a keyboard.
func (p *page) typeText(ctx context.Context, selector, text string) error {
	sel, _ := json.Marshal(selector, lenient)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return false;
		el.focus();
		return true;
	})()`, sel)
	var found bool
	if err := p.eval(ctx, expr, &found); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no element matches %q", selector)
	}
	return p.call(ctx, "Input.insertText", map[string]any{"text": text}, nil)
}

// selectOption picks the option of a select element whose value, or
// else whose label, is text, and fires input and change as a user's
// pick does. A click cannot do this: it opens Chrome's native popup,
// which the headless shell does not draw and a page cannot click, and
// typed text does not reach a select.
func (p *page) selectOption(ctx context.Context, selector, text string) error {
	sel, _ := json.Marshal(selector, lenient)
	want, _ := json.Marshal(text, lenient)
	expr := fmt.Sprintf(`(() => {
		const cut = v => {
			const s = "" + v;
			let t = "";
			for (let i = 0; i < s.length && i < %[3]d; i++) t += s[i];
			return t;
		};
		const el = document.querySelector(%[1]s);
		if (!el) return {found: false};
		const tag = cut(el.tagName).toLowerCase();
		if (tag !== "select") return {found: true, tag};
		const opts = el.options, n = opts.length;
		let opt = null;
		for (let i = 0; i < n && !opt; i++) if (opts[i].value === %[2]s) opt = opts[i];
		for (let i = 0; i < n && !opt; i++) if (opts[i].label.trim() === %[2]s) opt = opts[i];
		if (!opt) {
			const options = [];
			for (let i = 0; i < n && i < %[4]d; i++) {
				options[i] = {value: cut(opts[i].value), label: cut(opts[i].label.trim())};
			}
			return {found: true, tag, count: n, options};
		}
		el.focus();
		el.value = opt.value;
		el.dispatchEvent(new Event("input", {bubbles: true}));
		el.dispatchEvent(new Event("change", {bubbles: true}));
		return {found: true, tag, picked: true};
	})()`, sel, want, maxHintChars, maxOptionHints)
	var res struct {
		Found   bool        `json:"found"`
		Tag     string      `json:"tag"`
		Picked  bool        `json:"picked"`
		Count   int         `json:"count"`
		Options optionHints `json:"options"`
	}
	if err := p.eval(ctx, expr, &res); err != nil {
		return err
	}
	switch {
	case !res.Found:
		return fmt.Errorf("no element matches %q", selector)
	case res.Tag != "select":
		return fmt.Errorf("%q is <%s>, not <select>", selector, pageText(res.Tag))
	case !res.Picked:
		return fmt.Errorf("no option %q in %q; want a value or label of: %s", text, selector, optionList(res.Options, res.Count))
	}
	return nil
}

// A select= action that matches no option names the first
// maxOptionHints options, each cut to maxHintChars characters, and
// the count of the rest. The script cuts tag and each option before
// they cross the protocol to keep normal replies small. A page that
// replaces built-in prototypes or document.querySelector can still
// send a larger reply, so maxMessageBytes in cdp.go bounds what Go
// reads, maxEvalBytes bounds what eval decodes, optionHints decodes
// at most maxOptionHints elements, and optionList and diagnostic in
// main bound the printed text.
const (
	maxOptionHints = 8
	maxHintChars   = 200
)

// optionHint is one option of a select, as the script sends it.
type optionHint struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// optionHints decodes at most maxOptionHints elements from a JSON
// array and skips the rest. This keeps decoded Go heap use constant
// even when a hostile page returns millions of elements.
type optionHints []optionHint

func (h *optionHints) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		_, err := dec.ReadToken()
		*h = nil
		return err
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != '[' {
		return fmt.Errorf("options: want array, got %s", tok.Kind())
	}
	var out []optionHint
	for dec.PeekKind() != ']' {
		if len(out) < maxOptionHints {
			var opt optionHint
			if err := json.UnmarshalDecode(dec, &opt, lenient); err != nil {
				return err
			}
			out = append(out, opt)
		} else {
			if err := dec.SkipValue(); err != nil {
				return err
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	*h = out
	return nil
}

// optionList writes the options for the error, each value and label
// through pageText, then "and N more" when count is larger.
func optionList(opts []optionHint, count int) string {
	names := make([]string, 0, maxOptionHints+1)
	for _, o := range opts[:min(len(opts), maxOptionHints)] {
		names = append(names, `"`+pageText(o.Value)+`" (`+pageText(o.Label)+`)`)
	}
	if more := count - len(names); more > 0 {
		names = append(names, fmt.Sprintf("and %d more", more))
	}
	return strings.Join(names, ", ")
}

// waitFor polls until an element matches selector and has a box on
// the page, or budget runs out. Presence alone is not enough: a
// hidden element matches querySelector and shows nothing.
//
// The budget is per wait, not per run. One selector that never shows
// stops that wait and leaves the rest of the run its time, so the
// error names the wait that failed and not the run.
func (p *page) waitFor(ctx context.Context, selector string, budget time.Duration) error {
	sel, _ := json.Marshal(selector, lenient)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		return !!el && el.getClientRects().length > 0;
	})()`, sel)
	wctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for {
		var visible bool
		if err := p.eval(wctx, expr, &visible); err != nil {
			if ctx.Err() == nil && wctx.Err() != nil {
				return fmt.Errorf("no element matches %q and is visible after %s", selector, budget)
			}
			return err
		}
		if visible {
			return nil
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-wctx.Done():
			if ctx.Err() != nil {
				return fmt.Errorf("wait for %q: %w", selector, ctx.Err())
			}
			return fmt.Errorf("no element matches %q and is visible after %s", selector, budget)
		}
	}
}

// maxFullWidth and maxFullHeight bound the capture clip of -full in
// CSS pixels. The page chooses its document size, so without a limit
// it chooses the size of the PNG Chrome sends and browse writes.
const (
	maxFullWidth  = 4096
	maxFullHeight = 16384
)

// screenshot returns a PNG of the viewport, or of the whole document
// when full is set, clipped to maxFullWidth by maxFullHeight CSS
// pixels.
func (p *page) screenshot(ctx context.Context, full bool) ([]byte, error) {
	params := map[string]any{"format": "png"}
	if full {
		var m struct {
			Size struct {
				Width  float64 `json:"width"`
				Height float64 `json:"height"`
			} `json:"cssContentSize"`
		}
		if err := p.call(ctx, "Page.getLayoutMetrics", nil, &m); err != nil {
			return nil, err
		}
		params["captureBeyondViewport"] = true
		params["clip"] = map[string]any{
			"x":      0,
			"y":      0,
			"width":  min(m.Size.Width, maxFullWidth),
			"height": min(m.Size.Height, maxFullHeight),
			"scale":  1,
		}
	}
	var res struct {
		Data string `json:"data"`
	}
	if err := p.call(ctx, "Page.captureScreenshot", params, &res); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(res.Data)
}

// frame is one screencast frame: a PNG, and the time Chrome painted
// it in seconds since the Unix epoch. A PNG and not a JPEG, because a
// JPEG blurs the edges of text, and the GIF palette then puts a
// colored halo around each letter.
type frame struct {
	PNG []byte
	At  float64
}

// screencast is a recording of a tab. Chrome sends a frame each time
// the page paints, and sends no more until browse acks it.
type screencast struct {
	p      *page
	st     *stream
	stop   chan struct{}
	done   chan struct{}
	frames []frame
	// bytes is the PNG size of frames. seen counts each frame Chrome
	// sent, and keep stores one frame in each stride of them.
	bytes, seen, stride int
}

// A recording holds at most maxFrames frames and maxFrameBytes of
// PNG. The page chooses how often it paints and how well each frame
// compresses, so without a limit it chooses the memory of browse. The
// GIF encode then holds one paletted image of the canvas size for each
// frame, so the frame limit also bounds the encode.
const (
	maxFrames     = 128
	maxFrameBytes = 64 << 20
)

// keep stores f when it is the first of its stride. At either limit,
// keep drops every other frame it holds and doubles the stride. The
// GIF then still covers the whole run, at a lower frame rate, and
// each frame shows until the next one it kept.
func (s *screencast) keep(f frame) {
	s.seen++
	if (s.seen-1)%s.stride != 0 {
		return
	}
	s.frames = append(s.frames, f)
	s.bytes += len(f.PNG)
	for len(s.frames) > 1 && (len(s.frames) > maxFrames || s.bytes > maxFrameBytes) {
		kept, n := s.frames[:0], 0
		for i, f := range s.frames {
			if i%2 == 0 {
				kept = append(kept, f)
				n += len(f.PNG)
			}
		}
		clear(s.frames[len(kept):])
		s.frames, s.bytes = kept, n
		s.stride *= 2
	}
}

// startScreencast starts the recording. Start it before navigate, so
// the recording shows the page load.
//
// Chrome sends a frame before the ack of the last one: the pinned
// shell allows three frames in flight (kMaxScreencastFramesInFlight
// in page_handler.cc). So a one-shot subscription for each frame can
// miss one, and Chrome then waits for an ack that never comes. A
// stream queues every frame. The ack goes after keep, so the queue
// holds three frames at most, and Chrome sends no faster than browse
// stores.
func (p *page) startScreencast(ctx context.Context) (*screencast, error) {
	st := p.c.listen("Page.screencastFrame", p.sessionID)
	s := &screencast{p: p, st: st, stop: make(chan struct{}), done: make(chan struct{}), stride: 1}
	go func() {
		defer close(s.done)
		for {
			raw, ok := st.next(s.stop)
			if !ok {
				return
			}
			// The sessionId in these params is the frame number to ack,
			// not the session of the tab.
			var ev struct {
				Data     string `json:"data"`
				Frame    int    `json:"sessionId"`
				Metadata struct {
					Timestamp float64 `json:"timestamp"`
				} `json:"metadata"`
			}
			if json.Unmarshal(raw, &ev, lenient) != nil {
				continue
			}
			if data, err := base64.StdEncoding.DecodeString(ev.Data); err == nil {
				s.keep(frame{PNG: data, At: ev.Metadata.Timestamp})
			}
			_ = p.call(ctx, "Page.screencastFrameAck", map[string]any{"sessionId": ev.Frame}, nil)
		}
	}()
	if err := p.call(ctx, "Page.startScreencast", map[string]any{"format": "png"}, nil); err != nil {
		close(s.stop)
		<-s.done
		st.close()
		return nil, err
	}
	return s, nil
}

// finish stops the recording and returns its frames, and the time the
// last frame holds until.
//
// An action call returns before Chrome paints its result, and Chrome
// sends no frame for a page that does not change. So the screencast
// alone can end before the last action shows, or hold no frame at all.
// The last frame is a screenshot instead: Page.captureScreenshot waits
// for a new paint, as the final PNG does. It holds one second, so a
// person sees the end state before the GIF plays again.
func (s *screencast) finish(ctx context.Context) ([]frame, float64, error) {
	err := s.p.call(ctx, "Page.stopScreencast", nil, nil)
	close(s.stop)
	<-s.done
	s.st.close()
	if err != nil {
		return nil, 0, err
	}
	data, err := s.p.screenshot(ctx, false)
	if err != nil {
		return nil, 0, err
	}
	at := float64(time.Now().UnixNano()) / 1e9
	return append(s.frames, frame{PNG: data, At: at}), at + 1, nil
}

// action is one step between the load and the screenshot.
type action struct {
	Name string
	Arg  string
}

// actionNames is the vocabulary, in the order the usage prints it.
var actionNames = []string{"click", "hover", "type", "select", "wait", "sleep"}

// splitType divides a type or select argument at the first colon a
// backslash does not escape. A selector holds a colon in a
// pseudo-class, so `\:` in the selector is one literal colon:
// type=li\:nth-child(2):hi types "hi" into "li:nth-child(2)". The text
// needs no escape, because only the first colon divides.
func splitType(arg string) (selector, text string, ok bool) {
	var b strings.Builder
	for i := 0; i < len(arg); i++ {
		switch {
		case arg[i] == '\\' && i+1 < len(arg) && arg[i+1] == ':':
			b.WriteByte(':')
			i++
		case arg[i] == ':':
			if b.Len() == 0 {
				return "", "", false
			}
			return b.String(), arg[i+1:], true
		default:
			b.WriteByte(arg[i])
		}
	}
	return "", "", false
}

// parseActions reads the arguments after the URL. Each is name=arg;
// a name outside the vocabulary or an empty arg is an error that
// says what the vocabulary is.
func parseActions(args []string) ([]action, error) {
	var out []action
	for _, a := range args {
		name, arg, ok := strings.Cut(a, "=")
		if !ok || arg == "" {
			return nil, fmt.Errorf("action %q: want name=arg, one of %s", a, strings.Join(actionNames, ", "))
		}
		switch name {
		case "click", "hover", "wait":
		case "type":
			if _, _, ok := splitType(arg); !ok {
				return nil, fmt.Errorf(`action %q: want type=selector:text, with \: for a colon in the selector`, a)
			}
		case "select":
			if _, _, ok := splitType(arg); !ok {
				return nil, fmt.Errorf(`action %q: want select=selector:value, with \: for a colon in the selector`, a)
			}
		case "sleep":
			if _, err := time.ParseDuration(arg); err != nil {
				return nil, fmt.Errorf("action %q: %w", a, err)
			}
		default:
			return nil, fmt.Errorf("action %q: unknown name %q, want one of %s", a, name, strings.Join(actionNames, ", "))
		}
		out = append(out, action{Name: name, Arg: arg})
	}
	return out, nil
}

// run performs the actions in order. An error names the action that
// failed, so a list of five says which one. wait is the budget for
// one wait action. after, when not nil, runs after each action, with
// the action's index from 0.
//
// click, hover, type, and select do not wait: each acts on the
// element that is there now, and no match is an error at once. A step
// that needs an element the page has still to render takes a wait
// before it.
func (p *page) run(ctx context.Context, actions []action, wait time.Duration, after func(int, action) error) error {
	for i, a := range actions {
		var err error
		switch a.Name {
		case "click":
			err = p.click(ctx, a.Arg)
		case "hover":
			err = p.hover(ctx, a.Arg)
		case "type":
			sel, text, _ := splitType(a.Arg)
			err = p.typeText(ctx, sel, text)
		case "select":
			sel, text, _ := splitType(a.Arg)
			err = p.selectOption(ctx, sel, text)
		case "wait":
			err = p.waitFor(ctx, a.Arg, wait)
		case "sleep":
			d, _ := time.ParseDuration(a.Arg)
			select {
			case <-time.After(d):
			case <-ctx.Done():
				err = ctx.Err()
			}
		default:
			err = errors.New("unknown action")
		}
		if err == nil && after != nil {
			err = after(i, a)
		}
		if err != nil {
			return fmt.Errorf("%s=%s: %w", a.Name, a.Arg, err)
		}
	}
	return nil
}
