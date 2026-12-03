package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// Changed images (Playwright snapshots, say) are shown as pictures: before and
// after side by side, or the changed pixels highlighted. They are drawn with the
// kitty graphics protocol where the terminal supports it, else with half blocks.

var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true}

const (
	maxImageBytes  = 25 << 20
	maxImagePixels = 4096 * 4096
	keptImageBytes = 384 << 20 // decoded pictures kept in memory
	imageDelay     = 200 * time.Millisecond
)

// isImage reports a changed binary image, which gets pictures instead of a diff.
func isImage(f *FileDiff) bool {
	if f == nil || f.firstHunk >= 0 || !imageExts[strings.ToLower(path.Ext(f.Path))] {
		return false
	}
	for _, l := range f.Lines {
		if strings.HasPrefix(l, "Binary files ") || strings.HasPrefix(l, "GIT binary patch") {
			return true
		}
	}
	return false
}

type imageSide struct {
	path string
	raw  []byte
	img  *image.NRGBA // nil if it couldn't be decoded
}

// imagePair is the before and after of one image file. A side is nil when the
// file was added or deleted.
type imagePair struct {
	loaded        bool
	err           error
	before, after *imageSide

	diffOnce sync.Once
	diff     *imageDiff
	size     int // bytes held, for the cache budget

	mu     sync.Mutex
	blocks map[string][]string // half-block renderings by picture and size
}

type imageMsg struct {
	key  string
	pair *imagePair
}

// imageWaitMsg fires once an image has stayed selected for imageDelay, so moving
// through a folder of snapshots doesn't download every one on the way.
type imageWaitMsg struct{ key string }

type imageOpenedMsg struct{ err error }

// selectedImage returns the image file the diff pane shows, with its cache key.
func (m *model) selectedImage() (*FileDiff, string) {
	if _, _, diffW := m.columnWidths(); diffW == 0 {
		return nil, ""
	}
	n, e := m.selectedNode(), m.selectedEntry()
	if n == nil || e == nil || !isImage(n.file) {
		return nil, ""
	}
	pr, _ := m.selectedPR()
	return n.file, pr.URL + "\x00" + e.head + "\x00" + n.file.Path
}

// waitForImage starts the short wait before loading a newly selected image.
func (m *model) waitForImage() tea.Cmd {
	_, key := m.selectedImage()
	if key == "" || m.images[key] != nil || m.imageWait == key {
		return nil
	}
	m.imageWait = key
	return tea.Tick(imageDelay, func(time.Time) tea.Msg { return imageWaitMsg{key} })
}

// ensureImage starts loading the selected image file's pictures.
func (m *model) ensureImage() tea.Cmd {
	f, key := m.selectedImage()
	if f == nil || m.images[key] != nil {
		return nil
	}
	pr, _ := m.selectedPR()
	head := m.selectedEntry().head
	mb := m.mergeBases[pr.URL+"\x00"+head]
	if mb == nil {
		mb = &mergeBase{}
		m.mergeBases[pr.URL+"\x00"+head] = mb
	}
	m.images[key] = &imagePair{}
	m.imageOrder = append(m.imageOrder, key)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		return imageMsg{key: key, pair: loadImages(ctx, pr, f, head, mb)}
	}
}

// applyImages stores loaded pictures, dropping the oldest ones once they take more
// than keptImageBytes, so browsing a PR full of snapshots doesn't pile up memory.
func (m *model) applyImages(msg imageMsg) {
	if m.images[msg.key] == nil {
		return // evicted meanwhile
	}
	m.images[msg.key] = msg.pair
	_, current := m.selectedImage()
	total := 0
	for _, k := range m.imageOrder {
		total += m.images[k].size
	}
	for i := 0; total > keptImageBytes && i < len(m.imageOrder); {
		k := m.imageOrder[i]
		if k == current || !m.images[k].loaded {
			i++
			continue
		}
		total -= m.images[k].size
		delete(m.images, k)
		m.imageOrder = append(m.imageOrder[:i], m.imageOrder[i+1:]...)
	}
}

// mergeBase is a PR's merge base, looked up once however many images need it.
type mergeBase struct {
	mu  sync.Mutex
	sha string
}

func (b *mergeBase) get(ctx context.Context, repo string, number int, head string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sha != "" {
		return b.sha, nil
	}
	sha, err := fetchMergeBase(ctx, repo, number, head)
	if err == nil {
		b.sha = sha
	}
	return sha, err
}

var (
	shaRe  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	repoRe = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
)

// loadImages fetches and decodes both sides of an image file, and works out the
// changed pixels here rather than on first view, which would stall the UI.
func loadImages(ctx context.Context, pr PR, f *FileDiff, head string, mb *mergeBase) *imagePair {
	pair := &imagePair{loaded: true}
	repo := pr.Repository.NameWithOwner
	if !shaRe.MatchString(head) || !repoRe.MatchString(repo) {
		pair.err = errors.New("unknown head commit; press r to reload")
		return pair
	}
	oldPath := f.OldPath
	if oldPath == "" {
		oldPath = f.Path
	}
	var wg sync.WaitGroup
	var errBefore, errAfter error
	if f.Status != 'A' {
		base, err := mb.get(ctx, repo, pr.Number, head)
		if err != nil {
			pair.err = err
			return pair
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			pair.before, errBefore = fetchImage(ctx, repo, oldPath, base)
		}()
	}
	if f.Status != 'D' {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pair.after, errAfter = fetchImage(ctx, repo, f.Path, head)
		}()
	}
	wg.Wait()
	pair.err = errors.Join(errBefore, errAfter)
	for _, s := range []*imageSide{pair.before, pair.after} {
		if s != nil {
			pair.size += len(s.raw)
			if s.img != nil {
				pair.size += len(s.img.Pix)
			}
		}
	}
	if d := pair.changes(); d != nil {
		pair.size += len(d.img.Pix) + len(d.mask)
	}
	return pair
}

// fetchMergeBase returns the commit a PR's diff is taken against: where its head
// branched off the base branch.
func fetchMergeBase(ctx context.Context, repo string, number int, head string) (string, error) {
	out, err := gh(ctx, "api", fmt.Sprintf("repos/%s/pulls/%d", repo, number), "--jq", ".base.sha")
	if err != nil {
		return "", err
	}
	base := strings.TrimSpace(string(out))
	if !shaRe.MatchString(base) {
		return "", errors.New("couldn't find the PR's base commit")
	}
	out, err = gh(ctx, "api", fmt.Sprintf("repos/%s/compare/%s...%s?per_page=1", repo, base, head), "--jq", ".merge_base_commit.sha")
	if err != nil {
		return "", err
	}
	if mb := strings.TrimSpace(string(out)); shaRe.MatchString(mb) {
		return mb, nil
	}
	return "", errors.New("couldn't find the PR's merge base")
}

func fetchImage(ctx context.Context, repo, p, ref string) (*imageSide, error) {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	raw, err := gh(ctx, "api", "-H", "Accept: application/vnd.github.raw",
		fmt.Sprintf("repos/%s/contents/%s?ref=%s", repo, strings.Join(segs, "/"), ref))
	if err != nil {
		return nil, err
	}
	side := &imageSide{path: p, raw: raw}
	if side.img, err = decodeImage(raw); err != nil {
		return side, fmt.Errorf("%s: %w", path.Base(p), err)
	}
	return side, nil
}

// decodeImage decodes an image into NRGBA, refusing ones too big to handle.
func decodeImage(raw []byte) (*image.NRGBA, error) {
	if len(raw) > maxImageBytes {
		return nil, fmt.Errorf("too large to preview (%d MB)", len(raw)>>20)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > maxImagePixels {
		return nil, fmt.Errorf("%d×%d is too large to preview", cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst, nil
}

// imageDiff marks the pixels that differ between two images, Playwright style:
// changed pixels red over a faded grey copy of the new image.
type imageDiff struct {
	img     *image.NRGBA
	mask    []bool
	changed int
}

func (p *imagePair) changes() *imageDiff {
	p.diffOnce.Do(func() {
		if p.before != nil && p.after != nil && p.before.img != nil && p.after.img != nil {
			p.diff = diffImages(p.before.img, p.after.img)
		}
	})
	return p.diff
}

func diffImages(a, b *image.NRGBA) *imageDiff {
	aw, ah, bw, bh := a.Rect.Dx(), a.Rect.Dy(), b.Rect.Dx(), b.Rect.Dy()
	w, h := max(aw, bw), max(ah, bh)
	d := &imageDiff{img: image.NewNRGBA(image.Rect(0, 0, w, h)), mask: make([]bool, w*h)}
	for y := range h {
		for x := range w {
			inA, inB := x < aw && y < ah, x < bw && y < bh
			if !inA && !inB {
				continue
			}
			var pa, pb []uint8
			if inA {
				pa = a.Pix[a.PixOffset(x, y):][:4]
			}
			if inB {
				pb = b.Pix[b.PixOffset(x, y):][:4]
			}
			o := d.img.PixOffset(x, y)
			if inA != inB || pixelChanged(pa, pb) {
				d.mask[y*w+x] = true
				d.changed++
				copy(d.img.Pix[o:o+4], []uint8{255, 0, 0, 255})
				continue
			}
			v := faded(pb)
			copy(d.img.Pix[o:o+4], []uint8{v, v, v, 255})
		}
	}
	return d
}

// overWhite is channel i of an NRGBA pixel composited over white, so that
// transparent pixels compare equal whatever their colour.
func overWhite(p []uint8, i int) int {
	return (int(p[i])*int(p[3]) + 255*(255-int(p[3]))) / 255
}

func pixelChanged(a, b []uint8) bool {
	d := 0
	for i := range 3 {
		d += max(overWhite(a, i)-overWhite(b, i), overWhite(b, i)-overWhite(a, i))
	}
	return d > 24
}

func faded(p []uint8) uint8 {
	l := (299*overWhite(p, 0) + 587*overWhite(p, 1) + 114*overWhite(p, 2)) / 1000
	return uint8(255 - (255-l)/4)
}

// cellSize is a terminal cell's size in pixels; zero when unknown.
type cellSize struct{ w, h float64 }

func (c cellSize) orDefault() cellSize {
	if c.w <= 0 || c.h <= 0 {
		return cellSize{8, 16}
	}
	return c
}

// fitCells sizes a w×h pixel image to fit in maxCols×maxRows cells, keeping its
// aspect ratio and not enlarging it past its natural size.
func fitCells(w, h, maxCols, maxRows int, cell cellSize) (cols, rows int) {
	c := cell.orDefault()
	maxCols = min(maxCols, len(kittyDiacritics), int(math.Ceil(float64(w)/c.w)))
	maxRows = min(maxRows, len(kittyDiacritics), int(math.Ceil(float64(h)/c.h)))
	if w <= 0 || h <= 0 || maxCols < 1 || maxRows < 1 {
		return 0, 0
	}
	cols = maxCols
	rows = int(math.Ceil(float64(cols) * c.w * float64(h) / float64(w) / c.h))
	if rows > maxRows {
		rows = maxRows
		cols = int(math.Round(float64(rows) * c.h * float64(w) / float64(h) / c.w))
	}
	return min(max(cols, 1), maxCols), max(rows, 1)
}

var colorProfile = lipgloss.ColorProfile()

func colorSeq(c [3]uint8, bg bool) string {
	if colorProfile == termenv.TrueColor {
		if bg {
			return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", c[0], c[1], c[2])
		}
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", c[0], c[1], c[2])
	}
	seq := colorProfile.Color(fmt.Sprintf("#%02x%02x%02x", c[0], c[1], c[2]))
	if seq == nil {
		return ""
	}
	return "\x1b[" + seq.Sequence(bg) + "m"
}

// blockLines draws an image in cols×rows cells with "▀": each cell shows two
// pixels, the top one as the foreground and the bottom one as the background.
// With a mask, any marked source pixel turns its cell's pixel red, so single
// changed pixels survive the downscaling.
func blockLines(img *image.NRGBA, mask []bool, cols, rows int) []string {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	tw, th := cols, rows*2
	pixel := func(tx, ty int) [3]uint8 {
		bg := [3]uint8{48, 48, 48}
		if (tx/2+ty/2)%2 == 1 {
			bg = [3]uint8{64, 64, 64} // a checkerboard shows through transparency
		}
		x0, y0 := tx*w/tw, ty*h/th
		x1, y1 := min(max((tx+1)*w/tw, x0+1), w), min(max((ty+1)*h/th, y0+1), h)
		if x0 >= w || y0 >= h {
			return bg
		}
		if mask != nil {
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					if mask[y*w+x] {
						return [3]uint8{255, 0, 0}
					}
				}
			}
		}
		// Average at most 8×8 samples of the source pixels under this one.
		sx, sy := max((x1-x0)/8, 1), max((y1-y0)/8, 1)
		var sum [3]int
		n := 0
		for y := y0; y < y1; y += sy {
			for x := x0; x < x1; x += sx {
				p := img.Pix[img.PixOffset(x, y):][:4]
				a := int(p[3])
				for i := range 3 {
					sum[i] += (int(p[i])*a + int(bg[i])*(255-a)) / 255
				}
				n++
			}
		}
		return [3]uint8{uint8(sum[0] / n), uint8(sum[1] / n), uint8(sum[2] / n)}
	}
	lines := make([]string, rows)
	var b strings.Builder
	for row := range rows {
		b.Reset()
		var fg, bg [3]uint8
		for col := range cols {
			top, bottom := pixel(col, row*2), pixel(col, row*2+1)
			if col == 0 || top != fg {
				b.WriteString(colorSeq(top, false))
			}
			if col == 0 || bottom != bg {
				b.WriteString(colorSeq(bottom, true))
			}
			b.WriteString("▀")
			fg, bg = top, bottom
		}
		b.WriteString("\x1b[0m")
		lines[row] = b.String()
	}
	return lines
}

// imagePanel is one picture in the image view.
type imagePanel struct {
	label      string
	key        string // the picture, for the kitty image cache
	which      string
	pair       *imagePair
	img        *image.NRGBA
	mask       []bool
	width      int // columns given to the panel
	cols, rows int
}

// pngData is the picture as PNG, for the kitty protocol. It's always encoded
// from the decoded pixels, so the terminal never parses a file from GitHub.
func (p imagePanel) pngData() ([]byte, error) {
	var b bytes.Buffer
	err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&b, p.img)
	return b.Bytes(), err
}

// imageLayout lays out an image file's pictures in a w×h area: a summary line, a
// blank line, the labels and then the pictures.
func (m *model) imageLayout(key string, pair *imagePair, w, h int) (info string, panels []imagePanel) {
	dims := func(s *imageSide) string {
		if s.img == nil {
			return "?"
		}
		return fmt.Sprintf("%d×%d", s.img.Rect.Dx(), s.img.Rect.Dy())
	}
	add := func(label, which string, img *image.NRGBA, mask []bool, width int) {
		if img == nil {
			return
		}
		p := imagePanel{label: label, key: key + "\x00" + which, which: which, pair: pair, img: img, mask: mask, width: width}
		p.cols, p.rows = fitCells(img.Rect.Dx(), img.Rect.Dy(), width, h-3, m.cell)
		if p.cols > 0 {
			panels = append(panels, p)
		}
	}
	before, after := pair.before, pair.after
	switch {
	case before != nil && after != nil:
		info = "Before " + dims(before) + " · After " + dims(after)
		if d := pair.changes(); d != nil {
			if d.changed == 0 {
				info += " · no visible changes"
			} else {
				info += fmt.Sprintf(" · %.2g%% of pixels changed", 100*float64(d.changed)/float64(len(d.mask)))
			}
			if m.imageChanges {
				add("Changes (red)", "diff", d.img, d.mask, w)
				return info, panels
			}
		}
		half := (w - 2) / 2
		add("Before", "before", before.img, nil, half)
		add("After", "after", after.img, nil, half)
	case after != nil:
		info = "Added · " + dims(after)
		add("Added", "after", after.img, nil, w)
	case before != nil:
		info = "Deleted · " + dims(before)
		add("Deleted", "before", before.img, nil, w)
	}
	return info, panels
}

// panelLines draws a picture: kitty placeholders when the terminal does images,
// otherwise half blocks.
func (m *model) panelLines(p imagePanel) []string {
	if m.kitty != nil {
		if id, ok := m.kitty.ids[p.key]; ok {
			return placeholderLines(id, p.cols, p.rows)
		}
	}
	p.pair.mu.Lock()
	defer p.pair.mu.Unlock()
	k := fmt.Sprintf("%s %dx%d", p.which, p.cols, p.rows)
	if lines, ok := p.pair.blocks[k]; ok {
		return lines
	}
	if p.pair.blocks == nil {
		p.pair.blocks = map[string][]string{}
	}
	lines := blockLines(p.img, p.mask, p.cols, p.rows)
	p.pair.blocks[k] = lines
	return lines
}

func (m model) viewImage(f *FileDiff, key string, w, h int) string {
	title := truncLeft(f.Path, w-8)
	pair := m.images[key]
	inner := w - 4
	var lines []string
	switch {
	case pair == nil || !pair.loaded:
		lines = []string{dimStyle.Render("Loading images…")}
	default:
		info, panels := m.imageLayout(key, pair, inner, m.listRows())
		if info != "" {
			lines = append(lines, dimStyle.Render(info))
		}
		if pair.err != nil {
			lines = append(lines, errStyle.Render(cleanText(pair.err.Error())))
		}
		if len(panels) == 0 {
			break
		}
		lines = append(lines, "")
		var labels strings.Builder
		for i, p := range panels {
			if i > 0 {
				labels.WriteString("  ")
			}
			labels.WriteString(boldStyle.Render(p.label) + strings.Repeat(" ", max(p.width-len([]rune(p.label)), 0)))
		}
		lines = append(lines, labels.String())
		pics := make([][]string, len(panels))
		height := 0
		for i, p := range panels {
			pics[i] = m.panelLines(p)
			height = max(height, len(pics[i]))
		}
		for r := range height {
			var b strings.Builder
			for i, p := range panels {
				if i > 0 {
					b.WriteString("  ")
				}
				used := 0
				if r < len(pics[i]) {
					b.WriteString(pics[i][r])
					used = p.cols
				}
				if i < len(panels)-1 {
					b.WriteString(strings.Repeat(" ", max(p.width-used, 0)))
				}
			}
			lines = append(lines, b.String())
		}
	}
	return box(title, lines, w, h, m.focus == focusDiff, scroll{})
}

// imageKey handles the image view's own keys; ok is false for keys it leaves to
// the rest of the diff pane.
func (m model) imageKey(key string, f *FileDiff, k string) (tea.Model, tea.Cmd, bool) {
	switch key {
	case "v":
		m.imageChanges = !m.imageChanges
		return m, nil, true
	case "O":
		pair := m.images[k]
		if pair == nil || !pair.loaded {
			return m, nil, true
		}
		return m, func() tea.Msg { return imageOpenedMsg{err: openImages(f, pair)} }, true
	}
	if m.focus != focusDiff {
		return m, nil, false
	}
	switch key {
	case "J", "K", "h", "left", "esc":
		return m, nil, false
	}
	return m, nil, true // line keys don't apply to a picture
}

var previewDir = sync.OnceValues(func() (string, error) { return os.MkdirTemp("", "lgtm-images-") })

// openImages writes the before and after files to a private temp directory and
// opens them in the system image viewer.
func openImages(f *FileDiff, pair *imagePair) error {
	dir, err := previewDir()
	if err != nil {
		return err
	}
	var paths []string
	for _, s := range []struct {
		name string
		side *imageSide
	}{{"before", pair.before}, {"after", pair.after}} {
		if s.side == nil || s.side.img == nil {
			continue // missing, or not an image we could read
		}
		ext := strings.ToLower(path.Ext(s.side.path))
		if !imageExts[ext] {
			continue
		}
		name := safeFileName(strings.TrimSuffix(path.Base(s.side.path), path.Ext(s.side.path)))
		p := filepath.Join(dir, name+"-"+s.name+ext)
		if err := os.WriteFile(p, s.side.raw, 0o600); err != nil {
			return err
		}
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		return errors.New("no image to open")
	}
	openFiles(paths)
	return nil
}

func safeFileName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '.' || r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '_'
	}, s)
}
