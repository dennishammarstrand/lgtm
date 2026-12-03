package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/muesli/cancelreader"
)

// termOutput is the terminal Bubble Tea draws on. Kitty graphics commands go
// through the same lock, so they never land in the middle of a frame.
type termOutput struct {
	*os.File
	mu sync.Mutex
}

func (o *termOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.File.Write(p)
}

func (o *termOutput) WriteString(s string) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.File.WriteString(s)
}

// kittyState tracks the pictures sent to the terminal with the kitty graphics
// protocol. They're shown with Unicode placeholders: ordinary text cells that the
// terminal draws the image over, so they move and clip like the rest of the view.
type kittyState struct {
	queue  chan func() string // commands, written in order by one goroutine
	done   chan struct{}
	nextID uint32
	ids    map[string]uint32 // picture key → image ID
	placed map[uint32][2]int // image ID → placement columns and rows
	order  []string          // picture keys, oldest first
}

const keptKittyImages = 8

func newKitty(out io.Writer) *kittyState {
	k := &kittyState{
		queue: make(chan func() string, 64), done: make(chan struct{}),
		// IDs are shared by everything in the terminal; start somewhere random.
		nextID: 1 + rand.Uint32N(0xf00000),
		ids:    map[string]uint32{}, placed: map[uint32][2]int{},
	}
	go func() {
		defer close(k.done)
		for f := range k.queue {
			if s := f(); s != "" {
				_, _ = io.WriteString(out, s)
			}
		}
	}()
	return k
}

// sync sends the pictures about to be shown and sizes their placements, and frees
// old pictures. q=2 keeps the terminal from answering, which Bubble Tea would
// read as key presses.
func (k *kittyState) sync(panels []imagePanel) {
	shown := map[string]bool{}
	for _, p := range panels {
		shown[p.key] = true
		id, ok := k.ids[p.key]
		if !ok {
			id = k.nextID
			k.nextID = k.nextID%0xffffff + 1 // the ID travels in a 24-bit colour
			k.ids[p.key] = id
			k.order = append(k.order, p.key)
			k.queue <- func() string {
				data, err := p.pngData()
				if err != nil {
					return ""
				}
				return kittyTransmit(id, data)
			}
		}
		size := [2]int{p.cols, p.rows}
		if k.placed[id] != size {
			k.placed[id] = size
			k.queue <- func() string {
				return fmt.Sprintf("\x1b_Ga=d,d=i,i=%d,q=2\x1b\\\x1b_Ga=p,U=1,i=%d,c=%d,r=%d,q=2\x1b\\", id, id, size[0], size[1])
			}
		}
	}
	for i := 0; len(k.order) > keptKittyImages && i < len(k.order); {
		key := k.order[i]
		if shown[key] {
			i++
			continue
		}
		k.order = append(k.order[:i], k.order[i+1:]...)
		id := k.ids[key]
		delete(k.ids, key)
		delete(k.placed, id)
		k.queue <- func() string { return fmt.Sprintf("\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", id) }
	}
}

// close sends what's queued, then deletes every picture lgtm put in the terminal.
func (k *kittyState) close(out io.Writer) {
	close(k.queue)
	<-k.done
	var b strings.Builder
	for _, id := range k.ids {
		fmt.Fprintf(&b, "\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", id)
	}
	_, _ = io.WriteString(out, b.String())
}

// kittyTransmit sends PNG data as image id, in the 4096-byte chunks the protocol
// requires.
func kittyTransmit(id uint32, data []byte) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	for i := 0; i < len(enc) || i == 0; i += 4096 {
		chunk := enc[i:min(i+4096, len(enc))]
		more := 0
		if i+4096 < len(enc) {
			more = 1
		}
		if i == 0 {
			fmt.Fprintf(&b, "\x1b_Ga=t,f=100,t=d,i=%d,q=2,m=%d;%s\x1b\\", id, more, chunk)
		} else {
			fmt.Fprintf(&b, "\x1b_Gm=%d,q=2;%s\x1b\\", more, chunk)
		}
	}
	return b.String()
}

// placeholderLines are the text cells image id is drawn over: U+10EEEE with the
// ID in the foreground colour and diacritics numbering each cell's row and column.
func placeholderLines(id uint32, cols, rows int) []string {
	fg := fmt.Sprintf("\x1b[38;2;%d;%d;%dm", id>>16&0xff, id>>8&0xff, id&0xff)
	lines := make([]string, rows)
	var b strings.Builder
	for r := range rows {
		b.Reset()
		b.WriteString(fg)
		for c := range cols {
			b.WriteRune(0x10EEEE)
			b.WriteRune(kittyDiacritics[r])
			b.WriteRune(kittyDiacritics[c])
		}
		b.WriteString("\x1b[39m")
		lines[r] = b.String()
	}
	return lines
}

// supportsKitty decides whether to draw images with the kitty graphics protocol.
// "auto" asks the terminal, but only terminals known to support Unicode
// placeholders (kitty, Ghostty), outside tmux and screen, are asked at all.
func supportsKitty(mode string) bool {
	switch mode {
	case "kitty":
		return true
	case "blocks":
		return false
	}
	if runtime.GOOS == "windows" || os.Getenv("TMUX") != "" || os.Getenv("STY") != "" {
		return false
	}
	t, p := os.Getenv("TERM"), os.Getenv("TERM_PROGRAM")
	if t != "xterm-kitty" && t != "xterm-ghostty" && p != "ghostty" && os.Getenv("KITTY_WINDOW_ID") == "" {
		return false
	}
	return queryKitty(time.Second)
}

var da1Re = regexp.MustCompile(`\x1b\[\?[0-9;]*c`)

// kittyReply reads the terminal's answers to queryKitty: done once the primary
// device attributes arrive (every terminal answers those, after the graphics
// query), ok if the graphics query was answered with OK.
func kittyReply(buf []byte) (done, ok bool) {
	return da1Re.Match(buf), bytes.Contains(buf, []byte("\x1b_Gi=31;OK"))
}

func queryKitty(timeout time.Duration) bool {
	in := os.Stdin
	if !term.IsTerminal(in.Fd()) || !term.IsTerminal(os.Stdout.Fd()) {
		return false
	}
	st, err := term.MakeRaw(in.Fd())
	if err != nil {
		return false
	}
	defer func() { _ = term.Restore(in.Fd(), st) }()
	r, err := cancelreader.NewReader(in)
	if err != nil {
		return false
	}
	defer r.Close()
	if _, err := os.Stdout.WriteString("\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\\x1b[c"); err != nil {
		return false
	}
	result := make(chan bool, 1)
	go func() {
		var buf []byte
		b := make([]byte, 256)
		for {
			n, err := r.Read(b)
			buf = append(buf, b[:n]...)
			if done, ok := kittyReply(buf); done || err != nil {
				result <- ok
				return
			}
		}
	}()
	select {
	case ok := <-result:
		return ok
	case <-time.After(timeout):
		r.Cancel()
		<-result
		return false
	}
}
