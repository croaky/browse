// Command browse opens a page in headless Chrome, runs a short list of
// actions, and writes a PNG. It is for an agent or a person who wants
// to see a page of a local app without a browser window.
//
//	browse [flags] <url> [action...]
//
// The URL is an absolute http or https URL. Any other scheme, such as
// file or chrome, is an error before the browser starts.
//
// Actions run in order after the page loads and before the screenshot:
//
//	click=<selector>          click the first match
//	hover=<selector>          move the pointer over the first match
//	type=<selector>:<text>    focus the first match and type text
//	select=<selector>:<value> pick the option with this value or label
//	wait=<selector>           wait until a match is visible
//	sleep=<duration>          wait a fixed time, for a transition
//
// The first colon in a type or select argument divides the selector
// from the text. Write a colon in the selector as \: , as in
// type=li\:nth-child(2):hello. The text needs no escape.
//
// click, hover, type, and select act on the element that is there
// now, and no match is an error at once. A step that needs an element
// the page has still to render takes a wait before it. One wait has
// -wait, five seconds by default, and the whole run has -timeout.
//
// There is no scroll action. click and hover scroll their
// target to the center of the viewport before they act, so a capture
// of a page scrolled part way hovers an element that far down.
//
// The viewport is 1280 by 900 at one device pixel per CSS pixel.
// -phone is 390 by 844 at two, with a touch screen and a phone user
// agent, for a page built for a phone first.
//
// Auth comes in through the environment, not flags, so a secret is
// not in a process list or a shell history:
//
//	BROWSE_COOKIE        cookies for the URL's host: name=value; name2=value2
//	BROWSE_COOKIE_HOSTS  hosts that may receive them: app.example.com,staging.example.com
//
// The URL argument can come from untrusted text, so it does not choose
// who receives the secret. With no BROWSE_COOKIE_HOSTS, only a
// loopback host receives the cookies: localhost, 127.0.0.0/8, or ::1.
// With it, only a listed host does. Any other URL host is an error
// before Chrome starts.
//
// Chrome sets each cookie HttpOnly and SameSite=Strict for the URL's
// host, and Secure for an https URL. There is no header variable:
// Chrome sends an extra header to every host the page contacts, so a
// token in it goes to each third-party script and redirect target too.
//
// The browser is a pinned chrome-headless-shell from Chrome for
// Testing, downloaded once into the user cache directory. -chrome or
// BROWSE_CHROME names another binary. The profile is a temporary
// directory that the run removes, so no cookie or history of the
// user's own is read or written.
//
// -steps writes a PNG after each action, beside the main PNG:
// help-1-click.png, help-2-wait.png. -video <path.gif> writes an
// animated GIF of the run at real speed, from the first paint to the
// last action.
//
// On success it prints each path it wrote, one per line, with the
// main PNG last, and nothing else. On failure it prints why and exits
// 1.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "browse:", diagnostic(err))
		os.Exit(1)
	}
}

// maxDiagnostic is the most bytes of an error that browse prints.
const maxDiagnostic = 2000

// diagnostic makes err safe to print. The text of an error can come
// from a page, from Chrome, or from a network peer during the shell
// download, and a terminal or an agent reads it. main prints every
// error through here, so a new error is safe without a change at its
// call site.
//
// diagnostic escapes each rune that is not printable, as Go does:
// \x1b, \n, \u202e. A byte that is not UTF-8 becomes \xff. A
// backslash stays as it is, so text that pageText escaped is not
// escaped twice. The result stops at maxDiagnostic bytes, with the
// count of the bytes it left out.
func diagnostic(err error) string {
	s := err.Error()
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		piece := s[i : i+n]
		switch {
		case r == utf8.RuneError && n == 1:
			piece = fmt.Sprintf(`\x%02x`, s[i])
		case !strconv.IsPrint(r):
			q := strconv.QuoteRune(r)
			piece = q[1 : len(q)-1]
		}
		if b.Len()+len(piece) > maxDiagnostic {
			fmt.Fprintf(&b, "... (%d more bytes)", len(s)-i)
			break
		}
		b.WriteString(piece)
		i += n
	}
	return b.String()
}

func usage(fs *flag.FlagSet) {
	fmt.Fprintf(fs.Output(), "usage: browse [flags] <url> [action...]\n\n")
	fmt.Fprintf(fs.Output(), "actions:\n")
	fmt.Fprintf(fs.Output(), "  click=<selector>        click the first match\n")
	fmt.Fprintf(fs.Output(), "  hover=<selector>        move the pointer over the first match\n")
	fmt.Fprintf(fs.Output(), "  type=<selector>:<text>  focus the first match and type text\n")
	fmt.Fprintf(fs.Output(), "  select=<selector>:<v>   pick the option whose value or label is v\n")
	fmt.Fprintf(fs.Output(), "  wait=<selector>         wait until a match is visible\n")
	fmt.Fprintf(fs.Output(), "  sleep=<duration>        wait a fixed time\n\n")
	fmt.Fprintf(fs.Output(), "The first colon in a type or select argument divides the selector\n")
	fmt.Fprintf(fs.Output(), "from the text. Write a colon in the selector as \\: .\n\n")
	fmt.Fprintf(fs.Output(), "environment:\n")
	fmt.Fprintf(fs.Output(), "  BROWSE_COOKIE        cookies for the URL's host: name=value; name2=value2\n")
	fmt.Fprintf(fs.Output(), "  BROWSE_COOKIE_HOSTS  hosts that may receive BROWSE_COOKIE, split by commas;\n")
	fmt.Fprintf(fs.Output(), "                       default: loopback hosts only\n")
	fmt.Fprintf(fs.Output(), "  BROWSE_CHROME        a Chrome binary, instead of the pinned headless shell\n\n")
	fmt.Fprintf(fs.Output(), "flags:\n")
	fs.PrintDefaults()
}

func run(args []string) error {
	fs := flag.NewFlagSet("browse", flag.ContinueOnError)
	fs.Usage = func() { usage(fs) }
	width := fs.Int("width", 1280, "viewport width in CSS pixels")
	height := fs.Int("height", 900, "viewport height in CSS pixels")
	phone := fs.Bool("phone", false, "a phone: 390 by 844 at 2x, touch, and a mobile user agent")
	full := fs.Bool("full", false, "capture the whole document, not the viewport")
	out := fs.String("out", "", "PNG path; default is <slug>.png from the URL path")
	steps := fs.Bool("steps", false, "also write a PNG after each action: <slug>-<n>-<action>.png")
	video := fs.String("video", "", "also write an animated GIF of the run to this path")
	chromeFlag := fs.String("chrome", "", "a Chrome binary, instead of the pinned headless shell")
	timeout := fs.Duration("timeout", 30*time.Second, "limit for the whole run")
	wait := fs.Duration("wait", 5*time.Second, "limit for one wait action")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		usage(fs)
		return errors.New("a URL is required")
	}
	rawURL := fs.Arg(0)
	u, err := checkURL(rawURL)
	if err != nil {
		return err
	}
	actions, err := parseActions(fs.Args()[1:])
	if err != nil {
		return err
	}
	cookies, err := parseCookies(os.Getenv("BROWSE_COOKIE"))
	if err != nil {
		return err
	}
	if len(cookies) > 0 {
		if err := checkCookieHost(u.Hostname(), os.Getenv("BROWSE_COOKIE_HOSTS")); err != nil {
			return err
		}
	}
	if os.Getenv("BROWSE_HEADER") != "" {
		return errors.New("BROWSE_HEADER is gone: Chrome sent it to every host the page contacted; use BROWSE_COOKIE, which goes to the URL's host only")
	}
	if *video != "" && strings.ToLower(filepath.Ext(*video)) != ".gif" {
		return fmt.Errorf("-video %q: want a path that ends in .gif", *video)
	}
	outPath := *out
	if outPath == "" {
		outPath = slug(u) + ".png"
	}
	v := viewport{Width: *width, Height: *height, Scale: 1}
	if *phone {
		v = viewport{Width: 390, Height: 844, Scale: 2, Mobile: true}
		// -width or -height beside -phone narrows or lengthens the phone.
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "width":
				v.Width = *width
			case "height":
				v.Height = *height
			}
		})
	}

	// The download on a first run is outside the timeout: it is a
	// one-time cost measured in the network, not in the page.
	path, err := chromePath(context.Background(), *chromeFlag)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	c, err := launch(ctx, path, v.Width, v.Height)
	if err != nil {
		return err
	}
	defer c.close()

	p, err := open(ctx, c, v)
	if err != nil {
		return err
	}
	if err := p.setCookies(ctx, u, cookies); err != nil {
		return err
	}
	var cast *screencast
	if *video != "" {
		if cast, err = p.startScreencast(ctx); err != nil {
			return err
		}
	}
	if err := p.navigate(ctx, rawURL); err != nil {
		return err
	}

	// The paths print only after the run succeeds, so a failed run
	// prints its error and nothing else.
	var wrote []string
	var after func(int, action) error
	if *steps {
		base := strings.TrimSuffix(outPath, filepath.Ext(outPath))
		after = func(i int, a action) error {
			png, err := p.screenshot(ctx, *full)
			if err != nil {
				return err
			}
			path := fmt.Sprintf("%s-%d-%s.png", base, i+1, a.Name)
			wrote = append(wrote, path)
			return writeFile(path, png)
		}
	}
	if err := p.run(ctx, actions, *wait, after); err != nil {
		return err
	}

	if cast != nil {
		frames, end, err := cast.finish(ctx)
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := writeGIF(ctx, &buf, frames, end); err != nil {
			return fmt.Errorf("-video: %w", err)
		}
		wrote = append(wrote, *video)
		if err := writeFile(*video, buf.Bytes()); err != nil {
			return err
		}
	}

	png, err := p.screenshot(ctx, *full)
	if err != nil {
		return err
	}
	wrote = append(wrote, outPath)
	if err := writeFile(outPath, png); err != nil {
		return err
	}
	for _, path := range wrote {
		fmt.Println(path)
	}
	return nil
}

// checkURL accepts an absolute http or https URL with a host and
// refuses every other scheme before Chrome starts. Chrome loads
// file://localhost/<path> as a local file, so that URL would put a
// file the user can read into the PNG. A chrome:// URL can crash or
// hang the browser.
func checkURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || !(strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) {
		return nil, fmt.Errorf("url %q: want an absolute http or https URL", raw)
	}
	return u, nil
}

// checkCookieHost refuses a URL host that may not receive
// BROWSE_COOKIE. list is BROWSE_COOKIE_HOSTS, which comes from the same
// trusted place as the secret. An empty list allows loopback hosts
// only. A list replaces that default. Hosts match exactly, after
// canonicalHost.
func checkCookieHost(host, list string) error {
	want := canonicalHost(host)
	var allowed []string
	for part := range strings.SplitSeq(list, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		name := entry
		if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
			name = name[1 : len(name)-1]
		}
		if _, err := netip.ParseAddr(name); err != nil && strings.ContainsAny(name, ":/") {
			return fmt.Errorf("BROWSE_COOKIE_HOSTS: %q: want a host name with no scheme, port, or path", entry)
		}
		allowed = append(allowed, canonicalHost(name))
	}
	if len(allowed) == 0 {
		ip, err := netip.ParseAddr(want)
		if want == "localhost" || (err == nil && ip.IsLoopback()) {
			return nil
		}
	} else if slices.Contains(allowed, want) {
		return nil
	}
	return fmt.Errorf("BROWSE_COOKIE is not for host %q: only loopback hosts receive it by default; whoever sets BROWSE_COOKIE names other hosts in BROWSE_COOKIE_HOSTS", host)
}

// canonicalHost gives one spelling for a host: ASCII letters in
// lowercase, no trailing dot, and an IP address in its short form. It
// does not change other letters, because Unicode case rules map some of
// them to ASCII.
func canonicalHost(host string) string {
	host = strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String()
	}
	return host
}

// writeFile writes data to path and makes its directory first.
func writeFile(path string, data []byte) error {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}

// parseCookies reads BROWSE_COOKIE: name=value pairs separated by
// semicolons, the same shape as a Cookie request header.
func parseCookies(s string) ([]cookie, error) {
	var out []cookie
	for part := range strings.SplitSeq(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return nil, fmt.Errorf("BROWSE_COOKIE: %q: want name=value", part)
		}
		out = append(out, cookie{Name: name, Value: strings.TrimSpace(value)})
	}
	return out, nil
}

// slug names the output file for a URL: the path, lowercased, with
// each run of characters outside [a-z0-9] as one hyphen. The root is
// "index". The query is left out, so two views of one page share a
// name and the later run replaces the earlier.
func slug(u *url.URL) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(u.Path) {
		alnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if alnum {
			b.WriteRune(r)
			dash = false
			continue
		}
		if b.Len() > 0 && !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.TrimSuffix(b.String(), "-")
	if s == "" {
		return "index"
	}
	return s
}
