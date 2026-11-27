package embedcheck

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"vision/internal/extract"
)

// CheckOrigin is the placeholder origin of the page that frames embeds. It is
// served by request interception and never resolved (".invalid" is reserved).
const CheckOrigin = "https://embed-check.invalid"

// BrowserOptions configures headless Chrome.
type BrowserOptions struct {
	ExecPath  string // Chrome binary; empty lets chromedp find one
	ProxyURL  string // the egress proxy; required
	NoSandbox bool   // needed in some containers
	// InsecureTLSForTests accepts self-signed certificates. Tests only.
	InsecureTLSForTests bool
	// MinWait is how long a player must render without an error before it
	// counts as OK (errors often appear after the player shell); default 4 s.
	MinWait time.Duration
	// MaxWait bounds one check; default 20 s.
	MaxWait time.Duration
}

// Browser is a running headless Chrome used for embed checks.
type Browser struct {
	opts        BrowserOptions
	allocCancel context.CancelFunc
	ctx         context.Context
	cancel      context.CancelFunc
	userDir     string
}

// ErrNoProxy guards against running the browser without the gate.
var ErrNoProxy = errors.New("embedcheck: a proxy is required; the browser must not reach the network directly")

// NewBrowser starts Chrome with every network path routed through the proxy.
func NewBrowser(ctx context.Context, o BrowserOptions) (*Browser, error) {
	if o.ProxyURL == "" {
		return nil, ErrNoProxy
	}
	if o.MinWait <= 0 {
		o.MinWait = 4 * time.Second
	}
	if o.MaxWait <= 0 {
		o.MaxWait = 20 * time.Second
	}
	dir, err := os.MkdirTemp("", "vision-embedcheck-")
	if err != nil {
		return nil, err
	}
	flags := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.UserDataDir(dir),
		chromedp.ProxyServer(o.ProxyURL),
		chromedp.Flag("proxy-bypass-list", "<-loopback>"), // loopback goes through the gate too
		chromedp.Flag("disable-quic", true),               // no UDP path around the proxy
		chromedp.Flag("force-webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		chromedp.Flag("dns-prefetch-disable", true),
		// Keep cross-origin frames in-process so the detector can read them.
		// The browser holds no credentials and only reaches the network via the gate.
		chromedp.Flag("disable-site-isolation-trials", true),
		chromedp.Flag("disable-features", "IsolateOrigins,site-per-process,MediaRouter"),
		chromedp.Flag("mute-audio", true),
		chromedp.Flag("autoplay-policy", "user-gesture-required"),
		chromedp.WindowSize(1280, 800),
	)
	if o.ExecPath != "" {
		flags = append(flags, chromedp.ExecPath(o.ExecPath))
	}
	if o.NoSandbox {
		flags = append(flags, chromedp.NoSandbox)
	}
	if o.InsecureTLSForTests {
		flags = append(flags, chromedp.Flag("ignore-certificate-errors", true))
	}
	allocCtx, allocCancel := chromedp.NewExecAllocator(ctx, flags...)
	bctx, cancel := chromedp.NewContext(allocCtx)
	if err := chromedp.Run(bctx); err != nil {
		cancel()
		allocCancel()
		os.RemoveAll(dir)
		return nil, err
	}
	return &Browser{opts: o, allocCancel: allocCancel, ctx: bctx, cancel: cancel, userDir: dir}, nil
}

// Close stops Chrome and removes its profile.
func (b *Browser) Close() {
	b.cancel()
	b.allocCancel()
	os.RemoveAll(b.userDir)
}

// Check loads embedURL in a sandboxed frame and classifies what renders.
func (b *Browser) Check(ctx context.Context, embedURL string) Result {
	r, _ := b.CheckDetailed(ctx, embedURL)
	return r
}

// CheckDetailed is Check that also returns caption files the player
// requested while loading (BUILD-PLAN A4: captions loaded by JavaScript).
func (b *Browser) CheckDetailed(ctx context.Context, embedURL string) (Result, []string) {
	var capMu sync.Mutex
	captured := map[string]bool{}
	result := b.check(ctx, embedURL, func(u string) {
		capMu.Lock()
		if len(captured) < 20 {
			captured[u] = true
		}
		capMu.Unlock()
	})
	capMu.Lock()
	defer capMu.Unlock()
	out := make([]string, 0, len(captured))
	for u := range captured {
		out = append(out, u)
	}
	return result, out
}

func (b *Browser) check(ctx context.Context, embedURL string, onCaption func(string)) Result {
	tab, cancelTab := chromedp.NewContext(b.ctx)
	defer cancelTab()
	tab, cancelTimeout := context.WithTimeout(tab, b.opts.MaxWait+10*time.Second)
	defer cancelTimeout()
	stop := context.AfterFunc(ctx, cancelTab) // honour the caller's cancellation
	defer stop()

	pageHTML := checkPage(embedURL)
	var wg sync.WaitGroup
	chromedp.ListenTarget(tab, func(ev any) {
		e, ok := ev.(*fetch.EventRequestPaused)
		if !ok {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := chromedp.FromContext(tab)
			if c == nil || c.Target == nil {
				return
			}
			exec := cdp.WithExecutor(tab, c.Target)
			switch {
			case strings.HasPrefix(e.Request.URL, CheckOrigin+"/"):
				_ = fetch.FulfillRequest(e.RequestID, 200).
					WithResponseHeaders([]*fetch.HeaderEntry{{Name: "Content-Type", Value: "text/html; charset=utf-8"}}).
					WithBody(base64.StdEncoding.EncodeToString([]byte(pageHTML))).Do(exec)
			case e.ResourceType == network.ResourceTypeMedia || extract.IsMediaURL(e.Request.URL):
				_ = fetch.FailRequest(e.RequestID, network.ErrorReasonBlockedByClient).Do(exec) // Law 3
			default:
				if IsCaptionRequest(string(e.ResourceType), e.Request.URL) {
					onCaption(e.Request.URL)
				}
				_ = fetch.ContinueRequest(e.RequestID).Do(exec)
			}
		}()
	})
	defer wg.Wait()

	err := chromedp.Run(tab,
		fetch.Enable().WithPatterns([]*fetch.RequestPattern{{URLPattern: "*"}}),
		chromedp.Navigate(CheckOrigin+"/"),
	)
	if err != nil {
		return LoadFailed
	}

	start := time.Now()
	frameLoaded := false
	for {
		verdict, loaded, failed := b.inspect(tab)
		frameLoaded = frameLoaded || loaded
		switch {
		case failed:
			return LoadFailed
		case verdict == string(PlayerError):
			return PlayerError
		case verdict == string(Blocked):
			return Blocked
		case verdict == string(OK) && time.Since(start) >= b.opts.MinWait:
			return OK
		}
		if time.Since(start) >= b.opts.MaxWait {
			if frameLoaded {
				return NoPlayer
			}
			return Timeout
		}
		select {
		case <-tab.Done():
			return Timeout
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// inspect finds the embed's frame and runs the detector inside it.
func (b *Browser) inspect(tab context.Context) (verdict string, loaded, failed bool) {
	var tree *page.FrameTree
	if err := chromedp.Run(tab, chromedp.ActionFunc(func(ctx context.Context) error {
		var err error
		tree, err = page.GetFrameTree().Do(ctx)
		return err
	})); err != nil || tree == nil || len(tree.ChildFrames) == 0 {
		return "", false, false
	}
	f := tree.ChildFrames[0].Frame
	if strings.HasPrefix(f.URL, "chrome-error://") || f.UnreachableURL != "" {
		return "", false, true // blocked framing or network failure
	}
	if f.URL == "" || f.URL == "about:blank" {
		return "", false, false
	}
	_ = chromedp.Run(tab, chromedp.ActionFunc(func(ctx context.Context) error {
		world, err := page.CreateIsolatedWorld(f.ID).WithWorldName("vision-embedcheck").Do(ctx)
		if err != nil {
			return err
		}
		res, exc, err := runtime.Evaluate(detectScript).WithContextID(world).WithReturnByValue(true).Do(ctx)
		if err != nil || exc != nil || res == nil {
			return err
		}
		verdict = strings.Trim(string(res.Value), `"`)
		return nil
	}))
	return verdict, true, false
}
