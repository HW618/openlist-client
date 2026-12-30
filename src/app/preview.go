package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/HW618/openlist-client/src/internal/browse"
	"github.com/HW618/openlist-client/src/internal/openlist"
	"github.com/HW618/openlist-client/src/locales"
	"github.com/HW618/openlist-client/src/theme"
)

// maxTextPreview is the most bytes of a text file the preview reads.
const maxTextPreview = 1 << 20

// maxImagePreview is the most bytes of an image the preview reads into
// memory. Larger pictures are left to the platform loader.
const maxImagePreview = 12 << 20

// previewCloseDuration is how long the preview slides away after back or the
// back button, before it leaves the screen.
const previewCloseDuration = 220 * time.Millisecond

// previewReq says which file to preview, with the client to read it.
type previewReq struct {
	Client *openlist.Client
	Item   browse.Item
}

// fetchPreview reads what the preview shows of a file: its address, and its
// text when it is a small text file.
func fetchPreview(ctx context.Context, r previewReq) (previewData, error) {
	obj, err := r.Client.Get(ctx, r.Item.Path)
	if err != nil {
		return previewData{}, err
	}
	d := previewData{Object: obj}
	kind := browse.Previewable(r.Item.Name)
	switch kind {
	case "text":
		if obj.Size > maxTextPreview {
			d.Large = true
			return d, nil
		}
		b, large, err := fetchPreviewBytes(ctx, r.Client, obj.RawURL, maxTextPreview)
		if err != nil {
			return d, err
		}
		if large {
			d.Large = true
			return d, nil
		}
		d.Text = string(b)
		return d, nil
	case "image":
		if obj.Size > maxImagePreview {
			d.Large = true
			return d, nil
		}
		b, large, err := fetchPreviewBytes(ctx, r.Client, obj.RawURL, maxImagePreview)
		if err != nil {
			return d, err
		}
		if large {
			d.Large = true
			return d, nil
		}
		d.Image = b
		return d, nil
	default:
		return d, nil
	}
}

func fetchPreviewBytes(ctx context.Context, c *openlist.Client, raw string, limit int64) ([]byte, bool, error) {
	if raw == "" {
		return nil, false, errors.New("preview: server returned no valid URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, false, err
	}
	if sameHost(c.BaseURL, raw) {
		if tok := c.CurrentToken(); tok != "" {
			req.Header.Set("Authorization", tok)
		}
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, false, &openlist.APIError{Code: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(b)) > limit {
		return nil, true, nil
	}
	return b, false, nil
}

// openPreview shows a file.
func (a *App) openPreview(it browse.Item) {
	a.preview.Set(&it)
}

func (a *App) closePreview() { a.preview.Set(nil) }

// previewImage prefers bytes the Go client already fetched, so a picture
// still shows when the platform loader cannot reach a plain HTTP address
// or send the site token.
func (a *App) previewImage(d previewData, raw string) core.ImageSource {
	if len(d.Image) > 0 {
		return core.ImageSource{Data: d.Image}
	}
	src := core.Src(raw)
	src.Headers = a.mediaHeaders(raw)
	return src
}

// mediaHeaders sends the site token with a media address on the site's own
// host, and never to a storage backend or across an https-to-http hop.
func (a *App) mediaHeaders(raw string) map[string]string {
	c := a.client()
	if c == nil {
		return nil
	}
	return siteAuthHeaders(c.BaseURL, raw, c.CurrentToken())
}

func siteAuthHeaders(base, raw, tok string) map[string]string {
	if tok == "" || raw == "" || !sameHost(base, raw) {
		return nil
	}
	return map[string]string{"Authorization": tok}
}

// previewLayer covers the app with the preview of the open file.
func (a *App) previewLayer(cx *core.Scope) core.Node {
	return core.Show{When: func() bool { return a.preview.Get() != nil }, Then: func(cx *core.Scope) core.Node {
		var it browse.Item
		cx.Untrack(func() {
			if p := a.preview.Get(); p != nil {
				it = *p
			}
		})
		return a.previewView(cx, it)
	}}
}

func (a *App) previewView(cx *core.Scope, it browse.Item) core.Node {
	th := theme.Of(cx)
	kind := browse.Previewable(it.Name)
	closing := core.NewSignal(cx, false)
	close := func() {
		if closing.Get() {
			return
		}
		if cx.Env().ReduceMotion() {
			a.closePreview()
			return
		}
		closing.Set(true)
		cx.AfterFunc(previewCloseDuration, a.closePreview)
	}
	cx.OnBackPress(func() bool {
		close()
		return true
	})
	state := func() string {
		switch {
		case a.previewRes.Loading():
			if _, ok := a.previewRes.Get(); !ok {
				return "loading"
			}
		case a.previewRes.Err() != nil:
			return "error"
		}
		if _, ok := a.previewRes.Get(); !ok {
			return "loading"
		}
		if kind == "" {
			return "unsupported"
		}
		return kind
	}
	data := func() previewData { d, _ := a.previewRes.Get(); return d }
	url := func() string { return data().Object.RawURL }
	mediaErr := core.NewSignal(cx, "")
	onMediaError := func(err error) {
		if err == nil {
			return
		}
		mediaErr.Set(err.Error())
	}
	show := func(k string, build func(cx *core.Scope) core.Node) core.Node {
		return core.Show{When: func() bool { return state() == k && mediaErr.Get() == "" }, Then: build}
	}
	fill := core.Style{Width: core.Pct(100), Height: core.Pct(100)}
	body := core.View{Style: fillStyle.Merge(core.Style{AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter}), Children: []core.Node{
		show("loading", func(cx *core.Scope) core.Node { return loadingView(cx, locales.Loading(cx)) }),
		show("error", func(cx *core.Scope) core.Node {
			return emptyStateFunc(cx, lucide.CircleAlert, locales.PreviewLoadFailed(cx), func() string {
				if e := a.previewRes.Err(); e != nil {
					return errText(cx, e)
				}
				return ""
			}, ui.Button{Text: locales.Retry(cx), Variant: ui.ButtonSecondary, OnPress: a.previewRes.Refetch})
		}),
		core.Show{When: func() bool { return mediaErr.Get() != "" }, Then: func(cx *core.Scope) core.Node {
			return emptyStateFunc(cx, lucide.CircleAlert, locales.PreviewLoadFailed(cx), mediaErr.Get, nil)
		}},
		show("unsupported", func(cx *core.Scope) core.Node {
			return emptyState(cx, kindIcon(it.Kind), it.Name, locales.PreviewUnsupported(cx),
				ui.Button{Text: locales.DownloadToDevice(cx), Icon: lucide.Download, OnPress: func() { a.download([]browse.Item{it}) }})
		}),
		show("image", func(cx *core.Scope) core.Node {
			return core.Image{SourceFunc: func() core.ImageSource { return a.previewImage(data(), url()) }, ResizeMode: core.Contain, Label: it.Name, Style: fill}
		}),
		show("video", func(cx *core.Scope) core.Node {
			return core.Video{SourceFunc: url, Headers: a.mediaHeaders(url()), Controls: true, ResizeMode: core.Contain, Label: locales.PreviewVideo(cx), Style: fill, TestID: "preview-video", OnError: onMediaError}
		}),
		show("audio", func(cx *core.Scope) core.Node {
			return core.View{Style: core.Style{Width: core.Pct(100), AlignItems: core.AlignCenter, Gap: 16, Padding: core.All(theme.Space6)}, Children: []core.Node{
				tile(cx, lucide.Music, "audio", 96, 24),
				txt(cx, locales.PreviewAudioHint(cx), theme.TypeCaption, cMuted),
				core.View{
					Style: core.Style{Width: core.Pct(100), Height: core.Pt(72), CornerRadius: theme.RadiusMD, Overflow: core.Hidden, BorderWidth: 1},
					StyleFunc: func() core.Style {
						return core.Style{Background: th.SurfaceWarm(), BorderColor: th.BorderSoft()}
					},
					Children: []core.Node{
						core.Video{SourceFunc: url, Headers: a.mediaHeaders(url()), Controls: true, Label: locales.PreviewAudio(cx), Style: core.Style{Width: core.Pct(100), Height: core.Pct(100)}, TestID: "preview-audio", OnError: onMediaError},
					},
				},
			}}
		}),
		show("text", func(cx *core.Scope) core.Node {
			return core.Show{When: func() bool { return data().Large }, Then: func(cx *core.Scope) core.Node {
				return emptyState(cx, lucide.FileText, it.Name, locales.PreviewTooLarge(cx),
					ui.Button{Text: locales.DownloadToDevice(cx), Icon: lucide.Download, OnPress: func() { a.download([]browse.Item{it}) }})
			}, Else: func(cx *core.Scope) core.Node {
				return core.Scroll{Style: fill, Children: []core.Node{
					core.Text{ContentFunc: func() string { return data().Text }, Selectable: core.SelectableOn,
						Style:     core.Style{FontFamily: "monospace", FontSize: 13, LineHeight: 19, Padding: core.All(theme.Space4)},
						StyleFunc: func() core.Style { return core.Style{Color: th.Text()} }}}}
			}}
		}),
	}}
	info := core.View{Style: core.Style{Gap: 10, Padding: core.Symmetric(12, theme.Space4), Borders: core.Edges{Top: 1},
		PaddingEnv: core.EnvEdges{Bottom: core.EnvSafeArea}},
		StyleFunc: func() core.Style {
			return core.Style{Background: th.Surface(), BorderColors: core.EdgeColors{Top: th.BorderSoft()}}
		},
		Children: []core.Node{
			row(16,
				txt(cx, locales.FileSize(cx)+" "+browse.Size(it.Size), theme.TypeCaption, cMuted),
				txt(cx, locales.FileModified(cx)+" "+browse.Date(it.Modified), theme.TypeCaption, cMuted)),
			buttons(
				ui.Button{Text: locales.CopyDirectLink(cx), Icon: lucide.Link, Variant: ui.ButtonSecondary, Flex: 1, TestID: "preview-copy",
					OnPress: func() { a.copyLinks([]browse.Item{it}) }},
				ui.Button{Text: locales.DownloadToDevice(cx), Icon: lucide.Download, Flex: 1, TestID: "preview-download",
					OnPress: func() { a.download([]browse.Item{it}) }}),
		}}
	return core.View{
		Role: core.RoleGroup, Label: locales.PreviewLabel(cx), TestID: "preview",
		Style: core.Style{Position: core.Absolute, Left: core.Pt(0), Top: core.Pt(0), Right: core.Pt(0), Bottom: core.Pt(0), ZIndex: 50},
		StyleFunc: func() core.Style {
			s := core.Style{Background: th.Background()}
			if closing.Get() {
				s.Opacity = core.Alpha(0.72)
				s.Transform.TranslateXPercent = 30
				s.Transition = core.Transition{
					Duration:   previewCloseDuration,
					Easing:     core.EaseOut,
					Properties: core.TransitionOpacity | core.TransitionTransform,
				}
			}
			return s
		},
		Children: []core.Node{page(cx,
			header(cx,
				iconButton(lucide.ArrowLeft, locales.PreviewBackLabel(cx), close),
				core.View{Style: fillStyle, Children: []core.Node{oneLine(txt(cx, it.Name, theme.TypeSheet, cText))}},
				iconButton(lucide.Download, locales.PreviewDownloadLabel(cx), func() { a.download([]browse.Item{it}) })),
			body, info)},
	}
}
