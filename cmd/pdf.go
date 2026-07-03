/*
Copyright © 2026 Ken'ichiro Oyama <k1lowxb@gmail.com>

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in
all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
THE SOFTWARE.
*/
package cmd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/k1LoW/donegroup"
	"github.com/k1LoW/mo/internal/server"
	"github.com/spf13/cobra"
)

var (
	pdfOutput    string
	pdfRecursive bool
)

var pdfCmd = &cobra.Command{
	Use:   "pdf [FILE|DIR ...]",
	Short: "Render mo's preview of Markdown file(s) to PDF",
	Long: `pdf renders the exact same preview mo shows in the browser -- GitHub Flavored
Markdown, Shiki syntax highlighting, Mermaid diagrams, KaTeX math, GitHub
alerts -- to one PDF per input file, using a headless Chrome instance.

It starts a short-lived, in-process mo server on an OS-assigned port, so it
never touches (or is visible in) a session you may already have running on
port 6275.

Examples:
  mo pdf report.md                     Render report.md -> report.pdf
  mo pdf report.md -o out/report.pdf   Choose the output path
  mo pdf docs/                         Render every .md directly under docs/
  mo pdf -R docs/                      Render every .md under docs/, recursively

Requires a local Chrome/Chromium installation (the same browser mo would
open for preview).`,
	Args: cobra.MinimumNArgs(1),
	RunE: runPDF,
}

func init() {
	pdfCmd.Flags().StringVarP(&pdfOutput, "output", "o", "", "Output PDF path (single-file input only; default: <input>.pdf)")
	pdfCmd.Flags().BoolVarP(&pdfRecursive, "recursive", "R", false, "Recurse into subdirectories when a directory is given")
	rootCmd.AddCommand(pdfCmd)
}

func runPDF(cmd *cobra.Command, args []string) error {
	files, _, err := resolveArgs(args, false, pdfRecursive)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no Markdown files found")
	}
	if pdfOutput != "" && len(files) > 1 {
		return fmt.Errorf("--output can only be used with a single input file")
	}

	ctx, cancel := donegroup.WithCancel(cmd.Context())
	defer cancel()

	srv, cleanup, err := newEphemeralPDFServer(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	allocCtx, allocCancel, err := newChromeAllocator(ctx)
	if err != nil {
		return err
	}
	defer allocCancel()

	for _, f := range files {
		entry, err := srv.state.AddFile(f, server.DefaultGroup)
		if err != nil {
			return fmt.Errorf("failed to open %s: %w", f, err)
		}

		out := pdfOutput
		if out == "" {
			out = strings.TrimSuffix(f, filepath.Ext(f)) + ".pdf"
		}

		url := fmt.Sprintf("http://%s/?file=%s", srv.addr, entry.ID)
		if err := renderURLToPDF(allocCtx, url, out); err != nil {
			return fmt.Errorf("failed to render %s: %w", f, err)
		}
		fmt.Fprintf(os.Stdout, "%s\n", out)
	}

	return nil
}

// ephemeralPDFServer is a throwaway mo server used only to render Markdown
// files for `mo pdf`. Unlike the background server started by the root
// command, it never touches $XDG_STATE_HOME backup/session state, is not
// discoverable via `mo --status`, and is bound to an OS-assigned loopback
// port so it can't collide with a session the user already has running.
type ephemeralPDFServer struct {
	state *server.State
	addr  string
}

func newEphemeralPDFServer(ctx context.Context) (*ephemeralPDFServer, func(), error) {
	state := server.NewState(ctx)
	handler := server.NewHandler(state)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, fmt.Errorf("cannot start ephemeral server: %w", err)
	}

	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = httpSrv.Serve(ln)
	}()

	cleanup := func() {
		state.CloseAllSubscribers()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}

	return &ephemeralPDFServer{state: state, addr: ln.Addr().String()}, cleanup, nil
}

// newChromeAllocator sets up a headless Chrome allocator scoped to ctx.
// Callers must call the returned cancel func to release Chrome resources.
func newChromeAllocator(ctx context.Context) (context.Context, context.CancelFunc, error) {
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Headless,
	)
	allocCtx, allocCancel := chromedp.NewExecAllocator(ctx, opts...)
	return allocCtx, allocCancel, nil
}

// renderURLToPDF opens url in a fresh Chrome tab, waits for mo's client-side
// rendering (Shiki, Mermaid, KaTeX) to settle, and writes a PDF of the print
// layout to out. mo already ships a `@media print` stylesheet that hides the
// header/sidebar/toolbar and disables scroll clipping, so a plain print-mode
// PDF capture reproduces the preview's body content only.
func renderURLToPDF(allocCtx context.Context, url, out string) error {
	taskCtx, taskCancel := chromedp.NewContext(allocCtx)
	defer taskCancel()

	taskCtx, timeoutCancel := context.WithTimeout(taskCtx, 45*time.Second)
	defer timeoutCancel()

	if err := chromedp.Run(taskCtx,
		chromedp.Navigate(url),
		chromedp.WaitReady("body", chromedp.ByQuery),
	); err != nil {
		return err
	}

	waitForRendering(taskCtx)

	var pdfBuf []byte
	err := chromedp.Run(taskCtx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			buf, _, err := page.PrintToPDF().
				WithPrintBackground(true).
				WithPreferCSSPageSize(false).
				WithMarginTop(0.4).
				WithMarginBottom(0.4).
				WithMarginLeft(0.4).
				WithMarginRight(0.4).
				Do(ctx)
			if err != nil {
				return err
			}
			pdfBuf = buf
			return nil
		}),
	)
	if err != nil {
		return err
	}

	if dir := filepath.Dir(out); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:mnd
			return fmt.Errorf("failed to create output directory %s: %w", dir, err)
		}
	}
	return os.WriteFile(out, pdfBuf, 0o644) //nolint:gosec,mnd
}

// waitForRendering waits for the same asynchronous rendering markers mo's own
// screenshot tooling (internal/frontend/scripts/screenshots.mjs) waits on:
// Shiki-highlighted code blocks and Mermaid SVGs, each best-effort since a
// given document may have neither, followed by a short settle delay for
// KaTeX and layout to finish. Each wait runs as its own top-level
// chromedp.Run call (nesting chromedp.Run inside an ActionFunc of another
// chromedp.Run is unsupported and deadlocks).
func waitForRendering(ctx context.Context) {
	// Each probe is best-effort: most documents have neither Shiki code
	// blocks nor Mermaid diagrams, so these must fail fast rather than
	// eating into the overall render budget.
	const probeTimeout = 3 * time.Second

	waitCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	_ = chromedp.Run(waitCtx, chromedp.WaitVisible(".shiki", chromedp.ByQuery))
	cancel()

	waitCtx2, cancel2 := context.WithTimeout(ctx, probeTimeout)
	_ = chromedp.Run(waitCtx2, chromedp.WaitVisible(`svg[id^='mermaid']`, chromedp.ByQuery))
	cancel2()

	_ = chromedp.Run(ctx, chromedp.Sleep(1*time.Second)) //nolint:mnd
}
